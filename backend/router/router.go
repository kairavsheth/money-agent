package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/telemetry"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Router runs every model call. Sys is the system pool (owner role): the router's tables are not
// visible to member connections.
type Router struct {
	Cfg       *Config
	Sys       *pgxpool.Pool
	Providers map[string]Provider // by provider name; a provider without credentials is absent
	Log       *slog.Logger
	Now       func() time.Time
	Rand      func() float64 // shadow sampling; defaults to math/rand
}

// Call is one request to run a task.
type Call struct {
	HouseholdID int64
	Task        string
	// Subject names what the call is about ("raw_event:42", "email:17"). A confirmed answer for the
	// same task and subject scores the call. Money tasks need one: it keys the owner's ask.
	Subject   string
	System    string          // instructions; never user data
	Input     string          // redacted text only
	Schema    json.RawMessage // KindJSON tasks: the output schema, with x-literal marks
	Audio     []byte          // KindASR tasks
	AudioMIME string
	Questions []Question // KindDecide tasks: Input is the state (JSON or text)
}

// Result is a validated answer.
type Result struct {
	CallID     int64
	Model      string
	Output     json.RawMessage // KindJSON: the object; KindASR: a JSON string
	Embedding  []float32
	Confidence *float64
	StepUps    int // how many models failed before this one (a failed route of the same model is not one)
	// Decision (KindDecide): question name -> option id -> probability. Only listed options, each
	// question's options summing to 1 (a yes/no question has "yes" alone).
	Decision map[string]map[string]float64
}

// Attempt is one model tried, for errors and logs.
type Attempt struct {
	Model   string `json:"model"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

var (
	// ErrNeedsOwner: every candidate failed (or none could run) on a money task. An inbox item asks
	// the owner; the caller must not fall back to a default.
	ErrNeedsOwner = errors.New("router: no model produced a valid answer; asked the owner")
	// ErrNoAnswer: every candidate failed on a context or text task.
	ErrNoAnswer = errors.New("router: no model produced a valid answer")
)

// FailedError carries what was tried. It wraps ErrNeedsOwner or ErrNoAnswer.
type FailedError struct {
	Task     string
	Attempts []Attempt
	Skipped  []Skip
	kind     error
}

func (e *FailedError) Error() string {
	var parts []string
	for _, a := range e.Attempts {
		parts = append(parts, a.Model+": "+a.Outcome)
	}
	for _, s := range e.Skipped {
		parts = append(parts, s.Model+": "+s.Reason)
	}
	return fmt.Sprintf("%v (task %s: %s)", e.kind, e.Task, strings.Join(parts, "; "))
}

func (e *FailedError) Unwrap() error { return e.kind }

func (r *Router) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Router) rand() float64 {
	if r.Rand != nil {
		return r.Rand()
	}
	return rand.Float64()
}

func (r *Router) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func (r *Router) configured() map[string]bool {
	out := map[string]bool{}
	for name, p := range r.Providers {
		if p != nil {
			out[name] = true
		}
	}
	return out
}

// Run picks models for the task, calls them in order until one returns a valid answer, logs every
// attempt to model_call, and sometimes queues a shadow call. When every candidate fails it returns
// a *FailedError; on a money task it has also opened an ask for the owner.
func (r *Router) Run(ctx context.Context, c Call) (*Result, error) {
	t, ok := r.Cfg.Tasks[c.Task]
	if !ok {
		return nil, fmt.Errorf("router: unknown task %q", c.Task)
	}
	kind := t.kind()
	var sch *schema
	var wire json.RawMessage
	switch kind {
	case KindJSON:
		if len(c.Schema) == 0 {
			return nil, fmt.Errorf("router: task %s needs an output schema", c.Task)
		}
		var err error
		if sch, err = compileSchema(c.Schema); err != nil {
			return nil, fmt.Errorf("router: task %s: %w", c.Task, err)
		}
		if wire, err = stripLiteral(c.Schema); err != nil {
			return nil, err
		}
	case KindASR:
		if len(c.Audio) == 0 {
			return nil, fmt.Errorf("router: task %s needs audio", c.Task)
		}
	case KindDecide:
		if err := checkQuestions(c.Questions); err != nil {
			return nil, fmt.Errorf("router: task %s: %w", c.Task, err)
		}
	}
	if t.Risk == RiskMoney && c.Subject == "" {
		return nil, fmt.Errorf("router: money task %s needs a subject", c.Task)
	}
	if telemetry.TraceFrom(ctx) == nil {
		var end func(error)
		ctx, end = telemetry.StartTrace(ctx, "task:"+c.Task, c.HouseholdID)
		var runErr error
		defer func() { end(runErr) }()
		res, err := r.Run(ctx, c)
		runErr = err
		return res, err
	}
	inTokens := estimateTokens(c.System, c.Input, questionsText(c.Questions))
	st, err := r.state(ctx, t)
	if err != nil {
		return nil, err
	}
	order, skipped := Plan(r.Cfg, t, inTokens, st)
	var attempts []Attempt
	n := 0 // attempts so far, across models and routes
	for mi, m := range order {
	routes:
		for _, rt := range m.Routes {
			via := m.Via(rt)
			req := Request{Model: via, Kind: kind, System: c.System, Input: c.Input, Schema: wire,
				MaxTokens: t.MaxTokens, Audio: c.Audio, AudioMIME: c.AudioMIME, Questions: c.Questions}
			res, rec := r.attempt(ctx, t, req, sch)
			rec.HouseholdID, rec.Task, rec.Subject, rec.Attempt = c.HouseholdID, t.ID, c.Subject, n
			rec.System, rec.Input = c.System, c.Input
			n++
			id, err := r.logCall(ctx, rec)
			if err != nil {
				return nil, err
			}
			if rec.Outcome != OutcomeOK {
				name := m.ID
				if len(m.Routes) > 1 {
					name += " via " + rt.Provider
				}
				attempts = append(attempts, Attempt{name, rec.Outcome, rec.Error})
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				switch rec.Outcome {
				case OutcomeError, OutcomeRateLimited, OutcomeTimeout:
					continue // the provider failed: try the model's next route
				}
				break routes // the model answered badly: another route serves the same model, so step up
			}
			out := &Result{CallID: id, Model: m.ID, Output: res.Output, Embedding: res.Embedding,
				Confidence: rec.Confidence, StepUps: mi, Decision: res.Decision}
			r.maybeShadow(ctx, t, c, m, id, inTokens, st)
			return out, nil
		}
	}
	fe := &FailedError{Task: t.ID, Attempts: attempts, Skipped: skipped, kind: ErrNoAnswer}
	if t.Risk == RiskMoney {
		fe.kind = ErrNeedsOwner
		if err := r.askOwner(ctx, c, fe); err != nil {
			return nil, errors.Join(fe, err)
		}
	}
	r.log().Warn("router: no valid answer", "task", t.ID, "subject", c.Subject, "err", fe.Error())
	return nil, fe
}

// Outcomes recorded in model_call.
const (
	OutcomeOK            = "ok"
	OutcomeInvalid       = "invalid"
	OutcomeLowConfidence = "low_confidence"
	OutcomeError         = "error"
	OutcomeRateLimited   = "rate_limited"
	OutcomeTimeout       = "timeout"
)

// callRecord is one model_call row.
type callRecord struct {
	HouseholdID int64
	Task        string
	Model       Model // flat: reached through one route (Model.Via)
	Subject     string
	Attempt     int
	Shadow      bool
	Resp        Response
	LatencyMS   int
	Outcome     string
	Error       string
	Output      json.RawMessage
	Confidence  *float64
	// For telemetry only (not stored).
	SpanID       string
	Kind         string
	MaxTokens    int
	HTTPStatus   int
	Tools        []string
	ToolCalls    []string
	Step         int
	Conversation bool
	System       string
	Input        string
}

// attempt calls one model and validates its answer. It never returns an error: failures are
// outcomes, recorded and stepped past.
func (r *Router) attempt(ctx context.Context, t Task, req Request, sch *schema) (Response, callRecord) {
	rec := callRecord{Model: req.Model, Kind: string(req.Kind), MaxTokens: req.MaxTokens}
	p := r.Providers[req.Model.Provider]
	timeout := 30 * time.Second
	if t.TimeoutMS > 0 {
		timeout = time.Duration(t.TimeoutMS) * time.Millisecond
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	resp, err := p.Call(cctx, req)
	rec.LatencyMS = int(time.Since(start).Milliseconds())
	rec.Resp = resp
	if err != nil {
		switch {
		case isRateLimited(err):
			rec.Outcome = OutcomeRateLimited
		case errors.Is(cctx.Err(), context.DeadlineExceeded):
			rec.Outcome = OutcomeTimeout
		default:
			rec.Outcome = OutcomeError
		}
		rec.Error = clip(err.Error(), 500)
		rec.HTTPStatus = providerStatus(err)
		return resp, rec
	}
	rec.Output = resp.Output
	if err := validate(t, req, resp, sch, &rec); err != nil {
		if rec.Outcome == "" {
			rec.Outcome = OutcomeInvalid
		}
		rec.Error = clip(err.Error(), 500)
		return resp, rec
	}
	rec.Outcome = OutcomeOK
	if req.Kind == KindDecide {
		resp.Decision = nil
		_ = json.Unmarshal(rec.Output, &resp.Decision) // the cleaned answer validate stored
	}
	return resp, rec
}

// validate checks an answer: the schema, literal values, then confidence. It sets rec.Confidence
// and, for a confidence failure, rec.Outcome.
func validate(t Task, req Request, resp Response, sch *schema, rec *callRecord) error {
	switch req.Kind {
	case KindEmbed:
		if len(resp.Embedding) == 0 {
			return errors.New("empty embedding")
		}
		return nil
	case KindDecide:
		d, err := cleanDecision(req.Questions, resp.Decision)
		if err != nil {
			return err
		}
		rec.Output, _ = json.Marshal(d)
		return nil
	case KindASR:
		var s string
		if err := json.Unmarshal(resp.Output, &s); err != nil {
			return errors.New("transcript is not a string")
		}
		if strings.TrimSpace(s) == "" {
			return errors.New("empty transcript")
		}
		return nil
	}
	v, err := decodeJSON(resp.Output)
	if err != nil {
		rec.Output = nil // not JSON: don't store it
		return fmt.Errorf("output is not JSON: %w", err)
	}
	if _, ok := v.(map[string]any); !ok {
		return errors.New("output is not a JSON object")
	}
	var lits []literalField
	if err := sch.validate(v, "$", &lits); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	if err := checkLiterals(req.Input, lits); err != nil {
		return fmt.Errorf("literal: %w", err)
	}
	conf, has := v.(map[string]any)[t.confidenceField()]
	if has {
		n, ok := conf.(json.Number)
		if !ok {
			return fmt.Errorf("%s is not a number", t.confidenceField())
		}
		f, _ := n.Float64()
		if f < 0 || f > 1 {
			return fmt.Errorf("%s %v is outside [0, 1]", t.confidenceField(), f)
		}
		rec.Confidence = &f
	}
	if t.MinConfidence > 0 {
		if rec.Confidence == nil {
			return fmt.Errorf("no %s in the output", t.confidenceField())
		}
		if *rec.Confidence < t.MinConfidence {
			rec.Outcome = OutcomeLowConfidence
			return fmt.Errorf("confidence %.3f below %.3f", *rec.Confidence, t.MinConfidence)
		}
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// maybeShadow queues a shadow call for a sample of live calls. A failure to queue is logged, never
// returned: shadowing must not affect the live answer.
func (r *Router) maybeShadow(ctx context.Context, t Task, c Call, winner Model, liveID int64, inTokens int, st State) {
	rate := t.shadowRate()
	if rate <= 0 || len(c.Audio) > 0 || len(c.Questions) > 0 || r.rand() >= rate {
		return
	}
	m, ok := PickShadow(r.Cfg, t, winner, inTokens, st)
	if !ok {
		return
	}
	if err := r.queueShadow(ctx, c, m, liveID); err != nil {
		r.log().Warn("router: shadow not queued", "task", t.ID, "model", m.ID, "err", err)
	}
}

// subjectKey is the ask's dedupe key: the subject, or a hash of the input when there is none.
func subjectKey(c Call) string {
	if c.Subject != "" {
		return c.Subject
	}
	h := sha256.Sum256([]byte(c.Input))
	return "input:" + hex.EncodeToString(h[:8])
}

// providerStatus is the provider's HTTP status behind err, or 0.
func providerStatus(err error) int {
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.Status
	}
	return 0
}
