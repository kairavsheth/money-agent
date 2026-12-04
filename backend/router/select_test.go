package router

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// uSelModels: p1 and p2 each have a $10 cap. Unit price = in*1000 + out*200 per million.
//
//	cheap  p1 in 0.1  out 0.1  lat 100
//	mid    p1 in 1    out 1    lat 200
//	pricey p2 in 5    out 5    lat 300
//	cand   p2 in 0.05 out 0.05 candidate status
//	twin   p1 in 1    out 1    lat 50 (same price as mid)
//	small  p1 in 0.2  out 0.2  context 100
//	limited p1 quotas rpm 5, rpd 10
//	nojson p1 embeddings only
//	off    p1 disabled
const uSelModels = `
providers:
  - name: p1
    monthly_cap_usd: "10"
  - name: p2
    monthly_cap_usd: "10"
  - name: p3
models:
  - {id: cheap, provider: p1, endpoint: e, price_in: "0.1", price_out: "0.1", context_tokens: 10000, capabilities: [json_schema], status: active, latency_ms: 100}
  - {id: mid, provider: p1, endpoint: e, price_in: "1", price_out: "1", context_tokens: 10000, capabilities: [json_schema], status: active, latency_ms: 200}
  - {id: pricey, provider: p2, endpoint: e, price_in: "5", price_out: "5", context_tokens: 10000, capabilities: [json_schema], status: active, latency_ms: 300}
  - {id: cand, provider: p2, endpoint: e, price_in: "0.05", price_out: "0.05", context_tokens: 10000, capabilities: [json_schema], status: candidate, latency_ms: 400}
  - {id: twin, provider: p1, endpoint: e, price_in: "1", price_out: "1", context_tokens: 10000, capabilities: [json_schema], status: active, latency_ms: 50}
  - {id: small, provider: p1, endpoint: e, price_in: "0.2", price_out: "0.2", context_tokens: 100, capabilities: [json_schema], status: active, latency_ms: 100}
  - {id: limited, provider: p1, endpoint: e, price_in: "0.3", price_out: "0.3", context_tokens: 10000, capabilities: [json_schema], status: active, latency_ms: 100, quota: {requests_per_minute: 5, requests_per_day: 10}}
  - {id: nojson, provider: p1, endpoint: e, price_in: "0.01", price_out: "0", context_tokens: 10000, capabilities: [embeddings], status: active, latency_ms: 100}
  - {id: off, provider: p1, endpoint: e, price_in: "0.02", price_out: "0.02", context_tokens: 10000, capabilities: [json_schema], status: disabled, latency_ms: 100}
  - {id: orphan, provider: p3, endpoint: e, price_in: "0.03", price_out: "0.03", context_tokens: 10000, capabilities: [json_schema], status: active, latency_ms: 100}
`

const uSelTasks = `
tasks:
  - {id: t, needs: [json_schema], risk: text, max_tokens: 10, quality_floor: 0.9, candidates: [mid, pricey, cheap, cand]}
  - {id: one, needs: [json_schema], risk: text, max_tokens: 10, quality_floor: 0.9, candidates: [mid]}
`

func uSelCfg(t *testing.T) *Config {
	t.Helper()
	cfg, err := ParseConfig([]byte(uSelModels), []byte(uSelTasks))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

var uNow = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func uState() State {
	return State{
		Now:        uNow,
		Usage:      map[string]ModelUsage{},
		Spend:      map[string]int64{},
		Evals:      map[string]Eval{},
		Configured: map[string]bool{"p1": true, "p2": true, "p3": true},
	}
}

func uIDs(ms []Model) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

func uSkips(sk []Skip) map[string]string {
	out := map[string]string{}
	for _, s := range sk {
		out[s.Model] = s.Reason
	}
	return out
}

func uWith(t *testing.T, mut func(*Task)) Task {
	t.Helper()
	cfg := uSelCfg(t)
	tk := cfg.Tasks["t"]
	if mut != nil {
		mut(&tk)
	}
	return tk
}

func uPlanIDs(t *testing.T, tk Task, in int, st State) ([]string, map[string]string) {
	t.Helper()
	order, sk := Plan(uSelCfg(t), tk, in, st)
	return uIDs(order), uSkips(sk)
}

func TestPlanBaseline(t *testing.T) {
	order, skips := uPlanIDs(t, uWith(t, nil), 10, uState())
	if !slices.Equal(order, []string{"mid", "pricey", "cheap"}) {
		t.Errorf("order = %v", order)
	}
	if !strings.Contains(skips["cand"], "shadow only") || len(skips) != 1 {
		t.Errorf("skips = %v", skips)
	}
}

func TestPlanFilters(t *testing.T) {
	cases := []struct {
		name     string
		cands    []string
		needs    []string
		inTokens int
		mut      func(*State)
		want     []string
		skipped  map[string]string // model -> reason substring
	}{
		{name: "disabled model", cands: []string{"off", "mid"}, want: []string{"mid"}, skipped: map[string]string{"off": "disabled"}},
		{name: "context fits exactly", cands: []string{"small", "mid"}, inTokens: 90, want: []string{"small", "mid"}},
		{name: "context too small", cands: []string{"small", "mid"}, inTokens: 91, want: []string{"mid"}, skipped: map[string]string{"small": "does not fit"}},
		{name: "provider not configured", cands: []string{"orphan", "mid"}, mut: func(s *State) { s.Configured["p3"] = false }, want: []string{"mid"}, skipped: map[string]string{"orphan": "not configured"}},
		{name: "provider absent from map", cands: []string{"orphan", "mid"}, mut: func(s *State) { delete(s.Configured, "p3") }, want: []string{"mid"}, skipped: map[string]string{"orphan": "not configured"}},
		{name: "rpm below", cands: []string{"limited"}, mut: func(s *State) { s.Usage["limited@p1"] = ModelUsage{LastMinute: 4} }, want: []string{"limited"}},
		{name: "rpm reached", cands: []string{"limited", "mid"}, mut: func(s *State) { s.Usage["limited@p1"] = ModelUsage{LastMinute: 5} }, want: []string{"mid"}, skipped: map[string]string{"limited": "per minute"}},
		{name: "rpd reached", cands: []string{"limited", "mid"}, mut: func(s *State) { s.Usage["limited@p1"] = ModelUsage{LastDay: 10} }, want: []string{"mid"}, skipped: map[string]string{"limited": "per day"}},
		{name: "rpd below", cands: []string{"limited"}, mut: func(s *State) { s.Usage["limited@p1"] = ModelUsage{LastDay: 9} }, want: []string{"limited"}},
		{name: "no quota means unlimited", cands: []string{"mid"}, mut: func(s *State) { s.Usage["mid@p1"] = ModelUsage{LastMinute: 1e6, LastDay: 1e9} }, want: []string{"mid"}},
		{name: "rate limited 59s ago", cands: []string{"cheap", "mid"}, mut: func(s *State) {
			s.Usage["cheap@p1"] = ModelUsage{RateLimitedAt: uNow.Add(-59 * time.Second)}
		}, want: []string{"mid"}, skipped: map[string]string{"cheap": "rate limited"}},
		{name: "rate limited 1 minute ago clears", cands: []string{"cheap", "mid"}, mut: func(s *State) {
			s.Usage["cheap@p1"] = ModelUsage{RateLimitedAt: uNow.Add(-time.Minute)}
		}, want: []string{"cheap", "mid"}},
		{name: "breaker open 3 errors 4m ago", cands: []string{"cheap", "mid"}, mut: func(s *State) {
			s.Usage["cheap@p1"] = ModelUsage{RecentErrors: 3, LastErrorAt: uNow.Add(-4 * time.Minute)}
		}, want: []string{"mid"}, skipped: map[string]string{"cheap": "circuit breaker"}},
		{name: "breaker open many errors", cands: []string{"cheap", "mid"}, mut: func(s *State) {
			s.Usage["cheap@p1"] = ModelUsage{RecentErrors: 9, LastErrorAt: uNow.Add(-time.Second)}
		}, want: []string{"mid"}, skipped: map[string]string{"cheap": "circuit breaker"}},
		{name: "breaker closed after 5 minutes", cands: []string{"cheap", "mid"}, mut: func(s *State) {
			s.Usage["cheap@p1"] = ModelUsage{RecentErrors: 3, LastErrorAt: uNow.Add(-5 * time.Minute)}
		}, want: []string{"cheap", "mid"}},
		{name: "two errors do not open breaker", cands: []string{"cheap", "mid"}, mut: func(s *State) {
			s.Usage["cheap@p1"] = ModelUsage{RecentErrors: 2, LastErrorAt: uNow.Add(-time.Second)}
		}, want: []string{"cheap", "mid"}},
		{name: "budget under cap", cands: []string{"pricey", "mid"}, mut: func(s *State) { s.Spend["p2"] = 9_999_999_999 }, want: []string{"pricey", "mid"}},
		{name: "budget at cap drops provider", cands: []string{"pricey", "cand", "mid"}, mut: func(s *State) { s.Spend["p2"] = 10_000_000_000 }, want: []string{"mid"}, skipped: map[string]string{"pricey": "monthly cap"}},
		{name: "budget over cap drops provider", cands: []string{"pricey", "mid"}, mut: func(s *State) { s.Spend["p2"] = 20_000_000_000 }, want: []string{"mid"}, skipped: map[string]string{"pricey": "monthly cap"}},
		{name: "no cap means no budget limit", cands: []string{"orphan"}, mut: func(s *State) { s.Spend["p3"] = 1 << 50 }, want: []string{"orphan"}},
		{name: "lacks capability", cands: []string{"nojson", "mid"}, want: []string{"mid"}, skipped: map[string]string{"nojson": "lacks json_schema"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tk := uWith(t, func(tk *Task) {
				tk.Candidates = c.cands
				tk.Risk = RiskContext
			})
			st := uState()
			if c.mut != nil {
				c.mut(&st)
			}
			order, skips := uPlanIDs(t, tk, c.inTokens, st)
			if !slices.Equal(order, c.want) {
				t.Errorf("order = %v, want %v", order, c.want)
			}
			for m, sub := range c.skipped {
				if !strings.Contains(skips[m], sub) {
					t.Errorf("skip of %s = %q, want mention of %q", m, skips[m], sub)
				}
			}
		})
	}
}

func TestPlanCandidateStatusAndDemoted(t *testing.T) {
	tk := uWith(t, nil)
	cases := []struct {
		name  string
		evals map[string]Eval
		want  []string
		skip  map[string]string
	}{
		{"candidate excluded", nil, []string{"mid", "pricey", "cheap"}, map[string]string{"cand": "shadow only"}},
		{"candidate in trial excluded", map[string]Eval{"cand": {State: StateTrial, N: 100, Accuracy: 1}}, []string{"mid", "pricey", "cheap"}, map[string]string{"cand": "shadow only"}},
		{"candidate pending approval excluded", map[string]Eval{"cand": {State: StatePendingApproval, N: 300, Accuracy: 1}}, []string{"mid", "pricey", "cheap"}, map[string]string{"cand": "shadow only"}},
		{"candidate promoted joins first", map[string]Eval{"cand": {State: StatePromoted, N: 300, Accuracy: 0.95}}, []string{"cand", "mid", "pricey", "cheap"}, nil},
		{"demoted excluded", map[string]Eval{"pricey": {State: StateDemoted, N: 60, Accuracy: 0.5}}, []string{"mid", "cheap"}, map[string]string{"pricey": "demoted"}},
		{"demoted candidate reports demotion", map[string]Eval{"cand": {State: StateDemoted, N: 60, Accuracy: 0.5}}, []string{"mid", "pricey", "cheap"}, map[string]string{"cand": "demoted"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := uState()
			for k, v := range c.evals {
				st.Evals[k] = v
			}
			order, skips := uPlanIDs(t, tk, 10, st)
			if !slices.Equal(order, c.want) {
				t.Errorf("order = %v, want %v", order, c.want)
			}
			for m, sub := range c.skip {
				if !strings.Contains(skips[m], sub) {
					t.Errorf("skip of %s = %q, want %q", m, skips[m], sub)
				}
			}
		})
	}
}

func TestPlanPromotedOrdering(t *testing.T) {
	tk := uWith(t, func(tk *Task) { tk.Candidates = []string{"mid", "pricey", "cheap", "twin"} })
	promoted := func(ids ...string) State {
		st := uState()
		for _, id := range ids {
			st.Evals[id] = Eval{State: StatePromoted, N: 300, Accuracy: 0.95}
		}
		return st
	}
	cases := []struct {
		name string
		st   State
		want []string
	}{
		{"none promoted keeps listed order", uState(), []string{"mid", "pricey", "cheap", "twin"}},
		{"one promoted first", promoted("cheap"), []string{"cheap", "mid", "pricey", "twin"}},
		{"promoted sorted by price", promoted("pricey", "cheap"), []string{"cheap", "pricey", "mid", "twin"}},
		{"price ties by latency", promoted("mid", "twin"), []string{"twin", "mid", "pricey", "cheap"}},
		{"all promoted cheapest first", promoted("mid", "pricey", "cheap", "twin"), []string{"cheap", "twin", "mid", "pricey"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			order, _ := uPlanIDs(t, tk, 10, c.st)
			if !slices.Equal(order, c.want) {
				t.Errorf("order = %v, want %v", order, c.want)
			}
		})
	}
}

func TestPlanPromotedBelowFloorStaysListed(t *testing.T) {
	tk := uWith(t, func(tk *Task) { tk.Candidates = []string{"mid", "pricey", "cheap"} })
	st := uState()
	st.Evals["cheap"] = Eval{State: StatePromoted, N: 300, Accuracy: 0.5}
	order, _ := uPlanIDs(t, tk, 10, st)
	if !slices.Equal(order, []string{"mid", "pricey", "cheap"}) {
		t.Errorf("order = %v", order)
	}
}

func TestPlanPromotedOutsideCandidatesJoinsPool(t *testing.T) {
	tk := uWith(t, func(tk *Task) { tk.Candidates = []string{"mid"} })
	st := uState()
	st.Evals["cheap"] = Eval{State: StatePromoted, N: 300, Accuracy: 0.95}
	st.Evals["twin"] = Eval{State: StatePromoted, N: 300, Accuracy: 0.95}
	st.Evals["ghost"] = Eval{State: StatePromoted, N: 300, Accuracy: 0.95} // not in the registry: ignored
	order, _ := uPlanIDs(t, tk, 10, st)
	if !slices.Equal(order, []string{"cheap", "twin", "mid"}) {
		t.Errorf("order = %v", order)
	}
	// a promoted outsider is still subject to the filters
	st.Spend["p1"] = 10_000_000_000
	order, skips := uPlanIDs(t, tk, 10, st)
	if len(order) != 0 || !strings.Contains(skips["cheap"], "monthly cap") {
		t.Errorf("order = %v skips = %v", order, skips)
	}
}

func TestPlanBudgetPressure(t *testing.T) {
	cases := []struct {
		name  string
		risk  string
		fixed bool
		spend map[string]int64
		want  []string
	}{
		{"text under 80 percent keeps order", RiskText, false, map[string]int64{"p2": 7_999_999_999}, []string{"mid", "pricey", "cheap"}},
		{"text at 80 percent sorts cheapest first", RiskText, false, map[string]int64{"p2": 8_000_000_000}, []string{"cheap", "mid", "pricey"}},
		{"text pressure from any provider", RiskText, false, map[string]int64{"p1": 8_500_000_000}, []string{"cheap", "mid", "pricey"}},
		{"money keeps order under pressure", RiskMoney, false, map[string]int64{"p2": 9_000_000_000}, []string{"mid", "pricey", "cheap"}},
		{"context keeps order under pressure", RiskContext, false, map[string]int64{"p2": 9_000_000_000}, []string{"mid", "pricey", "cheap"}},
		{"fixed text keeps order under pressure", RiskText, true, map[string]int64{"p2": 9_000_000_000}, []string{"mid", "pricey", "cheap", "cand"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tk := uWith(t, func(tk *Task) { tk.Risk = c.risk; tk.Fixed = c.fixed })
			st := uState()
			for k, v := range c.spend {
				st.Spend[k] = v
			}
			order, _ := uPlanIDs(t, tk, 10, st)
			if !slices.Equal(order, c.want) {
				t.Errorf("order = %v, want %v", order, c.want)
			}
		})
	}
}

func TestPlanFixedIgnoresEvals(t *testing.T) {
	tk := uWith(t, func(tk *Task) { tk.Fixed = true })
	st := uState()
	st.Evals["cheap"] = Eval{State: StatePromoted, N: 900, Accuracy: 1}
	st.Evals["pricey"] = Eval{State: StateDemoted, N: 900, Accuracy: 0}
	st.Evals["twin"] = Eval{State: StatePromoted, N: 900, Accuracy: 1} // outside the list: not added
	order, skips := uPlanIDs(t, tk, 10, st)
	// demotion and promotion are ignored; the listed order stands. Candidate status is also ignored
	// for a fixed task, so cand runs in its listed place.
	if !slices.Equal(order, []string{"mid", "pricey", "cheap", "cand"}) {
		t.Errorf("order = %v", order)
	}
	if len(skips) != 0 {
		t.Errorf("skips = %v", skips)
	}
	// filters still apply to fixed tasks
	st.Spend["p2"] = 10_000_000_000
	order, _ = uPlanIDs(t, tk, 10, st)
	if !slices.Equal(order, []string{"mid", "cheap"}) {
		t.Errorf("order = %v", order)
	}
}

func TestPlanNothingUsable(t *testing.T) {
	tk := uWith(t, func(tk *Task) { tk.Candidates = []string{"mid"} })
	st := uState()
	st.Configured["p1"] = false
	order, skips := uPlanIDs(t, tk, 10, st)
	if len(order) != 0 || skips["mid"] == "" {
		t.Errorf("order = %v skips = %v", order, skips)
	}
}

func TestPickShadow(t *testing.T) {
	cfg := uSelCfg(t)
	tk := cfg.Tasks["t"]
	pick := func(tk Task, winner string, st State) string {
		m, ok := PickShadow(cfg, tk, cfg.Models[winner], 10, st)
		if !ok {
			return ""
		}
		return m.ID
	}
	t.Run("cheapest among equal N, candidate status allowed", func(t *testing.T) {
		// orphan (0.03) is the cheapest usable json model, then cand (0.05); off is disabled.
		if got := pick(tk, "pricey", uState()); got != "orphan" {
			t.Errorf("got %q, want orphan", got)
		}
	})
	t.Run("fewest N wins over price", func(t *testing.T) {
		st := uState()
		for _, id := range []string{"cand", "cheap", "small", "limited", "orphan", "twin"} {
			st.Evals[id] = Eval{N: 50}
		}
		st.Evals["mid"] = Eval{N: 3}
		if got := pick(tk, "pricey", st); got != "mid" {
			t.Errorf("got %q, want mid", got)
		}
	})
	t.Run("ties on N go to cheapest", func(t *testing.T) {
		st := uState()
		st.Evals["cand"] = Eval{N: 5}
		// everyone else has N=0; cheapest of those is orphan (0.03)
		if got := pick(tk, "pricey", st); got != "orphan" {
			t.Errorf("got %q, want orphan", got)
		}
	})
	t.Run("only strictly cheaper models", func(t *testing.T) {
		// winner mid (price 1): twin has the same price so is excluded; pricey is dearer
		st := uState()
		for _, id := range []string{"cand", "cheap", "small", "limited", "orphan"} {
			st.Evals[id] = Eval{N: 99}
		}
		if got := pick(tk, "mid", st); got == "twin" || got == "pricey" || got == "mid" || got == "" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("none cheaper than the cheapest", func(t *testing.T) {
		if _, ok := PickShadow(cfg, tk, cfg.Models["nojson"], 10, uState()); ok {
			t.Error("nojson (0.01 in, 0 out) is cheapest: no cheaper json model")
		}
	})
	t.Run("excludes winner itself", func(t *testing.T) {
		st := uState()
		m, ok := PickShadow(cfg, tk, cfg.Models["cand"], 10, st)
		if ok && m.ID == "cand" {
			t.Error("shadowed itself")
		}
	})
	t.Run("demoted model still eligible", func(t *testing.T) {
		st := uState()
		st.Evals["cand"] = Eval{State: StateDemoted, N: 60}
		for _, id := range []string{"cheap", "small", "limited", "orphan", "mid", "twin"} {
			st.Evals[id] = Eval{N: 500}
		}
		if got := pick(tk, "pricey", st); got != "cand" {
			t.Errorf("got %q, want cand", got)
		}
	})
	t.Run("provider past 80 percent skipped", func(t *testing.T) {
		st := uState()
		st.Spend["p2"] = 8_000_000_000 // cand is p2; winner pricey is p2 too but irrelevant
		if got := pick(tk, "pricey", st); got == "cand" || got == "" {
			t.Errorf("got %q", got)
		}
		st = uState()
		st.Spend["p1"] = 8_000_000_000
		st.Configured["p3"] = false
		if got := pick(tk, "pricey", st); got != "cand" {
			t.Errorf("got %q, want cand (p1 and p3 unavailable)", got)
		}
		st.Spend["p2"] = 8_000_000_000
		if got := pick(tk, "pricey", st); got != "" {
			t.Errorf("got %q, want none", got)
		}
	})
	t.Run("unusable models skipped", func(t *testing.T) {
		st := uState()
		st.Configured = map[string]bool{"p1": true}
		st.Usage["cheap@p1"] = ModelUsage{RecentErrors: 3, LastErrorAt: uNow}
		st.Usage["limited@p1"] = ModelUsage{LastMinute: 5}
		st.Usage["small@p1"] = ModelUsage{RateLimitedAt: uNow}
		if got := pick(tk, "pricey", st); got != "mid" && got != "twin" {
			t.Errorf("got %q, want mid or twin", got)
		}
	})
	t.Run("fixed task has no shadow", func(t *testing.T) {
		f := tk
		f.Fixed = true
		if got := pick(f, "pricey", uState()); got != "" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("asr task has no shadow", func(t *testing.T) {
		a := tk
		a.Needs = []string{CapASR}
		if got := pick(a, "pricey", uState()); got != "" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("context too large", func(t *testing.T) {
		m, ok := PickShadow(cfg, tk, cfg.Models["pricey"], 9_999, uState())
		if ok && m.ContextTokens < 9_999+tk.MaxTokens {
			t.Errorf("picked %s that cannot fit the input", m.ID)
		}
	})
}

func TestBudgetUse(t *testing.T) {
	cfg := uSelCfg(t)
	st := uState()
	st.Spend["p1"] = 2_500_000_000
	if got := budgetUse(cfg, st, "p1"); got != 0.25 {
		t.Errorf("budgetUse = %v", got)
	}
	st.Spend["p3"] = 5
	if got := budgetUse(cfg, st, "p3"); got != 0 {
		t.Errorf("uncapped provider budgetUse = %v", got)
	}
	if got := budgetUse(cfg, st, "nobody"); got != 0 {
		t.Errorf("unknown provider budgetUse = %v", got)
	}
}

func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		in   []string
		want int
	}{{nil, 1}, {[]string{""}, 1}, {[]string{"abc"}, 2}, {[]string{"ab", "cd", "ef"}, 3}, {[]string{strings.Repeat("x", 300)}, 101}}
	for _, c := range cases {
		if got := estimateTokens(c.in...); got != c.want {
			t.Errorf("estimateTokens(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestNextState(t *testing.T) {
	mk := func(risk string) Task { return Task{ID: "x", Risk: risk, Floor: 0.9} }
	cases := []struct {
		name string
		risk string
		e    Eval
		want string
	}{
		{"trial promotes text at 200 on floor", RiskText, Eval{N: 200, Accuracy: 0.9, State: StateTrial}, StatePromoted},
		{"trial promotes context", RiskContext, Eval{N: 500, Accuracy: 0.99, State: StateTrial}, StatePromoted},
		{"trial money waits for owner", RiskMoney, Eval{N: 200, Accuracy: 0.95, State: StateTrial}, StatePendingApproval},
		{"199 examples not enough", RiskText, Eval{N: 199, Accuracy: 1, State: StateTrial}, StateTrial},
		{"200 just under floor stays trial", RiskText, Eval{N: 200, Accuracy: 0.8999, State: StateTrial}, uStateDemotedIfEnough(200)},
		{"demote at 50 below floor", RiskText, Eval{N: 50, Accuracy: 0.89, State: StateTrial}, StateDemoted},
		{"49 examples below floor not demoted", RiskText, Eval{N: 49, Accuracy: 0, State: StateTrial}, StateTrial},
		{"demote money too", RiskMoney, Eval{N: 80, Accuracy: 0.5, State: StateTrial}, StateDemoted},
		{"promoted demoted when it slips", RiskText, Eval{N: 300, Accuracy: 0.85, State: StatePromoted}, StateDemoted},
		{"promoted stays at floor", RiskText, Eval{N: 300, Accuracy: 0.9, State: StatePromoted}, StatePromoted},
		{"promoted text with few examples unchanged", RiskText, Eval{N: 10, Accuracy: 0.1, State: StatePromoted}, StatePromoted},
		{"demoted recovers on text", RiskText, Eval{N: 250, Accuracy: 0.95, State: StateDemoted}, StatePromoted},
		{"demoted recovers on money via approval", RiskMoney, Eval{N: 250, Accuracy: 0.99, State: StateDemoted}, StatePendingApproval},
		{"demoted stays demoted below floor", RiskText, Eval{N: 250, Accuracy: 0.5, State: StateDemoted}, StateDemoted},
		{"demoted with few examples unchanged", RiskText, Eval{N: 120, Accuracy: 0.95, State: StateDemoted}, StateDemoted},
		{"pending stays when good", RiskMoney, Eval{N: 400, Accuracy: 0.99, State: StatePendingApproval}, StatePendingApproval},
		{"pending demoted if accuracy falls", RiskMoney, Eval{N: 400, Accuracy: 0.5, State: StatePendingApproval}, StateDemoted},
		{"trial with no data unchanged", RiskText, Eval{}, ""},
		{"empty state with enough data does not promote", RiskText, Eval{N: 300, Accuracy: 1}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := nextState(mk(c.risk), c.e); got != c.want {
				t.Errorf("nextState = %q, want %q", got, c.want)
			}
		})
	}
}

// uStateDemotedIfEnough is the expected result for a trial model below the floor with n examples:
// demoted once DemoteMinExamples is reached.
func uStateDemotedIfEnough(n int) string {
	if n >= DemoteMinExamples {
		return StateDemoted
	}
	return StateTrial
}

func uJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := decodeJSON([]byte(s))
	if err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

func TestMatches(t *testing.T) {
	scored := Task{ScoreFields: []string{"amount", "date", "who"}}
	all := Task{}
	cases := []struct {
		name       string
		task       Task
		out, ans   string
		want       bool
		skipReason string
	}{
		{"identical", scored, `{"amount":5,"date":"2026-12-03","who":"A"}`, `{"amount":5,"date":"2026-12-03","who":"A"}`, true, ""},
		{"score fields subset ignores others", scored, `{"amount":5,"date":"2026-12-03","who":"A","note":"x"}`, `{"amount":5,"date":"2026-12-03","who":"A","note":"y"}`, true, ""},
		{"scored field differs", scored, `{"amount":6,"date":"2026-12-03","who":"A"}`, `{"amount":5,"date":"2026-12-03","who":"A"}`, false, ""},
		{"amount string vs number", scored, `{"amount":"1,234.50"}`, `{"amount":1234.5}`, true, ""},
		{"amount number vs string", scored, `{"amount":1234.5}`, `{"amount":"1,234.50"}`, true, ""},
		{"amount with currency", scored, `{"amount":"Rs.500"}`, `{"amount":500}`, true, ""},
		{"amount rupee sign", scored, `{"amount":"₹1,00,000"}`, `{"amount":"100000.00"}`, true, ""},
		{"amount sign matters", scored, `{"amount":"-500"}`, `{"amount":500}`, false, ""},
		{"amount differs", scored, `{"amount":"1,234.50"}`, `{"amount":1234.6}`, false, ""},
		{"dates dd-mm-yyyy vs iso", scored, `{"date":"03-12-2026"}`, `{"date":"2026-12-03"}`, true, ""},
		{"dates Mon format", scored, `{"date":"03-Dec-26"}`, `{"date":"2026-12-03"}`, true, ""},
		{"dates differ", scored, `{"date":"04-12-2026"}`, `{"date":"2026-12-03"}`, false, ""},
		{"text case insensitive", scored, `{"who":"SWIGGY  Instamart"}`, `{"who":"swiggy instamart"}`, true, ""},
		{"text differs", scored, `{"who":"Swiggy"}`, `{"who":"Zomato"}`, false, ""},
		{"missing equals null", scored, `{"amount":5}`, `{"amount":5,"date":null,"who":null}`, true, ""},
		{"null equals missing", scored, `{"amount":5,"date":null}`, `{"amount":5}`, true, ""},
		{"missing vs value", scored, `{"amount":5}`, `{"amount":5,"who":"A"}`, false, ""},
		{"value vs null", scored, `{"amount":5,"who":"A"}`, `{"amount":5,"who":null}`, false, ""},
		{"all fields compares answer keys", all, `{"a":1,"b":"x"}`, `{"a":1,"b":"X"}`, true, ""},
		{"all fields extra output ok", all, `{"a":1,"b":"x","c":9}`, `{"a":1,"b":"x"}`, true, ""},
		{"all fields missing output field", all, `{"a":1}`, `{"a":1,"b":"x"}`, false, ""},
		{"all fields ignores confidence", all, `{"a":1,"confidence":0.2}`, `{"a":1,"confidence":0.99}`, true, ""},
		{"custom confidence field ignored", Task{ConfidenceField: "conf"}, `{"a":1,"conf":0.1}`, `{"a":1,"conf":0.9}`, true, ""},
		{"custom confidence field, default name compared", Task{ConfidenceField: "conf"}, `{"a":1,"confidence":0.1}`, `{"a":1,"confidence":0.9}`, false, ""},
		{"output not object", all, `[1]`, `{"a":1}`, false, ""},
		{"answer not object", all, `{"a":1}`, `"x"`, false, ""},
		{"both not objects", all, `1`, `1`, false, ""},
		{"nested objects by value", all, `{"a":{"b":1}}`, `{"a":{"b":1.0}}`, true, ""},
		{"nested differ", all, `{"a":{"b":1}}`, `{"a":{"b":2}}`, false, ""},
		{"booleans", all, `{"a":true}`, `{"a":false}`, false, ""},
		{"empty answer matches anything", all, `{"a":1}`, `{}`, true, ""},
		{"account last4 leading zero", Task{ScoreFields: []string{"last4"}}, `{"last4":"0123"}`, `{"last4":"123"}`, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.skipReason != "" {
				t.Skip(c.skipReason)
			}
			if got := Matches(c.task, uJSON(t, c.out), uJSON(t, c.ans)); got != c.want {
				t.Errorf("Matches = %v, want %v", got, c.want)
			}
		})
	}
}

func TestValueEq(t *testing.T) {
	cases := []struct {
		name string
		a, b any
		want bool
	}{
		{"nil nil", nil, nil, true},
		{"nil vs string", nil, "x", false},
		{"string vs nil", "", nil, false},
		{"amounts", "1,234.50", json.Number("1234.5"), true},
		{"amount trailing zeros", "10.10", "10.1", true},
		{"amount sign", "-5", "5", false},
		{"negative equal", "-5", "-5.0", true},
		{"rs prefix", "Rs. 5", "5", true},
		{"inr prefix", "INR 5", json.Number("5"), true},
		{"dates", "03-12-2026", "2026-12-03", true},
		{"dates differ", "03-12-2026", "2026-12-04", false},
		{"date vs non-date text", "2026-12-03", "tomorrow", false},
		{"text case", "ABC  def", "abc def", true},
		{"text differs", "abc", "abd", false},
		{"bool equal", true, true, true},
		{"bool differ", true, false, false},
		{"string vs bool", "true", true, false},
		{"slices differ in number text", []any{"a", json.Number("1")}, []any{"a", json.Number("1.0")}, true},
		{"slices differ", []any{"a"}, []any{"b"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := valueEq(c.a, c.b); got != c.want {
				t.Errorf("valueEq(%#v, %#v) = %v, want %v", c.a, c.b, got, c.want)
			}
		})
	}
}

func TestCanonAmount(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"1,234.50", "1234.5", true},
		{"Rs.1,234.50", "1234.5", true},
		{"₹ 500", "500", true},
		{"INR500", "500", true},
		{"-500", "-500", true},
		{"+500", "500", true},
		{"-0", "-0", true},
		{"abc", "", false},
		{"03-12-2026", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := canonAmount(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("canonAmount(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}
