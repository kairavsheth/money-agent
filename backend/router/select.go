package router

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Selection is pure: given the config, the task, the size of the input and what the call log says
// about each model and provider, it returns the models to try in order and why the rest were
// dropped. Nothing here reads the database or the clock.

// Evaluation and promotion thresholds (AGENTS.md, Model routing: Evaluation).
const (
	PromoteMinExamples = 200 // promotion needs at least this many scored examples at or above the floor
	DemoteMinExamples  = 50  // rolling accuracy below the floor demotes once this many are scored
	EvalWindow         = 500 // rolling accuracy is over the most recent scored calls
	budgetPressure     = 0.8 // past 80% of a provider's cap, text tasks go cheapest first
	breakerErrors      = 3   // this many errors in a row open a model's circuit breaker
	breakerCooldown    = 5 * time.Minute
	rateLimitCooldown  = time.Minute
)

// Eval states.
const (
	StateTrial           = "trial"
	StatePendingApproval = "pending_approval"
	StatePromoted        = "promoted"
	StateDemoted         = "demoted"
)

// Eval is a model's record on one task (model_eval).
type Eval struct {
	N        int
	Accuracy float64
	Brier    *float64
	State    string
}

// ModelUsage is what the call log says about one route of a model right now.
type ModelUsage struct {
	LastMinute    int
	LastDay       int
	RecentErrors  int       // consecutive error/timeout outcomes, most recent first
	LastErrorAt   time.Time // when the most recent of those happened
	RateLimitedAt time.Time // the most recent rate_limited outcome
}

// State is everything selection needs besides the config.
type State struct {
	Now        time.Time
	Usage      map[string]ModelUsage // by RouteKey(model, provider)
	Spend      map[string]int64      // nano-USD this month, by provider
	RouteSpend map[string]int64      // nano-USD this month, by RouteKey(model, provider)
	Evals      map[string]Eval       // by model id, for this task
	Configured map[string]bool       // providers with credentials
}

// Skip is a model left out, and why.
type Skip struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// estimateTokens is a deliberately high estimate (about 3 characters per token), so a call that
// might not fit is never sent.
func estimateTokens(s ...string) int {
	n := 0
	for _, x := range s {
		n += len(x)
	}
	return n/3 + 1
}

// budgetUse is the share of a provider's monthly cap spent; 0 when it has no cap.
func budgetUse(cfg *Config, st State, provider string) float64 {
	p := cfg.Providers[provider]
	if p.MonthlyCap <= 0 {
		return 0
	}
	return float64(st.Spend[provider]) / float64(p.MonthlyCap)
}

// routeUse is the larger of the route's provider cap use and its own cap use.
func routeUse(cfg *Config, st State, modelID string, rt Route) float64 {
	u := budgetUse(cfg, st, rt.Provider)
	if rt.MonthlyCap > 0 {
		u = max(u, float64(st.RouteSpend[RouteKey(modelID, rt.Provider)])/float64(rt.MonthlyCap))
	}
	return u
}

// usable reports why m can't take a call right now ("" when it can). It covers what applies to live
// and shadow calls alike: capabilities and fit, then at least one route that can take the call.
func usable(cfg *Config, t Task, m Model, inTokens int, st State) string {
	_, reason := usableRoutes(cfg, t, m, inTokens, st)
	return reason
}

// usableRoutes is m with Routes cut to the routes that can take a call now, in priority order, or
// the reason none can.
func usableRoutes(cfg *Config, t Task, m Model, inTokens int, st State) (Model, string) {
	if m.Status == StatusDisabled {
		return m, "disabled"
	}
	for _, n := range t.Needs {
		if !m.Has(n) {
			return m, "lacks " + n
		}
	}
	if !m.PerMinute && inTokens+t.MaxTokens > m.ContextTokens {
		return m, fmt.Sprintf("input of about %d tokens does not fit %d", inTokens, m.ContextTokens)
	}
	var ok []Route
	var reasons []string
	for _, rt := range m.Routes {
		if r := routeReason(cfg, m, rt, st); r != "" {
			reasons = append(reasons, r)
			continue
		}
		ok = append(ok, rt)
	}
	if len(ok) == 0 {
		return m, strings.Join(reasons, "; ")
	}
	out := m
	out.Routes = ok
	out.Provider, out.Endpoint = ok[0].Provider, ok[0].Endpoint
	return out, ""
}

// routeReason is why one route can't take a call ("" when it can): provider, quota, breaker, budget.
func routeReason(cfg *Config, m Model, rt Route, st State) string {
	if !st.Configured[rt.Provider] {
		return "provider " + rt.Provider + " not configured"
	}
	q := m.Quota
	if rt.Quota != nil {
		q = *rt.Quota
	}
	u := st.Usage[RouteKey(m.ID, rt.Provider)]
	via := ""
	if len(m.Routes) > 1 {
		via = " via " + rt.Provider
	}
	if q.RequestsPerMinute > 0 && u.LastMinute >= q.RequestsPerMinute {
		return "over requests per minute" + via
	}
	if q.RequestsPerDay > 0 && u.LastDay >= q.RequestsPerDay {
		return "over requests per day" + via
	}
	if !u.RateLimitedAt.IsZero() && st.Now.Sub(u.RateLimitedAt) < rateLimitCooldown {
		return "rate limited" + via
	}
	if u.RecentErrors >= breakerErrors && st.Now.Sub(u.LastErrorAt) < breakerCooldown {
		return "circuit breaker open" + via
	}
	if budgetUse(cfg, st, rt.Provider) >= 1 {
		return "provider " + rt.Provider + " over its monthly cap"
	}
	if rt.MonthlyCap > 0 && routeUse(cfg, st, m.ID, rt) >= 1 {
		return "route " + rt.Provider + " over its monthly cap"
	}
	return ""
}

// Plan orders the models to try for one live call. Each returned model's Routes holds only the
// routes that can take the call, in the priority order models.yaml gives them.
//
//  1. The pool is the task's candidates plus any model promoted on this task.
//  2. Drop models that are disabled, lack a capability, can't fit the input, are over quota or
//     budget, or whose breaker is open; drop candidate-status models that aren't promoted (they run
//     in shadow only) and models demoted on this task.
//  3. Promoted models (proven at or above the floor) come first, cheapest first, ties to lower
//     latency; then the remaining candidates in the order tasks.yaml lists them.
//  4. Past 80% of a provider's cap, a text task takes everything cheapest first.
//
// A fixed task (tax-rule extraction and checking) skips 1, 3 and 4 and ignores evaluations.
func Plan(cfg *Config, t Task, inTokens int, st State) (order []Model, skipped []Skip) {
	pool := slices.Clone(t.Candidates)
	if !t.Fixed {
		var promoted []string
		for id, e := range st.Evals {
			if e.State == StatePromoted && !slices.Contains(pool, id) {
				if _, ok := cfg.Models[id]; ok {
					promoted = append(promoted, id)
				}
			}
		}
		sort.Strings(promoted)
		pool = append(pool, promoted...)
	}
	var proven, listed []Model
	for _, id := range pool {
		e := st.Evals[id]
		m, reason := usableRoutes(cfg, t, cfg.Models[id], inTokens, st)
		if reason == "" && !t.Fixed {
			switch {
			case e.State == StateDemoted:
				reason = fmt.Sprintf("demoted on %s (accuracy %.3f below floor %.3f)", t.ID, e.Accuracy, t.Floor)
			case m.Status == StatusCandidate && e.State != StatePromoted:
				reason = "candidate: shadow only until promoted"
			}
		}
		if reason != "" {
			skipped = append(skipped, Skip{id, reason})
			continue
		}
		if !t.Fixed && e.State == StatePromoted && e.Accuracy >= t.Floor {
			proven = append(proven, m)
		} else {
			listed = append(listed, m)
		}
	}
	byPrice := func(a, b Model) int {
		if d := a.unitPrice() - b.unitPrice(); d != 0 {
			if d < 0 {
				return -1
			}
			return 1
		}
		return a.LatencyMS - b.LatencyMS
	}
	slices.SortStableFunc(proven, byPrice)
	order = append(proven, listed...)
	if t.Risk == RiskText && !t.Fixed {
		for _, m := range order {
			if routeUse(cfg, st, m.ID, m.Routes[0]) >= budgetPressure {
				slices.SortStableFunc(order, byPrice)
				break
			}
		}
	}
	return order, skipped
}

// PickShadow chooses the model that shadows a successful live call by winner: a model cheaper than
// the winner that has the needed capabilities and room in its quota and budget, preferring the one
// with the fewest scored examples (to learn about it fastest), then the cheapest. Candidate-status
// and demoted models are eligible: shadowing is how they earn promotion or recover. Only routes
// below 80% of their caps run shadows; the returned model's Routes holds those.
func PickShadow(cfg *Config, t Task, winner Model, inTokens int, st State) (Model, bool) {
	if t.Fixed || t.kind() == KindASR {
		return Model{}, false
	}
	var pool []Model
	for _, m := range cfg.Models {
		if m.ID == winner.ID || m.unitPrice() >= winner.unitPrice() {
			continue
		}
		if m, ok := shadowRoutes(cfg, t, m, inTokens, st); ok {
			pool = append(pool, m)
		}
	}
	if len(pool) == 0 {
		return Model{}, false
	}
	slices.SortFunc(pool, func(a, b Model) int {
		if d := st.Evals[a.ID].N - st.Evals[b.ID].N; d != 0 {
			return d
		}
		if d := a.unitPrice() - b.unitPrice(); d != 0 {
			if d < 0 {
				return -1
			}
			return 1
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return pool[0], true
}

// nextState applies promotion and demotion after an evaluation update. It never promotes a money
// task on its own: that waits for the owner.
func nextState(t Task, e Eval) string {
	switch {
	case e.N >= DemoteMinExamples && e.Accuracy < t.Floor:
		return StateDemoted
	case e.N >= PromoteMinExamples && e.Accuracy >= t.Floor && (e.State == StateTrial || e.State == StateDemoted):
		if t.Risk == RiskMoney {
			return StatePendingApproval
		}
		return StatePromoted
	}
	return e.State
}

// shadowRoutes is m with Routes cut to those that may run a shadow call now: usable and below 80%
// of their caps.
func shadowRoutes(cfg *Config, t Task, m Model, inTokens int, st State) (Model, bool) {
	m, reason := usableRoutes(cfg, t, m, inTokens, st)
	if reason != "" {
		return m, false
	}
	var ok []Route
	for _, rt := range m.Routes {
		if routeUse(cfg, st, m.ID, rt) < budgetPressure {
			ok = append(ok, rt)
		}
	}
	if len(ok) == 0 {
		return m, false
	}
	m.Routes = ok
	m.Provider, m.Endpoint = ok[0].Provider, ok[0].Endpoint
	return m, true
}
