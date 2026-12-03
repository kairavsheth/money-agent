// Package router picks the model for every model call. It is plain code, not an LLM: it reads the
// model registry (models.yaml) and the task profiles (tasks.yaml), filters and ranks candidates,
// validates each output (JSON schema, literal amounts/dates/references, confidence), steps up to the
// next candidate when validation fails, enforces quotas and monthly budgets, logs every call to
// model_call, learns from confirmed answers (labelled_example, model_eval), and runs shadow calls
// from /tick. No other code calls a model provider directly.
package router

import (
	_ "embed"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed models.yaml
var defaultModels []byte

//go:embed tasks.yaml
var defaultTasks []byte

// Capabilities a model may have and a task may need.
const (
	CapJSONSchema  = "json_schema"
	CapTools       = "tools"
	CapLongContext = "long_context"
	CapReasoning   = "reasoning"
	CapEmbeddings  = "embeddings"
	CapASR         = "asr"
)

var knownCaps = []string{CapJSONSchema, CapTools, CapLongContext, CapReasoning, CapEmbeddings, CapASR}

// Model statuses. A candidate model only runs in shadow until it is promoted on a task.
const (
	StatusActive    = "active"
	StatusCandidate = "candidate"
	StatusDisabled  = "disabled"
)

// Task risk classes.
const (
	RiskMoney   = "money"
	RiskContext = "context"
	RiskText    = "text"
)

// Price is nano-USD per million tokens, or for speech models (per_minute: true) nano-USD per minute.
// Parsed exactly from a decimal string, so no float ever touches a cost.
type Price int64

func (p *Price) UnmarshalYAML(n *yaml.Node) error {
	v, err := parseNanoUSD(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*p = Price(v)
	return nil
}

// parseNanoUSD reads a non-negative decimal amount of USD into nano-USD.
func parseNanoUSD(s string) (int64, error) {
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	digits := func(x string) bool {
		for _, r := range x {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	if len(frac) > 9 || !digits(whole) || !digits(frac) {
		return 0, fmt.Errorf("price %q: want a non-negative decimal with at most 9 places", s)
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("price %q: %w", s, err)
	}
	f := int64(0)
	if frac != "" {
		if f, err = strconv.ParseInt(frac+strings.Repeat("0", 9-len(frac)), 10, 64); err != nil {
			return 0, fmt.Errorf("price %q: %w", s, err)
		}
	}
	if w > 9_000_000_000 {
		return 0, fmt.Errorf("price %q is too large", s)
	}
	return w*1_000_000_000 + f, nil
}

type Privacy struct {
	Region    string `yaml:"region"`
	Retention string `yaml:"retention"`
}

type Quota struct {
	FreeDaily         string `yaml:"free_daily"` // informational, e.g. "10000 neurons"
	RequestsPerMinute int    `yaml:"requests_per_minute"`
	RequestsPerDay    int    `yaml:"requests_per_day"`
}

type Model struct {
	ID            string   `yaml:"id"`
	Provider      string   `yaml:"provider"`
	Endpoint      string   `yaml:"endpoint"` // the provider's model name or path
	PriceIn       Price    `yaml:"price_in"`
	PriceOut      Price    `yaml:"price_out"`
	PerMinute     bool     `yaml:"per_minute"` // PriceIn is per audio minute
	ContextTokens int      `yaml:"context_tokens"`
	Capabilities  []string `yaml:"capabilities"`
	Privacy       Privacy  `yaml:"privacy"`
	Quota         Quota    `yaml:"quota"`
	Status        string   `yaml:"status"`
	LatencyMS     int      `yaml:"latency_ms"` // typical latency, the last tie-breaker when ranking
}

func (m Model) Has(c string) bool { return slices.Contains(m.Capabilities, c) }

// Cost is the list price of a call in nano-USD, rounded up.
func (m Model) Cost(r Response) int64 {
	if m.PerMinute {
		return ceilDiv(int64(m.PriceIn)*r.AudioMS, 60_000) // PriceIn is nano-USD per minute
	}
	return ceilDiv(int64(m.PriceIn)*int64(r.TokensIn)+int64(m.PriceOut)*int64(r.TokensOut), 1_000_000)
}

// unitPrice orders models by price: what a typical call of 1,000 tokens in and 200 out costs.
func (m Model) unitPrice() int64 {
	if m.PerMinute {
		return int64(m.PriceIn)
	}
	return int64(m.PriceIn)*1000 + int64(m.PriceOut)*200
}

func ceilDiv(a, b int64) int64 {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

type ProviderConfig struct {
	Name string `yaml:"name"`
	// MonthlyCap is in USD per calendar month (IST). Calls stop at the cap; past 80% text tasks
	// take the cheapest candidates first.
	MonthlyCap Price `yaml:"monthly_cap_usd"`
}

type Task struct {
	ID         string   `yaml:"id"`
	Needs      []string `yaml:"needs"`
	Risk       string   `yaml:"risk"`
	LatencyMS  int      `yaml:"latency_ms"`
	TimeoutMS  int      `yaml:"timeout_ms"` // per attempt; default 30s
	MaxTokens  int      `yaml:"max_tokens"`
	Floor      float64  `yaml:"quality_floor"`
	Candidates []string `yaml:"candidates"`
	ShadowRate *float64 `yaml:"shadow_rate"`
	// MinConfidence rejects outputs whose ConfidenceField is below it. 0 skips the check.
	MinConfidence   float64 `yaml:"min_confidence"`
	ConfidenceField string  `yaml:"confidence_field"` // default "confidence"
	// ScoreFields are the top-level output fields compared with a confirmed answer. Empty compares
	// every field of the answer.
	ScoreFields []string `yaml:"score_fields"`
	// Fixed tasks never re-rank: candidates run in the listed order (tax-rule extraction is Sonnet).
	Fixed bool `yaml:"fixed"`
}

func (t Task) shadowRate() float64 {
	if t.ShadowRate == nil {
		return 0.05
	}
	return *t.ShadowRate
}

func (t Task) kind() Kind {
	switch {
	case slices.Contains(t.Needs, CapEmbeddings):
		return KindEmbed
	case slices.Contains(t.Needs, CapASR):
		return KindASR
	}
	return KindJSON
}

func (t Task) confidenceField() string {
	if t.ConfidenceField == "" {
		return "confidence"
	}
	return t.ConfidenceField
}

// Config is the parsed registry and task profiles.
type Config struct {
	Providers map[string]ProviderConfig
	Models    map[string]Model
	Tasks     map[string]Task
}

type modelsFile struct {
	Providers []ProviderConfig `yaml:"providers"`
	Models    []Model          `yaml:"models"`
}

type tasksFile struct {
	Tasks []Task `yaml:"tasks"`
}

// DefaultConfig is the models.yaml and tasks.yaml shipped with the binary.
func DefaultConfig() (*Config, error) { return ParseConfig(defaultModels, defaultTasks) }

// ParseConfig reads and checks both files. Any inconsistency is an error: a task naming an unknown
// model, a model with an unknown capability, a money task without a floor.
func ParseConfig(models, tasks []byte) (*Config, error) {
	var mf modelsFile
	var tf tasksFile
	if err := strictUnmarshal(models, &mf); err != nil {
		return nil, fmt.Errorf("models.yaml: %w", err)
	}
	if err := strictUnmarshal(tasks, &tf); err != nil {
		return nil, fmt.Errorf("tasks.yaml: %w", err)
	}
	c := &Config{Providers: map[string]ProviderConfig{}, Models: map[string]Model{}, Tasks: map[string]Task{}}
	for _, p := range mf.Providers {
		if p.Name == "" {
			return nil, fmt.Errorf("models.yaml: provider without a name")
		}
		if _, dup := c.Providers[p.Name]; dup {
			return nil, fmt.Errorf("models.yaml: provider %q listed twice", p.Name)
		}
		c.Providers[p.Name] = p
	}
	for _, m := range mf.Models {
		if m.ID == "" || m.Endpoint == "" {
			return nil, fmt.Errorf("models.yaml: model %q needs id and endpoint", m.ID)
		}
		if _, dup := c.Models[m.ID]; dup {
			return nil, fmt.Errorf("models.yaml: model %q listed twice", m.ID)
		}
		if _, ok := c.Providers[m.Provider]; !ok {
			return nil, fmt.Errorf("models.yaml: model %q: unknown provider %q", m.ID, m.Provider)
		}
		if !slices.Contains([]string{StatusActive, StatusCandidate, StatusDisabled}, m.Status) {
			return nil, fmt.Errorf("models.yaml: model %q: status %q", m.ID, m.Status)
		}
		for _, cp := range m.Capabilities {
			if !slices.Contains(knownCaps, cp) {
				return nil, fmt.Errorf("models.yaml: model %q: unknown capability %q", m.ID, cp)
			}
		}
		if m.ContextTokens <= 0 && !m.PerMinute {
			return nil, fmt.Errorf("models.yaml: model %q: context_tokens must be positive", m.ID)
		}
		c.Models[m.ID] = m
	}
	for _, t := range tf.Tasks {
		if t.ID == "" {
			return nil, fmt.Errorf("tasks.yaml: task without an id")
		}
		if _, dup := c.Tasks[t.ID]; dup {
			return nil, fmt.Errorf("tasks.yaml: task %q listed twice", t.ID)
		}
		if !slices.Contains([]string{RiskMoney, RiskContext, RiskText}, t.Risk) {
			return nil, fmt.Errorf("tasks.yaml: task %q: risk %q", t.ID, t.Risk)
		}
		if t.Floor <= 0 || t.Floor > 1 {
			return nil, fmt.Errorf("tasks.yaml: task %q: quality_floor must be in (0, 1]", t.ID)
		}
		if r := t.shadowRate(); r < 0 || r > 1 {
			return nil, fmt.Errorf("tasks.yaml: task %q: shadow_rate must be in [0, 1]", t.ID)
		}
		if t.MinConfidence < 0 || t.MinConfidence > 1 {
			return nil, fmt.Errorf("tasks.yaml: task %q: min_confidence must be in [0, 1]", t.ID)
		}
		if len(t.Candidates) == 0 {
			return nil, fmt.Errorf("tasks.yaml: task %q has no candidates", t.ID)
		}
		for _, n := range t.Needs {
			if !slices.Contains(knownCaps, n) {
				return nil, fmt.Errorf("tasks.yaml: task %q: unknown capability %q", t.ID, n)
			}
		}
		for _, id := range t.Candidates {
			m, ok := c.Models[id]
			if !ok {
				return nil, fmt.Errorf("tasks.yaml: task %q: unknown model %q", t.ID, id)
			}
			for _, n := range t.Needs {
				if !m.Has(n) {
					return nil, fmt.Errorf("tasks.yaml: task %q: model %q lacks %q", t.ID, id, n)
				}
			}
		}
		c.Tasks[t.ID] = t
	}
	return c, nil
}

func strictUnmarshal(b []byte, v any) error {
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	return dec.Decode(v)
}
