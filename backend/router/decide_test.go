package router

import (
	"context"
	"math"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

var testQs = []Question{
	{Name: "answer", Type: QuestionChoice, Instructions: "which", Options: []Option{{"a0", "Dining"}, {"a1", "Groceries"}, {"other", "else"}}},
	{Name: "same", Type: QuestionNoul, Instructions: "alike"},
	{Name: "c0", Type: QuestionScore, Instructions: "how much", Options: []Option{{"later", "l"}, {"now", "n"}}},
}

// The answer shapes seen in published examples all read the same.
func TestParseDecisionShapes(t *testing.T) {
	for name, raw := range map[string]string{
		"answers envelope": `{"answers":{"answer":{"probabilities":{"a0":0.7,"a1":0.2,"other":0.1}},"same":{"noul":0.9},"c0":{"probabilities":{"0":0.25,"1":0.75}}},"usage":{"prompt_tokens":120}}`,
		"top level":        `{"answer":{"a0":0.7,"a1":0.2,"other":0.1},"same":0.9,"c0":{"score":1,"levels":{"0":0.25,"1":0.75}}}`,
		"lists":            `{"answers":{"answer":[{"option":"a0","probability":0.7},{"option":"a1","probability":0.2},{"option":"other","probability":0.1}],"same":{"probability":0.9},"c0":[{"level":0,"p":0.25},{"level":1,"p":0.75}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			d, _, err := parseDecision([]byte(raw), testQs)
			if err != nil {
				t.Fatal(err)
			}
			c, err := cleanDecision(testQs, d)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(c["answer"]["a0"]-0.7) > 1e-9 || math.Abs(c["same"]["yes"]-0.9) > 1e-9 || math.Abs(c["c0"]["now"]-0.75) > 1e-9 {
				t.Fatalf("%v", c)
			}
		})
	}
}

// Ids the call didn't list are dropped; what's left is made to add up; a question left out fails.
func TestCleanDecisionDropsUnknownIDs(t *testing.T) {
	c, err := cleanDecision(testQs, map[string]map[string]float64{
		"answer": {"a0": 0.3, "a1": 0.3, "Expenses:Made:Up": 0.4},
		"same":   {"yes": 1.7},
		"c0":     {"0": 1, "1": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c["answer"]["Expenses:Made:Up"]; ok || math.Abs(c["answer"]["a0"]-0.5) > 1e-9 {
		t.Fatalf("answer %v", c["answer"])
	}
	if c["same"]["yes"] != 1 || c["c0"]["later"] != 0.5 {
		t.Fatalf("%v", c)
	}
	if _, err := cleanDecision(testQs, map[string]map[string]float64{"answer": {"a0": 1}, "same": {"yes": 0.5}}); err == nil {
		t.Fatal("a missing question must fail")
	}
	if _, err := cleanDecision(testQs, map[string]map[string]float64{"answer": {"zz": 1}, "same": {"yes": 0.5}, "c0": {"0": 1}}); err == nil {
		t.Fatal("only unknown options must fail")
	}
}

func TestCheckQuestions(t *testing.T) {
	if err := checkQuestions(testQs); err != nil {
		t.Fatal(err)
	}
	bad := [][]Question{
		nil,
		{{Name: "Bad Name", Type: QuestionNoul}},
		{{Name: "a", Type: QuestionChoice, Options: []Option{{"x", ""}}}},
		{{Name: "a", Type: "essay"}},
		{{Name: "a", Type: QuestionNoul}, {Name: "a", Type: QuestionNoul}},
	}
	for i, qs := range bad {
		if checkQuestions(qs) == nil {
			t.Errorf("case %d should fail", i)
		}
	}
}

// The Jev-style request goes to the model's run endpoint: the state as JSON, each question with its
// criteria (a score's levels by position).
func TestWorkersAIDecide(t *testing.T) {
	srv := serve(t, 200, `{"success":true,"result":{"answers":{"answer":{"probabilities":{"a0":0.8,"a1":0.1,"other":0.1}},"same":0.4,"c0":{"probabilities":{"0":0.9,"1":0.1}}}}}`,
		func(r *http.Request, m map[string]any) {
			if r.URL.Path != "/accounts/acc1/ai/run/@cf/cloudflare/clef" {
				t.Errorf("path %s", r.URL.Path)
			}
			st, _ := m["state"].(map[string]any)
			if st["payee"] != "Swiggy" {
				t.Errorf("state %v", m["state"])
			}
			qs, _ := m["questions"].(map[string]any)
			a, _ := qs["answer"].(map[string]any)
			crit, _ := a["criteria"].(map[string]any)
			if a["type"] != "choice" || crit["a0"] != "Dining" {
				t.Errorf("answer question %v", a)
			}
			sc, _ := qs["c0"].(map[string]any)
			if c, _ := sc["criteria"].([]any); len(c) != 2 || c[1] != "n" {
				t.Errorf("score levels %v", sc)
			}
		})
	defer srv.Close()
	w := &WorkersAI{AccountID: "acc1", Token: "tok", BaseURL: srv.URL}
	resp, err := w.Call(context.Background(), Request{Model: Model{Endpoint: "@cf/cloudflare/clef"}, Kind: KindDecide,
		Input: `{"payee":"Swiggy"}`, Questions: testQs})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Decision["answer"]["a0"] != 0.8 || resp.Decision["same"]["yes"] != 0.4 || resp.TokensIn == 0 {
		t.Fatalf("%+v", resp)
	}
}

func TestDecisionTaskConfigured(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	task := cfg.Tasks["s1_decide"]
	if task.kind() != KindDecide || len(task.Candidates) != 3 || task.Candidates[0] != "clef2" || task.Candidates[1] != "clef" || !task.Fixed {
		t.Fatalf("%+v", task)
	}
}

// Clef failing steps to Jev; the answer comes back cleaned, both attempts are logged for cost.
func TestIntegrationDecideStepsUp(t *testing.T) {
	d := testdb.New(t)
	cfg, err := ParseConfig([]byte(`
providers:
  - {name: fast, monthly_cap_usd: "1"}
models:
  - {id: clef, provider: fast, endpoint: clef, price_in: "0.24", price_out: "0", context_tokens: 8000, capabilities: [decisions], status: active, latency_ms: 200}
  - {id: jev, provider: fast, endpoint: jev, price_in: "0.042", price_out: "0", context_tokens: 8000, capabilities: [decisions], status: active, latency_ms: 500}
`), []byte(`
tasks:
  - {id: s1_decide, needs: [decisions], risk: context, latency_ms: 1000, quality_floor: 0.9, shadow_rate: 0, fixed: true, candidates: [clef, jev]}
`))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var hh int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		hh, _, err = household.Create(ctx, tx, "Test", "Admin")
		return
	}); err != nil {
		t.Fatal(err)
	}
	f := &fake{by: map[string]func(Request) (Response, error){}, calls: map[string]int{}}
	f.by["clef"] = failing
	f.by["jev"] = func(Request) (Response, error) {
		return Response{TokensIn: 900, Decision: map[string]map[string]float64{
			"answer": {"a0": 0.6, "a1": 0.2, "invented": 0.2}, "same": {"yes": 0.3}, "c0": {"0": 0.5, "1": 0.5}}}, nil
	}
	r := &Router{Cfg: cfg, Sys: d.Sys, Providers: map[string]Provider{"fast": f}}
	res, err := r.Run(ctx, Call{HouseholdID: hh, Task: "s1_decide", Subject: "s1:m1:proposal:9", Input: `{"x":1}`, Questions: testQs})
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "jev" || math.Abs(res.Decision["answer"]["a0"]-0.75) > 1e-9 || res.Decision["answer"]["invented"] != 0 {
		t.Fatalf("%+v", res)
	}
	var n int
	var cost int64
	if err := d.Sys.QueryRow(ctx, `SELECT count(*), sum(cost_nanousd)::bigint FROM model_call WHERE task_id = 's1_decide' AND subject = 's1:m1:proposal:9'`).Scan(&n, &cost); err != nil {
		t.Fatal(err)
	}
	if n != 2 || cost <= 0 {
		t.Fatalf("logged %d calls costing %d", n, cost)
	}
}
