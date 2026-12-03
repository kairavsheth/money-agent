package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Integration tests: the router against a real, migrated Postgres with fake providers.

const itModels = `
providers:
  - {name: fast, monthly_cap_usd: "1"}
  - {name: smart, monthly_cap_usd: "5"}
models:
  - {id: cheap, provider: fast, endpoint: cheap-v1, price_in: "0.05", price_out: "0.3", context_tokens: 8000,
     capabilities: [json_schema], status: active, latency_ms: 500}
  - {id: fresh, provider: fast, endpoint: fresh-v1, price_in: "0.01", price_out: "0.02", context_tokens: 8000,
     capabilities: [json_schema], status: candidate, latency_ms: 400}
  - {id: big, provider: smart, endpoint: big-v1, price_in: "1", price_out: "5", context_tokens: 100000,
     capabilities: [json_schema], status: active, latency_ms: 2000}
`

const itTasks = `
tasks:
  - {id: parse, needs: [json_schema], risk: money, latency_ms: 3000, quality_floor: 0.9, min_confidence: 0.8,
     score_fields: [amount, ref], candidates: [cheap, big]}
  - {id: tag, needs: [json_schema], risk: context, latency_ms: 3000, quality_floor: 0.9, score_fields: [tag],
     candidates: [cheap, big]}
`

const parseSchema = `{"type":"object","additionalProperties":false,"required":["amount","ref","confidence"],
 "properties":{"amount":{"type":"string","x-literal":"amount"},"ref":{"type":"string","x-literal":"text"},
 "confidence":{"type":"number","minimum":0,"maximum":1}}}`

const tagSchema = `{"type":"object","additionalProperties":false,"required":["tag"],"properties":{"tag":{"type":"string"}}}`

const smsText = "INR 1,250.00 debited from A/c XX1234 on 03-12-26. UPI Ref 334455667788."

// fake answers by model id and counts calls.
type fake struct {
	mu    sync.Mutex
	by    map[string]func(Request) (Response, error)
	calls map[string]int
}

func (f *fake) Call(_ context.Context, req Request) (Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[req.Model.ID]++
	fn, ok := f.by[req.Model.ID]
	if !ok {
		return Response{}, &ProviderError{Provider: req.Model.Provider, Status: 500, Msg: "no script"}
	}
	return fn(req)
}

func (f *fake) n(model string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[model]
}

func answer(s string) func(Request) (Response, error) {
	return func(Request) (Response, error) {
		return Response{Output: json.RawMessage(s), TokensIn: 1000, TokensOut: 100}, nil
	}
}

func failing(Request) (Response, error) {
	return Response{}, &ProviderError{Provider: "x", Status: 503, Msg: "unavailable"}
}

type itEnv struct {
	db    *testdb.DB
	r     *Router
	f     *fake
	hh    int64
	admin int64
	other int64
	now   time.Time
}

func newIT(t *testing.T) *itEnv {
	t.Helper()
	d := testdb.New(t)
	cfg, err := ParseConfig([]byte(itModels), []byte(itTasks))
	if err != nil {
		t.Fatal(err)
	}
	e := &itEnv{db: d, f: &fake{by: map[string]func(Request) (Response, error){}, calls: map[string]int{}},
		now: time.Date(2026, 12, 3, 10, 0, 0, 0, IST)}
	ctx := context.Background()
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, e.admin, err = household.Create(ctx, tx, "Test", "Admin"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Kid', 'member') RETURNING id`,
			e.hh).Scan(&e.other)
	}); err != nil {
		t.Fatal(err)
	}
	e.r = &Router{Cfg: cfg, Sys: d.Sys, Providers: map[string]Provider{"fast": e.f, "smart": e.f},
		Now: func() time.Time { return e.now }, Rand: func() float64 { return 1 }}
	return e
}

func (e *itEnv) parse(t *testing.T, subject string) (*Result, error) {
	t.Helper()
	return e.r.Run(context.Background(), Call{HouseholdID: e.hh, Task: "parse", Subject: subject,
		System: "Extract the debit.", Input: smsText, Schema: json.RawMessage(parseSchema)})
}

func (e *itEnv) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.Sys.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIntegrationStepUpOnInventedAmount(t *testing.T) {
	e := newIT(t)
	e.f.by["cheap"] = answer(`{"amount":"1,520.00","ref":"334455667788","confidence":0.95}`) // not in the SMS
	e.f.by["big"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.97}`)
	res, err := e.parse(t, "raw_event:1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "big" || res.StepUps != 1 {
		t.Fatalf("got %s after %d step-ups", res.Model, res.StepUps)
	}
	if *res.Confidence != 0.97 {
		t.Fatalf("confidence %v", *res.Confidence)
	}
	rows, err := e.db.Sys.Query(context.Background(), `SELECT model_id, attempt, outcome, cost_nanousd, error FROM model_call ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var m, o string
		var a int
		var cost int64
		var msg *string
		if err := rows.Scan(&m, &a, &o, &cost, &msg); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s/%d/%s/%d", m, a, o, cost))
		if o == OutcomeInvalid && (msg == nil || *msg == "") {
			t.Fatal("invalid call logged without a reason")
		}
	}
	// cheap: 1000 tokens at 0.05/M + 100 at 0.3/M = 50,000 + 30,000 nano-USD; big: 1,000,000 + 500,000.
	want := []string{"cheap/0/invalid/80000", "big/1/ok/1500000"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("model_call rows %v, want %v", got, want)
	}
}

func TestIntegrationLowConfidenceStepsUp(t *testing.T) {
	e := newIT(t)
	e.f.by["cheap"] = answer(`{"amount":"1250.00","ref":"334455667788","confidence":0.5}`)
	e.f.by["big"] = answer(`{"amount":"1250.00","ref":"334455667788","confidence":0.9}`)
	res, err := e.parse(t, "raw_event:1")
	if err != nil || res.Model != "big" {
		t.Fatalf("res %+v err %v", res, err)
	}
	if n := e.count(t, `SELECT count(*) FROM model_call WHERE outcome = 'low_confidence' AND model_id = 'cheap'`); n != 1 {
		t.Fatalf("low_confidence rows %d", n)
	}
}

func TestIntegrationMoneyTaskAsksOwnerNeverGuesses(t *testing.T) {
	e := newIT(t)
	e.f.by["cheap"] = answer(`{"amount":"999","ref":"334455667788","confidence":0.99}`)
	e.f.by["big"] = failing
	for i := 0; i < 2; i++ {
		res, err := e.parse(t, "raw_event:7")
		if !errors.Is(err, ErrNeedsOwner) || res != nil {
			t.Fatalf("run %d: res %v err %v", i, res, err)
		}
		var fe *FailedError
		if !errors.As(err, &fe) || len(fe.Attempts) != 2 {
			t.Fatalf("attempts: %v", err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM inbox_item WHERE kind = 'model_ask' AND dedupe_key = 'model_ask:parse:raw_event:7'`); n != 1 {
		t.Fatalf("asks %d, want exactly one", n)
	}
	// A context task that fails asks nobody.
	_, err := e.r.Run(context.Background(), Call{HouseholdID: e.hh, Task: "tag", Subject: "raw_event:7", Input: "x",
		Schema: json.RawMessage(tagSchema)})
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("tag err %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM inbox_item WHERE kind = 'model_ask'`); n != 1 {
		t.Fatalf("asks %d", n)
	}
}

func TestIntegrationMoneyTaskNeedsSubject(t *testing.T) {
	e := newIT(t)
	if _, err := e.parse(t, ""); err == nil {
		t.Fatal("money call without a subject accepted")
	}
}

func TestIntegrationBudgetCapSkipsProvider(t *testing.T) {
	e := newIT(t)
	e.f.by["cheap"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	e.f.by["big"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	// Last month's spend doesn't count; this month's reaches the $1 cap.
	ctx := context.Background()
	for _, at := range []time.Time{e.now.AddDate(0, -1, 0), e.now.Add(-time.Hour)} {
		if _, err := e.db.Sys.Exec(ctx, `INSERT INTO model_call (household_id, at, task_id, model_id, provider, outcome, cost_nanousd)
			VALUES ($1, $2, 'tag', 'cheap', 'fast', 'ok', 1000000000)`, e.hh, at); err != nil {
			t.Fatal(err)
		}
	}
	res, err := e.parse(t, "raw_event:2")
	if err != nil || res.Model != "big" || res.StepUps != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
	if e.f.n("cheap") != 0 {
		t.Fatal("called a model over its provider's cap")
	}
	// The month turns over (IST): the cap resets.
	e.now = time.Date(2027, 1, 1, 0, 30, 0, 0, IST)
	if res, err = e.parse(t, "raw_event:3"); err != nil || res.Model != "cheap" {
		t.Fatalf("after month end: res %+v err %v", res, err)
	}
}

func TestIntegrationCircuitBreaker(t *testing.T) {
	e := newIT(t)
	e.f.by["cheap"] = failing
	e.f.by["big"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	for i := 0; i < 3; i++ {
		if _, err := e.parse(t, fmt.Sprint("raw_event:", i)); err != nil {
			t.Fatal(err)
		}
		e.now = e.now.Add(time.Second)
	}
	if e.f.n("cheap") != 3 {
		t.Fatalf("cheap called %d times", e.f.n("cheap"))
	}
	if _, err := e.parse(t, "raw_event:9"); err != nil {
		t.Fatal(err)
	}
	if e.f.n("cheap") != 3 {
		t.Fatal("breaker did not open after three errors")
	}
	e.now = e.now.Add(breakerCooldown + time.Second)
	e.f.by["cheap"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	res, err := e.parse(t, "raw_event:10")
	if err != nil || res.Model != "cheap" {
		t.Fatalf("half-open retry: res %+v err %v", res, err)
	}
}

func TestIntegrationShadowLearnsAndPromotesContextTask(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	e.r.Rand = func() float64 { return 0 } // shadow every call
	e.f.by["cheap"] = answer(`{"tag":"Groceries"}`)
	e.f.by["fresh"] = answer(`{"tag":"groceries"}`) // case differs: still a match
	tag := func(i int) *Result {
		res, err := e.r.Run(ctx, Call{HouseholdID: e.hh, Task: "tag", Subject: fmt.Sprint("raw_event:", i),
			Input: "BigBasket order", Schema: json.RawMessage(tagSchema)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for i := 0; i < PromoteMinExamples; i++ {
		if res := tag(i); res.Model != "cheap" {
			t.Fatalf("call %d used %s before promotion", i, res.Model)
		}
		// Half the answers arrive before the shadow runs, half after: both paths score.
		label := func() {
			if err := e.r.Record(ctx, Label{HouseholdID: e.hh, Task: "tag", Subject: fmt.Sprint("raw_event:", i),
				Input: "BigBasket order", Answer: json.RawMessage(`{"tag":"Groceries"}`), Source: "confirmed", MemberID: &e.admin}); err != nil {
				t.Fatal(err)
			}
		}
		if i%2 == 0 {
			label()
		}
		rep, err := e.r.RunShadows(ctx, 10, time.Now().Add(time.Minute))
		if err != nil || rep.Ran != 1 {
			t.Fatalf("shadows %+v err %v", rep, err)
		}
		if i%2 == 1 {
			label()
		}
		e.now = e.now.Add(time.Second)
	}
	var state string
	var n int
	if err := e.db.Sys.QueryRow(ctx, `SELECT state, n FROM model_eval WHERE task_id = 'tag' AND model_id = 'fresh'`).Scan(&state, &n); err != nil {
		t.Fatal(err)
	}
	if state != StatePromoted || n != PromoteMinExamples {
		t.Fatalf("fresh: %s after %d", state, n)
	}
	// Promoted and cheaper: it now answers live, and a context task needed no approval.
	if res := tag(1000); res.Model != "fresh" {
		t.Fatalf("after promotion used %s", res.Model)
	}
	if n := e.count(t, `SELECT count(*) FROM inbox_item WHERE kind = 'model_promotion'`); n != 0 {
		t.Fatalf("context promotion asked the owner")
	}
}

// seedScored writes n scored calls for a model on a task, the first `right` of them correct.
func (e *itEnv) seedScored(t *testing.T, task, model string, n, right int) {
	t.Helper()
	if _, err := e.db.Sys.Exec(context.Background(), `INSERT INTO model_call (household_id, at, task_id, model_id, provider,
		subject, shadow, outcome, output, correct, scored_at)
		SELECT $1, $2::timestamptz - (g || ' seconds')::interval, $3, $4, 'fast', 'seed:' || g, true, 'ok', '{}', g <= $6, $2
		FROM generate_series(1, $5) g`, e.hh, e.now.Add(-time.Hour), task, model, n, right); err != nil {
		t.Fatal(err)
	}
}

func (e *itEnv) state(t *testing.T, task, model string) string {
	t.Helper()
	var s string
	if err := e.db.Sys.QueryRow(context.Background(), `SELECT state FROM model_eval WHERE task_id = $1 AND model_id = $2`,
		task, model).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestIntegrationMoneyPromotionNeedsOwner(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	e.seedScored(t, "parse", "fresh", PromoteMinExamples-1, PromoteMinExamples-1)
	// One more call, answered: the 200th correct example.
	e.f.by["cheap"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	e.f.by["fresh"] = answer(`{"amount":"1,250.00","ref":"334455667788","confidence":0.9}`)
	e.r.Rand = func() float64 { return 0 }
	if _, err := e.parse(t, "raw_event:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.RunShadows(ctx, 10, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := e.r.Record(ctx, Label{HouseholdID: e.hh, Task: "parse", Subject: "raw_event:1", Input: smsText,
		Answer: json.RawMessage(`{"amount":"1250.00","ref":"334455667788"}`), Source: "confirmed"}); err != nil {
		t.Fatal(err)
	}
	if s := e.state(t, "parse", "fresh"); s != StatePendingApproval {
		t.Fatalf("state %s", s)
	}
	if n := e.count(t, `SELECT count(*) FROM inbox_item WHERE kind = 'model_promotion' AND status = 'open'`); n != 1 {
		t.Fatalf("promotion items %d", n)
	}
	// Not yet approved: still shadow only.
	if res, _ := e.parse(t, "raw_event:2"); res.Model != "cheap" {
		t.Fatalf("used %s before approval", res.Model)
	}
	if err := e.r.ApprovePromotion(ctx, e.hh, e.other, "parse", "fresh"); err == nil {
		t.Fatal("a non-admin approved a promotion")
	}
	if err := e.r.ApprovePromotion(ctx, e.hh, e.admin, "parse", "fresh"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM inbox_item WHERE kind = 'model_promotion' AND status = 'resolved'`); n != 1 {
		t.Fatal("promotion item not resolved")
	}
	if res, _ := e.parse(t, "raw_event:3"); res.Model != "fresh" {
		t.Fatalf("after approval used %s", res.Model)
	}
}

func TestIntegrationDemotionAndEditRescore(t *testing.T) {
	e := newIT(t)
	ctx := context.Background()
	e.seedScored(t, "parse", "cheap", DemoteMinExamples-1, DemoteMinExamples-1)
	e.f.by["cheap"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	e.f.by["big"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	if res, err := e.parse(t, "raw_event:1"); err != nil || res.Model != "cheap" {
		t.Fatalf("res %+v err %v", res, err)
	}
	label := func(ans, src string) {
		if err := e.r.Record(ctx, Label{HouseholdID: e.hh, Task: "parse", Subject: "raw_event:1", Input: smsText,
			Answer: json.RawMessage(ans), Source: src}); err != nil {
			t.Fatal(err)
		}
	}
	label(`{"amount":"1250","ref":"334455667788"}`, "confirmed")
	if s := e.state(t, "parse", "cheap"); s != StateTrial {
		t.Fatalf("state %s after 50/50", s)
	}
	// Five more misses, then the owner edits this answer so the call is rescored wrong:
	// 49 right of 55 is 0.891, below the 0.9 floor.
	e.seedScored(t, "parse", "cheap", 5, 0)
	label(`{"amount":"1250","ref":"999"}`, "edited")
	var correct bool
	if err := e.db.Sys.QueryRow(ctx, `SELECT correct FROM model_call WHERE subject = 'raw_event:1' AND model_id = 'cheap'`).Scan(&correct); err != nil {
		t.Fatal(err)
	}
	if correct {
		t.Fatal("edit did not rescore the call")
	}
	// Demoted.
	if s := e.state(t, "parse", "cheap"); s != StateDemoted {
		t.Fatalf("state %s", s)
	}
	res, err := e.parse(t, "raw_event:2")
	if err != nil || res.Model != "big" || res.StepUps != 0 {
		t.Fatalf("demoted model still first: res %+v err %v", res, err)
	}
}

func TestIntegrationTotals(t *testing.T) {
	e := newIT(t)
	e.f.by["cheap"] = failing
	e.f.by["big"] = answer(`{"amount":"1250","ref":"334455667788","confidence":0.95}`)
	if _, err := e.parse(t, "raw_event:1"); err != nil {
		t.Fatal(err)
	}
	tot, err := e.r.Totals(context.Background(), e.hh, e.now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(tot) != 2 || tot[0].Model != "cheap" || tot[0].Failed != 1 || tot[1].StepUps != 1 || tot[1].CostNano != 1500000 {
		t.Fatalf("totals %+v", tot)
	}
}
