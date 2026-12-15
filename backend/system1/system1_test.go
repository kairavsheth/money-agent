package system1

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/cards"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t      *testing.T
	ctx    context.Context
	d      *testdb.DB
	hh, me int64
	dining int64
	groc   int64
	n      int
	now    time.Time
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, ctx: context.Background(), d: testdb.New(t), now: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}
	if err := db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		if e.hh, e.me, err = household.Create(e.ctx, tx, "Test", "Kairav"); err != nil {
			return err
		}
		if e.dining, err = ledger.EnsureAccount(e.ctx, tx, e.hh, "Expenses:Food:Dining", "expense", nil); err != nil {
			return err
		}
		e.groc, err = ledger.EnsureAccount(e.ctx, tx, e.hh, "Expenses:Food:Groceries", "expense", nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.d.Sys.Exec(e.ctx, q, args...); err != nil {
		e.t.Fatal(err)
	}
}

// payment adds a pending proposal at merchant on day.
func (e *env) payment(merchant, day string, amount int64) int64 {
	e.t.Helper()
	e.n++
	var raw, id int64
	if err := e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'sms', $3, now(), 'AX-BANK', 'x', 'x') RETURNING id`, e.hh, e.me, fmt.Sprintf("r%d", e.n)).Scan(&raw); err != nil {
		e.t.Fatal(err)
	}
	if err := e.d.Sys.QueryRow(e.ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, occurred_at, amount_paise,
		direction, counterparty, merchant_key, confidence, status) VALUES ($1, $2, $3, $4, $5::date, $5::date + time '13:00', $6, 'debit', $7, lower($7), 0.5, 'pending')
		RETURNING id`, e.hh, e.me, raw, fmt.Sprintf("k%d", e.n), day, amount, merchant).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) file(id, cat int64, at time.Time) {
	e.t.Helper()
	e.exec(`UPDATE txn_proposal SET status = 'confirmed', category_account_id = $2, spent_for = 'member', spent_for_member_id = $3, decided_at = $4 WHERE id = $1`,
		id, cat, e.me, at)
}

func (e *env) edge(src, dstType, dst string) (int, float64) {
	e.t.Helper()
	var n int
	var w float64
	err := e.d.Sys.QueryRow(e.ctx, `SELECT n, weight FROM assoc WHERE household_id = $1 AND src_type = 'merchant' AND src_id = $2 AND dst_type = $3 AND dst_id = $4`,
		e.hh, src, dstType, dst).Scan(&n, &w)
	if err == pgx.ErrNoRows {
		return 0, 0
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return n, w
}

// Filing moves the graph in the same transaction; re-filing takes the old answer back out; the
// weight decays with a 60-day half-life.
func TestIntegrationGraphFollowsFiling(t *testing.T) {
	e := setup(t)
	t0 := e.now.AddDate(0, 0, -60)
	a := e.payment("Swiggy", "2026-10-12", 41200)
	e.file(a, e.dining, t0)
	b := e.payment("Swiggy", "2026-12-10", 30000)
	e.file(b, e.dining, e.now)
	if n, w := e.edge("swiggy", "category", fmt.Sprint(e.dining)); n != 2 || math.Abs(w-1.5) > 0.01 {
		t.Fatalf("two filings 60 days apart: n %d weight %v", n, w)
	}
	if n, _ := e.edge("swiggy", "for", fmt.Sprintf("member:%d", e.me)); n != 2 {
		t.Fatalf("for edge n %d", n)
	}
	// The newer one was groceries after all.
	e.exec(`UPDATE txn_proposal SET status = 'edited', category_account_id = $2 WHERE id = $1`, b, e.groc)
	if n, w := e.edge("swiggy", "category", fmt.Sprint(e.dining)); n != 1 || math.Abs(w-0.5) > 0.01 {
		t.Fatalf("after re-filing, dining n %d weight %v", n, w)
	}
	if n, _ := e.edge("swiggy", "category", fmt.Sprint(e.groc)); n != 1 {
		t.Fatalf("groceries n %d", n)
	}
	// Read through Edges, decayed to 60 days later.
	edges, err := Edges(e.ctx, e.d.Sys, e.hh, []Node{{"merchant", "swiggy"}}, e.now.AddDate(0, 0, 60))
	if err != nil {
		t.Fatal(err)
	}
	for _, ed := range edges {
		if ed.DstType == "category" && ed.DstID == fmt.Sprint(e.groc) && math.Abs(ed.W-0.5) > 0.01 {
			t.Fatalf("decayed weight %v", ed.W)
		}
	}
	// Same-day payments at two payees link them both ways.
	c := e.payment("Blinkit", "2026-12-10", 9900)
	e.file(c, e.groc, e.now)
	if n, _ := e.edge("blinkit", "merchant", "swiggy"); n != 1 {
		t.Fatal("blinkit -> swiggy same day edge missing")
	}
	if n, _ := e.edge("swiggy", "merchant", "blinkit"); n != 1 {
		t.Fatal("swiggy -> blinkit same day edge missing")
	}
}

type fakeModels struct {
	mu    sync.Mutex
	calls []router.Call
	fn    func(router.Call) (*router.Result, error)
}

func (f *fakeModels) Run(_ context.Context, c router.Call) (*router.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	return f.fn(c)
}

// A decision is stored with the state, the candidates and the probabilities; Home reads back only
// the ids it listed, and the filing records what the member chose.
func TestIntegrationDecidePayment(t *testing.T) {
	e := setup(t)
	old := e.payment("Swiggy", "2026-12-01", 41200)
	e.file(old, e.dining, e.now.AddDate(0, 0, -10))
	p := e.payment("Swiggy", "2026-12-11", 52000)
	q := e.payment("Swiggy", "2026-12-11", 31000)
	f := &fakeModels{fn: func(c router.Call) (*router.Result, error) {
		return &router.Result{Model: "clef", CallID: 77, Decision: map[string]map[string]float64{
			"answer": {"a0": 0.9, "a1": 0.05, "other": 0.05, "zz": 1}, "category": {"k0": 0.8, "k1": 0.2}, "same": {"yes": 0.85}}}, nil
	}}
	eng := &Engine{Sys: e.d.Sys, Models: f, Now: func() time.Time { return e.now }}
	in := PaymentIn{HouseholdID: e.hh, MemberID: e.me, ProposalID: p,
		Answers: []home.S1Answer{{Fills: home.Fills{"category": "Expenses:Food:Dining", "for": "me"}, P: 0.7}, {Fills: home.Fills{"category": "Expenses:Food:Groceries"}, P: 0.3}},
		Counts:  []int{1, 0}, Categories: []home.Option{{Key: "Expenses:Food:Dining", Label: "Dining"}, {Key: "Expenses:Food:Groceries", Label: "Groceries"}}}
	if err := eng.DecidePayment(e.ctx, in); err != nil {
		t.Fatal(err)
	}
	c := f.calls[0]
	if c.Task != Task || c.Subject != fmt.Sprintf("s1:m%d:proposal:%d", e.me, p) || len(c.Questions) != 3 {
		t.Fatalf("call %+v", c)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(c.Input), &st); err != nil {
		t.Fatal(err)
	}
	if st["this_payee"] == nil || st["look_alikes"] == nil {
		t.Fatalf("state %s", c.Input)
	}
	got, err := LoadPayments(e.ctx, e.d.Sys, e.hh, []int64{p, q})
	if err != nil {
		t.Fatal(err)
	}
	d, ok := got[p]
	if !ok || d.Model != "clef" || len(d.Answers) != 2 || d.Answers[0].P != 0.9 || d.Answers[0].Fills["for"] != "me" ||
		d.Categories["Expenses:Food:Dining"] != 0.8 || d.Same != 0.85 || d.Group != "swiggy" {
		t.Fatalf("loaded %+v", got)
	}
	if _, ok := got[q]; ok {
		t.Fatal("q was never decided")
	}
	// Filing it records the outcome on the decision.
	e.file(p, e.dining, e.now)
	var outcome []byte
	if err := e.d.Sys.QueryRow(e.ctx, `SELECT outcome FROM s1_decision WHERE subject = $1`, fmt.Sprintf("proposal:%d", p)).Scan(&outcome); err != nil || len(outcome) == 0 {
		t.Fatalf("outcome %s %v", outcome, err)
	}
	if !strings.Contains(string(outcome), `"category_name": "Expenses:Food:Dining"`) {
		t.Fatalf("outcome lacks the category name: %s", outcome)
	}
	if tl, err := eng.UpdateTrust(e.ctx, e.hh); err != nil || tl[home.SlotCategory].N != 0 {
		t.Fatalf("trust %+v %v", tl, err) // 0.9 is not sure enough to count
	}
	if tr, err := LoadTrust(e.ctx, e.d.Sys, e.hh); err != nil || len(tr) != 0 {
		t.Fatalf("trusted %v %v", tr, err)
	}
	// The cost view names the member.
	e.exec(`INSERT INTO model_call (household_id, at, task_id, model_id, provider, subject, attempt, shadow, tokens_in, tokens_out, audio_ms, cost_nanousd, latency_ms, outcome)
		VALUES ($1, now(), 's1_decide', 'clef', 'workers_ai', $2, 0, false, 900, 0, 0, 216, 200, 'ok')`, e.hh, fmt.Sprintf("s1:m%d:proposal:%d", e.me, p))
	var member int64
	if err := e.d.Sys.QueryRow(e.ctx, `SELECT member_id FROM model_cost WHERE task_id = 's1_decide'`).Scan(&member); err != nil || member != e.me {
		t.Fatalf("model_cost member %d %v", member, err)
	}
}

// No model answering: a decision with no model is logged and Home uses the rules.
func TestIntegrationDecisionFallsBackToRules(t *testing.T) {
	e := setup(t)
	p := e.payment("Zomato", "2026-12-11", 52000)
	eng := &Engine{Sys: e.d.Sys, Models: &fakeModels{fn: func(router.Call) (*router.Result, error) { return nil, router.ErrNoAnswer }}}
	in := PaymentIn{HouseholdID: e.hh, MemberID: e.me, ProposalID: p,
		Categories: []home.Option{{Key: "Expenses:Food:Dining", Label: "Dining"}, {Key: "Expenses:Food:Groceries", Label: "Groceries"}}}
	if err := eng.DecidePayment(e.ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPayments(e.ctx, e.d.Sys, e.hh, []int64{p})
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	var n int
	_ = e.d.Sys.QueryRow(e.ctx, `SELECT count(*) FROM s1_decision WHERE model IS NULL`).Scan(&n)
	if n != 1 {
		t.Fatalf("logged %d rule decisions", n)
	}
}

// The order is stored per member, only re-run when the cards change, and a score that barely moves
// keeps its old value (no flicker). Pinned cards are never sent.
func TestIntegrationRefreshOrder(t *testing.T) {
	e := setup(t)
	score := map[string]float64{"c0": 0, "c1": 1}
	f := &fakeModels{fn: func(c router.Call) (*router.Result, error) {
		d := map[string]map[string]float64{}
		for _, q := range c.Questions {
			// all mass on one level: "now" for c1, "later" for c0 (or what score says)
			lvl := int(math.Round(score[q.Name] * 4))
			d[q.Name] = map[string]float64{q.Options[lvl].ID: 1}
		}
		return &router.Result{Model: "clef", Decision: d}, nil
	}}
	eng := &Engine{Sys: e.d.Sys, Models: f, Now: func() time.Time { return e.now }}
	cardsNow := []home.Card{{ID: "safety", Kind: "bill_due", Fixed: true}, {ID: "a", Kind: "goal_found", Title: "A"}, {ID: "b", Kind: "new_spend", Title: "B"}}
	ok, err := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if len(f.calls) != 1 || len(f.calls[0].Questions) != 2 {
		t.Fatalf("calls %+v", f.calls)
	}
	o, _, err := LoadOrder(e.ctx, e.d.Sys, e.me)
	if err != nil || o.Scores["a"] != 0 || o.Scores["b"] != 1 {
		t.Fatalf("%+v %v", o, err)
	}
	// Same cards: no new call.
	if ok, _ := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); ok || len(f.calls) != 1 {
		t.Fatal("re-ran with the same cards")
	}
	// A new card arrives: only it is asked; a and b keep their stored scores.
	score = map[string]float64{"c0": 0.5}
	cardsNow = append(cardsNow, home.Card{ID: "c", Kind: "new_spend", Title: "C"})
	if ok, err := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if len(f.calls) != 2 || len(f.calls[1].Questions) != 1 {
		t.Fatalf("second call should ask only the new card: %+v", f.calls[1].Questions)
	}
	o, _, _ = LoadOrder(e.ctx, e.d.Sys, e.me)
	if o.Scores["c"] != 0.5 || o.Scores["b"] != 1 || o.Scores["a"] != 0 {
		t.Fatalf("%+v", o)
	}
	// A card goes away: no call, its score is dropped, the rest stay.
	cardsNow = []home.Card{cardsNow[0], cardsNow[2], cardsNow[3]}
	if ok, err := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); ok || err != nil || len(f.calls) != 2 {
		t.Fatal(ok, err, len(f.calls))
	}
	o, _, _ = LoadOrder(e.ctx, e.d.Sys, e.me)
	if _, ok := o.Scores["a"]; ok || o.Scores["b"] != 1 || o.Scores["c"] != 0.5 {
		t.Fatalf("after removal %+v", o)
	}
	// Many new cards: one run asks at most MaxOrderCards; the next run asks the rest.
	for i := 0; i < MaxOrderCards+3; i++ {
		cardsNow = append(cardsNow, home.Card{ID: fmt.Sprintf("n%d", i), Kind: "new_spend", Title: "N"})
	}
	score = map[string]float64{}
	if ok, _ := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); !ok || len(f.calls[2].Questions) != MaxOrderCards {
		t.Fatalf("capped run: %v %d", ok, len(f.calls[2].Questions))
	}
	if ok, _ := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); !ok || len(f.calls[3].Questions) != 3 {
		t.Fatalf("leftover run: %v", ok)
	}
	if ok, _ := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); ok || len(f.calls) != 4 {
		t.Fatal("re-ran with everything scored")
	}
	// A stale score is asked again.
	e.now = e.now.Add(RescoreAfter + time.Hour)
	if ok, _ := eng.RefreshOrder(e.ctx, e.hh, e.me, cardsNow); !ok || len(f.calls[4].Questions) != MaxOrderCards {
		t.Fatal("stale scores not re-asked")
	}
	prev := map[string]scored{"x": {S: 0.5}}
	if err := eng.saveOrder(e.ctx, e.hh, e.me, "fp", []home.Card{{ID: "x"}}, prev, map[string]scored{"x": {S: 0.55}}, "clef"); err != nil {
		t.Fatal(err)
	}
	o, _, _ = LoadOrder(e.ctx, e.d.Sys, e.me)
	if o.Scores["x"] != 0.5 {
		t.Fatalf("hysteresis: %v", o.Scores)
	}
}

func cardsOrder(s map[string]float64) cards.S1Order {
	return cards.S1Order{Scores: s, Why: map[string]string{}}
}

func TestTrustTally(t *testing.T) {
	pay := func(cat string, p float64) home.S1Payment {
		return home.S1Payment{Answers: []home.S1Answer{{Fills: home.Fills{home.SlotCategory: cat}, P: p}}}
	}
	var ds []checked
	for i := 0; i < 40; i++ {
		filed := "Expenses:Food:Dining"
		if i < 2 {
			filed = "Expenses:Food:Groceries"
		}
		ds = append(ds, checked{member: 1, pay: pay("Expenses:Food:Dining", 0.97), out: outcome{CategoryName: filed, Direction: "debit"}})
	}
	ds = append(ds, checked{member: 1, pay: pay("Expenses:Food:Dining", 0.5), out: outcome{CategoryName: "x", Direction: "debit"}})
	got := tally(ds)[home.SlotCategory]
	if got.N != 40 || got.Right != 38 || !got.Trusted() {
		t.Fatalf("%+v", got)
	}
	if (Tally{N: 29, Right: 29}).Trusted() || (Tally{N: 40, Right: 37}).Trusted() {
		t.Fatal("trusted too early")
	}
}
