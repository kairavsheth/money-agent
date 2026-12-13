package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// System One decision models (Cloudflare Clef and Clef-flash, TypeSafe Jev; Clef speaks the Jev API)
// take a state and typed, named questions, and answer every question with a probability for each
// allowed option. They write no text, so they can never invent an id or a number: the caller lists
// the options, and anything else in an answer is dropped here.
//
// Question types:
//
//	noul    yes/no: one probability that the statement is true (stored as option "yes")
//	choice  one of the listed options (up to 255), each with a short description of when it applies
//	score   ordered levels "0".."n-1" (2 to 10), each with a description
const (
	QuestionNoul   = "noul"
	QuestionChoice = "choice"
	QuestionScore  = "score"
)

// MaxQuestions is the most questions one call carries (Workers AI allows 64).
const MaxQuestions = 64

// Question is one typed question.
type Question struct {
	Name         string   `json:"name"` // [a-z0-9_]{1,40}, unique in the call
	Type         string   `json:"type"`
	Instructions string   `json:"instructions"`
	Options      []Option `json:"options,omitempty"` // choice: the ids; score: the levels in order
}

// Option is one allowed answer: an id the caller can map back, and when it applies.
type Option struct {
	ID   string `json:"id"`
	Desc string `json:"desc"`
}

var questionName = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

func checkQuestions(qs []Question) error {
	if len(qs) == 0 {
		return errors.New("a decision needs at least one question")
	}
	if len(qs) > MaxQuestions {
		return fmt.Errorf("%d questions; at most %d in one call", len(qs), MaxQuestions)
	}
	seen := map[string]bool{}
	for _, q := range qs {
		if !questionName.MatchString(q.Name) || seen[q.Name] {
			return fmt.Errorf("question name %q is invalid or repeated", q.Name)
		}
		seen[q.Name] = true
		switch q.Type {
		case QuestionNoul:
		case QuestionChoice:
			if len(q.Options) < 2 || len(q.Options) > 255 {
				return fmt.Errorf("choice %s needs 2 to 255 options", q.Name)
			}
		case QuestionScore:
			if len(q.Options) < 2 || len(q.Options) > 10 {
				return fmt.Errorf("score %s needs 2 to 10 levels", q.Name)
			}
		default:
			return fmt.Errorf("question %s: unknown type %q", q.Name, q.Type)
		}
		ids := map[string]bool{}
		for _, o := range q.Options {
			if o.ID == "" || ids[o.ID] {
				return fmt.Errorf("question %s: empty or repeated option id", q.Name)
			}
			ids[o.ID] = true
		}
	}
	return nil
}

func questionsText(qs []Question) string {
	var b strings.Builder
	for _, q := range qs {
		b.WriteString(q.Name + q.Instructions)
		for _, o := range q.Options {
			b.WriteString(o.ID + o.Desc)
		}
	}
	return b.String()
}

// levelID is a score level's id on the wire: its position.
func levelID(i int) string { return strconv.Itoa(i) }

// cleanDecision keeps only listed options, clamps each probability to [0, 1] and makes each choice
// and score add up to 1. Every question must be answered: one left out makes the answer invalid,
// and the router steps up.
func cleanDecision(qs []Question, got map[string]map[string]float64) (map[string]map[string]float64, error) {
	out := map[string]map[string]float64{}
	for _, q := range qs {
		a, ok := got[q.Name]
		if !ok || len(a) == 0 {
			return nil, fmt.Errorf("question %s has no answer", q.Name)
		}
		clamp := func(p float64) float64 {
			if math.IsNaN(p) || p < 0 {
				return 0
			}
			return math.Min(1, p)
		}
		if q.Type == QuestionNoul {
			p, ok := a["yes"]
			if !ok {
				return nil, fmt.Errorf("question %s has no yes probability", q.Name)
			}
			out[q.Name] = map[string]float64{"yes": clamp(p)}
			continue
		}
		m := map[string]float64{}
		sum := 0.0
		for i, o := range q.Options {
			id := o.ID
			if q.Type == QuestionScore {
				id = levelID(i)
			}
			if p, ok := a[id]; ok {
				m[o.ID] = clamp(p)
				sum += m[o.ID]
			}
		}
		if sum <= 0 {
			return nil, fmt.Errorf("question %s: no listed option has a probability", q.Name)
		}
		for k := range m {
			m[k] /= sum
		}
		out[q.Name] = m
	}
	return out, nil
}

// decisionBody is the Jev-style request: {"state": ..., "questions": {name: {type, instructions,
// criteria}}}. A choice's criteria map each option id to when it applies; a score's are the
// levels' descriptions as a list, lowest first (answers name them "0".."n-1").
func decisionBody(state string, qs []Question) map[string]any {
	questions := map[string]any{}
	for _, q := range qs {
		x := map[string]any{"type": q.Type, "instructions": q.Instructions}
		switch {
		case len(q.Options) > 0 && q.Type == QuestionScore:
			// Workers AI wants a score's levels as a list, lowest first (a map answers 422).
			levels := make([]string, len(q.Options))
			for i, o := range q.Options {
				levels[i] = o.Desc
			}
			x["criteria"] = levels
		case len(q.Options) > 0:
			crit := map[string]string{}
			for _, o := range q.Options {
				crit[o.ID] = o.Desc
			}
			x["criteria"] = crit
		}
		questions[q.Name] = x
	}
	var st any = state
	if json.Valid([]byte(state)) && strings.HasPrefix(strings.TrimSpace(state), "{") {
		st = json.RawMessage(state)
	}
	return map[string]any{"state": st, "questions": questions}
}

// parseDecision reads a decision model's answers leniently: the published examples disagree on the
// envelope, so it accepts {answers: {...}} or the answers at the top level, and per question a bare
// number (yes/no), {noul: p}, {probability: p}, {probabilities: {opt: p}}, {options | levels |
// choice | score: {opt: p}}, or {opt: p} itself. Anything it can't read is left out, and
// cleanDecision then rejects the answer.
func parseDecision(result json.RawMessage, qs []Question) (map[string]map[string]float64, int, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(result, &top); err != nil {
		return nil, 0, errors.New("decision result is not an object")
	}
	tokens := 0
	if u, ok := top["usage"]; ok {
		var us struct {
			PromptTokens int `json:"prompt_tokens"`
			InputTokens  int `json:"input_tokens"`
		}
		if json.Unmarshal(u, &us) == nil {
			tokens = max(us.PromptTokens, us.InputTokens)
		}
	}
	answers := top
	for _, k := range []string{"answers", "results", "response"} {
		if raw, ok := top[k]; ok {
			var m map[string]json.RawMessage
			if json.Unmarshal(raw, &m) == nil {
				answers = m
				break
			}
		}
	}
	out := map[string]map[string]float64{}
	for _, q := range qs {
		raw, ok := answers[q.Name]
		if !ok {
			continue
		}
		if q.Type == QuestionNoul {
			if p, ok := readProb(raw); ok {
				out[q.Name] = map[string]float64{"yes": p}
			}
			continue
		}
		if m := readDist(raw, 0); len(m) > 0 {
			out[q.Name] = m
		}
	}
	return out, tokens, nil
}

// readProb: a number, or an object holding one under noul / probability / p / yes / value.
func readProb(raw json.RawMessage) (float64, bool) {
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f, true
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return 0, false
	}
	for _, k := range []string{"noul", "probability", "p", "yes", "value", "true"} {
		if v, ok := m[k]; ok {
			if p, ok := readProb(v); ok {
				return p, true
			}
		}
	}
	return 0, false
}

// readDist: an option -> probability map, possibly one level down, or a list of {id|option|label,
// probability|p}.
func readDist(raw json.RawMessage, depth int) map[string]float64 {
	var flat map[string]float64
	if json.Unmarshal(raw, &flat) == nil && len(flat) > 0 {
		return flat
	}
	var list []map[string]json.RawMessage
	if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
		out := map[string]float64{}
		for _, it := range list {
			var id string
			for _, k := range []string{"id", "option", "label", "level", "value"} {
				if v, ok := it[k]; ok {
					if json.Unmarshal(v, &id) != nil {
						var n json.Number
						if json.Unmarshal(v, &n) == nil {
							id = n.String()
						}
					}
					if id != "" {
						break
					}
				}
			}
			for _, k := range []string{"probability", "p", "prob"} {
				if v, ok := it[k]; ok && id != "" {
					if p, ok := readProb(v); ok {
						out[id] = p
					}
				}
			}
		}
		return out
	}
	if depth > 1 {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	for _, pref := range []string{"probabilities", "options", "levels", "distribution", "choice", "score", "scores"} {
		if v, ok := m[pref]; ok {
			if d := readDist(v, depth+1); len(d) > 0 {
				return d
			}
		}
	}
	return nil
}
