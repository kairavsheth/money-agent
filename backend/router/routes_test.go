package router

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Routes: one model reached through two providers, in priority order, each with its own budget.

const rtModels = `
providers:
  - {name: direct, monthly_cap_usd: "5"}
  - {name: cloud, monthly_cap_usd: "5"}
models:
  - id: claude
    price_in: "1"
    price_out: "5"
    context_tokens: 100000
    capabilities: [json_schema]
    status: active
    latency_ms: 1000
    routes:
      - {provider: direct, endpoint: claude-direct, monthly_cap_usd: "0.000002"}
      - {provider: cloud, endpoint: global.claude, price_in: "2", price_out: "10"}
  - {id: backup, provider: cloud, endpoint: backup-v1, price_in: "3", price_out: "3", context_tokens: 100000,
     capabilities: [json_schema], status: active, latency_ms: 1000}
`

const rtTasks = `
tasks:
  - {id: tag, needs: [json_schema], risk: context, latency_ms: 3000, quality_floor: 0.9, score_fields: [tag],
     shadow_rate: 0, candidates: [claude, backup]}
`

func TestParseRoutes(t *testing.T) {
	cfg, err := ParseConfig([]byte(rtModels), []byte(rtTasks))
	if err != nil {
		t.Fatal(err)
	}
	m := cfg.Models["claude"]
	if len(m.Routes) != 2 || m.Provider != "direct" || m.Endpoint != "claude-direct" {
		t.Fatalf("got %+v", m)
	}
	v := m.Via(m.Routes[1])
	if v.Provider != "cloud" || v.Endpoint != "global.claude" || v.PriceIn != 2_000_000_000 || v.PriceOut != 10_000_000_000 {
		t.Fatalf("via %+v", v)
	}
	if d := m.Via(m.Routes[0]); d.PriceIn != 1_000_000_000 {
		t.Fatalf("route without override should keep the model price, got %d", d.PriceIn)
	}
	if b := cfg.Models["backup"]; len(b.Routes) != 1 || b.Routes[0].Endpoint != "backup-v1" {
		t.Fatalf("short form not normalised: %+v", b.Routes)
	}
	for name, bad := range map[string]string{
		"both forms":     `{id: x, provider: direct, endpoint: e, routes: [{provider: cloud, endpoint: f}]`,
		"neither":        `{id: x`,
		"unknown":        `{id: x, routes: [{provider: nope, endpoint: f}]`,
		"duplicate":      `{id: x, routes: [{provider: cloud, endpoint: f}, {provider: cloud, endpoint: g}]`,
		"empty endpoint": `{id: x, routes: [{provider: cloud}]`,
	} {
		y := "providers: [{name: direct}, {name: cloud}]\nmodels:\n  - " + bad +
			`, price_in: "1", price_out: "1", context_tokens: 10, capabilities: [json_schema], status: active}` + "\n"
		if _, err := ParseConfig([]byte(y), []byte("tasks: []\n")); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestPlanRoutes(t *testing.T) {
	cfg, err := ParseConfig([]byte(rtModels), []byte(rtTasks))
	if err != nil {
		t.Fatal(err)
	}
	task := cfg.Tasks["tag"]
	base := func() State {
		return State{Now: uNow, Usage: map[string]ModelUsage{}, Spend: map[string]int64{}, RouteSpend: map[string]int64{},
			Evals: map[string]Eval{}, Configured: map[string]bool{"direct": true, "cloud": true}}
	}
	routes := func(st State) string {
		order, skipped := Plan(cfg, task, 10, st)
		var out []string
		for _, m := range order {
			var ps []string
			for _, r := range m.Routes {
				ps = append(ps, r.Provider)
			}
			out = append(out, m.ID+"["+strings.Join(ps, ",")+"]")
		}
		for _, s := range skipped {
			out = append(out, "skip "+s.Model+": "+s.Reason)
		}
		return strings.Join(out, " ")
	}
	cases := []struct {
		name string
		mut  func(*State)
		want string
	}{
		{"both routes in order", func(*State) {}, "claude[direct,cloud] backup[cloud]"},
		{"unconfigured provider drops its route", func(s *State) { s.Configured["direct"] = false },
			"claude[cloud] backup[cloud]"},
		{"route cap reached", func(s *State) { s.RouteSpend["claude@direct"] = 2000 }, "claude[cloud] backup[cloud]"},
		{"provider cap reached", func(s *State) { s.Spend["cloud"] = 5_000_000_000 },
			"claude[direct] skip backup: provider cloud over its monthly cap"},
		{"breaker is per route", func(s *State) {
			s.Usage["claude@direct"] = ModelUsage{RecentErrors: 3, LastErrorAt: uNow}
		}, "claude[cloud] backup[cloud]"},
		{"every route out", func(s *State) {
			s.Configured["direct"] = false
			s.Usage["claude@cloud"] = ModelUsage{RateLimitedAt: uNow}
		}, "backup[cloud] skip claude: provider direct not configured; rate limited via cloud"},
	}
	for _, c := range cases {
		st := base()
		c.mut(&st)
		if got := routes(st); got != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.name, got, c.want)
		}
	}
}

// routeFake answers by RouteKey(model, provider).
type routeFake struct {
	by    map[string]func(Request) (Response, error)
	calls []string
}

func (f *routeFake) Call(_ context.Context, req Request) (Response, error) {
	k := RouteKey(req.Model.ID, req.Model.Provider)
	f.calls = append(f.calls, k+"="+req.Model.Endpoint)
	if fn, ok := f.by[k]; ok {
		return fn(req)
	}
	return Response{}, &ProviderError{Provider: req.Model.Provider, Status: 500, Msg: "no script"}
}

func newRouteIT(t *testing.T) (*itEnv, *routeFake) {
	t.Helper()
	e := newIT(t)
	cfg, err := ParseConfig([]byte(rtModels), []byte(rtTasks))
	if err != nil {
		t.Fatal(err)
	}
	f := &routeFake{by: map[string]func(Request) (Response, error){}}
	e.r.Cfg = cfg
	e.r.Providers = map[string]Provider{"direct": f, "cloud": f}
	return e, f
}

func (e *itEnv) tag(t *testing.T) (*Result, error) {
	t.Helper()
	return e.r.Run(context.Background(), Call{HouseholdID: e.hh, Task: "tag", Subject: "x", Input: "coffee",
		Schema: json.RawMessage(tagSchema)})
}

func (e *itEnv) callLog(t *testing.T) string {
	t.Helper()
	rows, err := e.db.Sys.Query(context.Background(), `SELECT model_id, provider, attempt, outcome, cost_nanousd FROM model_call ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m, p, o string
		var a int
		var c int64
		if err := rows.Scan(&m, &p, &a, &o, &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s@%s/%d/%s/%d", m, p, a, o, c))
	}
	return strings.Join(out, " ")
}

func TestIntegrationRouteFallsThroughOnProviderError(t *testing.T) {
	e, f := newRouteIT(t)
	f.by["claude@direct"] = failing
	f.by["claude@cloud"] = answer(`{"tag":"food"}`)
	res, err := e.tag(t)
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "claude" || res.StepUps != 0 {
		t.Fatalf("got %s after %d step-ups", res.Model, res.StepUps)
	}
	if got := strings.Join(f.calls, " "); got != "claude@direct=claude-direct claude@cloud=global.claude" {
		t.Fatalf("calls %s", got)
	}
	// cloud route prices: 1000 in at 2/M + 100 out at 10/M = 2,000,000 + 1,000,000 nano-USD.
	if got := e.callLog(t); got != "claude@direct/0/error/0 claude@cloud/1/ok/3000000" {
		t.Fatalf("model_call %s", got)
	}
}

func TestIntegrationBadAnswerStepsUpNotSideways(t *testing.T) {
	e, f := newRouteIT(t)
	f.by["claude@direct"] = answer(`{"nope":1}`)
	f.by["claude@cloud"] = answer(`{"tag":"food"}`)
	f.by["backup@cloud"] = answer(`{"tag":"cafe"}`)
	res, err := e.tag(t)
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "backup" || res.StepUps != 1 {
		t.Fatalf("got %s after %d step-ups", res.Model, res.StepUps)
	}
	if got := strings.Join(f.calls, " "); got != "claude@direct=claude-direct backup@cloud=backup-v1" {
		t.Fatalf("calls %s", got)
	}
}

func TestIntegrationRouteCapMovesToNextRoute(t *testing.T) {
	e, f := newRouteIT(t)
	f.by["claude@direct"] = answer(`{"tag":"food"}`)
	f.by["claude@cloud"] = answer(`{"tag":"food"}`)
	if _, err := e.tag(t); err != nil { // 1,500,000 nano-USD on direct: past its 2,000 cap
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Minute)
	if _, err := e.tag(t); err != nil {
		t.Fatal(err)
	}
	if got := e.callLog(t); got != "claude@direct/0/ok/1500000 claude@cloud/0/ok/3000000" {
		t.Fatalf("model_call %s", got)
	}
}
