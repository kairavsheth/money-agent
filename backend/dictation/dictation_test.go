package dictation_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t                *testing.T
	d                *testdb.DB
	ctx              context.Context
	hh               int64
	dad, mom, kairav int64
	dDev, mDev, kDev int64
	now              time.Time
	svc              *dictation.Service
	bank             household.Account
}

func key(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i) + seed
	}
	return b
}

func str(s string) *string { return &s }

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background(), now: time.Date(2026, 12, 3, 18, 0, 0, 0, dictation.IST)}
	e.must(db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		code, err := household.CreateInvite(e.ctx, tx, e.hh, nil, household.InviteRequest{MemberID: &e.dad})
		if err != nil {
			return err
		}
		dev, err := household.RegisterDevice(e.ctx, tx, code, key(1), "phone", nil)
		if err != nil {
			return err
		}
		e.dDev = dev.DeviceID
		for i, name := range []string{"Mom", "Kairav"} {
			code, err := household.CreateInvite(e.ctx, tx, e.hh, &e.dad, household.InviteRequest{DisplayName: name})
			if err != nil {
				return err
			}
			dev, err := household.RegisterDevice(e.ctx, tx, code, key(byte(i*50+60)), "phone", nil)
			if err != nil {
				return err
			}
			if i == 0 {
				e.mom, e.mDev = dev.MemberID, dev.DeviceID
			} else {
				e.kairav, e.kDev = dev.MemberID, dev.DeviceID
			}
		}
		return nil
	}))
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		e.bank, err = household.CreateAccount(e.ctx, tx, e.hh, e.kairav,
			household.Account{Kind: "card", Institution: "Synthetic Bank", Last4: str("4417")})
		return
	}))
	e.svc = &dictation.Service{Sys: d.Sys, App: d.App, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) caller(m int64) capture.Caller {
	switch m {
	case e.dad:
		return capture.Caller{HouseholdID: e.hh, MemberID: e.dad, DeviceID: e.dDev}
	case e.mom:
		return capture.Caller{HouseholdID: e.hh, MemberID: e.mom, DeviceID: e.mDev}
	}
	return capture.Caller{HouseholdID: e.hh, MemberID: e.kairav, DeviceID: e.kDev}
}

func (e *env) say(m int64, text string) dictation.Response {
	e.t.Helper()
	r, err := e.svc.Submit(e.ctx, e.caller(m), dictation.Request{Transcript: text})
	e.must(err)
	return r
}

func (e *env) count(q string, args ...any) (n int) {
	e.t.Helper()
	e.must(e.d.Sys.QueryRow(e.ctx, q, args...).Scan(&n))
	return
}

func (e *env) answer(m int64, a capture.Answer) capture.AnswerResult {
	e.t.Helper()
	var res capture.AnswerResult
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		res, err = capture.Apply(e.ctx, tx, e.caller(m), a, e.now)
		return
	}))
	return res
}

func pid(t *testing.T, r dictation.Response) int64 {
	t.Helper()
	v, ok := r.Result["proposal_id"]
	if !ok {
		t.Fatalf("no proposal: %+v", r)
	}
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	}
	t.Fatalf("proposal id %T", v)
	return 0
}

func TestCashSpendBecomesProposal(t *testing.T) {
	e := setup(t)
	r := e.say(e.kairav, "paid 200 cash for auto")
	if r.Status != "done" || r.Outcome != dictation.OutProposal {
		t.Fatalf("got %+v", r)
	}
	p := pid(t, r)
	var amount int64
	var dir, sugg, wallet, spentFor string
	var by *int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT p.amount_paise, p.direction, s.name, a.name, p.spent_by_member_id, COALESCE(p.spent_for, '')
		FROM txn_proposal p JOIN account s ON s.id = p.suggested_account_id
		JOIN account_registry g ON g.id = p.registry_id JOIN account a ON a.id = g.account_id WHERE p.id = $1`, p).
		Scan(&amount, &dir, &sugg, &wallet, &by, &spentFor))
	if amount != 20000 || dir != "debit" || sugg != "Expenses:Transport:Cabs" || wallet != "Assets:Cash:Kairav" {
		t.Fatalf("proposal %d %s %s %s", amount, dir, sugg, wallet)
	}
	if by == nil || *by != e.kairav || spentFor != "member" {
		t.Fatalf("facts: by %v for %q", by, spentFor)
	}
	// It is a normal proposal: a details nudge, and confirming posts it.
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND member_id = $2 AND kind = 'details'`, p, e.kairav); n != 1 {
		t.Fatalf("nudges %d", n)
	}
	res := e.answer(e.kairav, capture.Answer{ProposalID: p, Action: "confirm"})
	if res.EntryID == nil {
		t.Fatal("not posted")
	}
	var bal map[string]int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { bal, err = ledger.Balances(e.ctx, tx, e.hh); return }))
	if bal["Assets:Cash:Kairav"] != -20000 || bal["Expenses:Transport:Cabs"] != 20000 {
		t.Fatalf("balances %v", bal)
	}
	// The dictation keeps transcript, intent, parse and outcome; the raw event is a dictation.
	if n := e.count(`SELECT count(*) FROM dictation d JOIN raw_event r ON r.id = d.raw_event_id
		WHERE d.id = $1 AND d.intent = 'expense' AND d.status = 'done' AND d.outcome = 'proposal'
		AND d.transcript = 'paid 200 cash for auto' AND d.parsed->>'amount_paise' = '20000' AND r.source = 'dictation'`, r.ID); n != 1 {
		t.Fatal("dictation row incomplete")
	}
	// Questions answer from the ledger, as the member.
	q := e.say(e.kairav, "how much this month?")
	if q.Outcome != dictation.OutAnswer || fmt.Sprint(q.Result["total_paise"]) != "20000" {
		t.Fatalf("question %+v", q)
	}
	q = e.say(e.kairav, "how much on food this month")
	if fmt.Sprint(q.Result["total_paise"]) != "0" {
		t.Fatalf("food %+v", q)
	}
	// Someone else's spending is not theirs.
	q = e.say(e.mom, "how much did I spend this month")
	if fmt.Sprint(q.Result["total_paise"]) != "0" {
		t.Fatalf("mom %+v", q)
	}
	q = e.say(e.kairav, "how much this trip so far?")
	if q.Result["found"] != false {
		t.Fatalf("trip %+v", q)
	}
}

func TestNamedAccountSplitAndIdempotency(t *testing.T) {
	e := setup(t)
	r, err := e.svc.Submit(e.ctx, e.caller(e.kairav), dictation.Request{ClientID: "d-1", Transcript: "lunch 450 split with Priya from card 4417"})
	e.must(err)
	if r.Intent.Intent != dictation.Split || r.Status != "done" {
		t.Fatalf("%+v", r)
	}
	p := pid(t, r)
	var reg int64
	var spentFor string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT registry_id, spent_for FROM txn_proposal WHERE id = $1`, p).Scan(&reg, &spentFor))
	if reg != e.bank.ID || spentFor != "shared" {
		t.Fatalf("registry %d spent_for %s", reg, spentFor)
	}
	if r.Result["splitwise"] == nil {
		t.Fatal("split not noted")
	}
	// Resending answers as before.
	again, err := e.svc.Submit(e.ctx, e.caller(e.kairav), dictation.Request{ClientID: "d-1", Transcript: "lunch 450 split with Priya from card 4417"})
	e.must(err)
	if again.ID != r.ID || e.count(`SELECT count(*) FROM txn_proposal`) != 1 {
		t.Fatal("resend duplicated")
	}
	// The SMS for the same payment within minutes is the same payment.
	at := e.now.Add(2 * time.Minute)
	var res []capture.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		res, err = capture.Ingest(e.ctx, tx, e.caller(e.kairav), []capture.Event{{ClientID: "s1", Source: "sms", Sender: "VM-SYNBNK",
			TextRedacted: "Rs.450 spent on card XX4417", ReceivedAt: at,
			Parsed: &capture.Parsed{AmountPaise: 45000, Direction: "debit", AccountLast4: "4417", AccountKind: "card", OccurredAt: &at}}})
		return
	}))
	if res[0].Status != "duplicate" || *res[0].ProposalID != p {
		t.Fatalf("sms after dictation: %+v", res[0])
	}
}

func TestUnsaidSourceLinksExistingCapture(t *testing.T) {
	e := setup(t)
	at := e.now.Add(-3 * time.Hour)
	var res []capture.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		res, err = capture.Ingest(e.ctx, tx, e.caller(e.kairav), []capture.Event{{ClientID: "s1", Source: "sms", Sender: "VM-SYNBNK",
			TextRedacted: "Rs.1200 spent on card XX4417", ReceivedAt: at,
			Parsed: &capture.Parsed{AmountPaise: 120000, Direction: "debit", AccountLast4: "4417", AccountKind: "card", OccurredAt: &at}}})
		return
	}))
	r := e.say(e.kairav, "spent 1200 at the market for the family")
	if r.Outcome != dictation.OutLinkedCapture || pid(t, r) != *res[0].ProposalID {
		t.Fatalf("%+v", r)
	}
	var sugg, spentFor string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT a.name, p.spent_for FROM txn_proposal p JOIN account a ON a.id = p.suggested_account_id
		WHERE p.id = $1`, pid(t, r)).Scan(&sugg, &spentFor))
	if sugg != "Expenses:Food:Groceries" || spentFor != "family" {
		t.Fatalf("enrich: %s %s", sugg, spentFor)
	}
	if e.count(`SELECT count(*) FROM txn_proposal`) != 1 {
		t.Fatal("a second proposal")
	}
}

func TestFloatOpenDrawLowClose(t *testing.T) {
	e := setup(t)
	r := e.say(e.dad, "gave Mom 5000 cash")
	if r.Outcome != dictation.OutFloat {
		t.Fatalf("%+v", r)
	}
	// Mom's dictated cash spends draw the float down.
	s := e.say(e.mom, "sabzi pe 3000 kharcha kiya cash")
	p1 := pid(t, s)
	s = e.say(e.mom, "paid 1600 cash for the plumber")
	p2 := pid(t, s)
	if s.Result["float_id"] == nil {
		t.Fatalf("not from the float: %+v", s)
	}
	var f *floats.Float
	get := func() {
		e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { f, err = floats.OpenFor(e.ctx, tx, e.hh, e.mom); return }))
	}
	get()
	if f.AmountPaise != 500000 || f.BalancePaise != 500000 || f.PendingPaise != 460000 || f.LeftPaise != 40000 || !f.Low {
		t.Fatalf("pending: %+v", f)
	}
	// Spends default to the family (a float is household cash).
	var spentFor string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT spent_for FROM txn_proposal WHERE id = $1`, p1).Scan(&spentFor))
	if spentFor != "family" {
		t.Fatalf("spent for %s", spentFor)
	}
	e.answer(e.mom, capture.Answer{ProposalID: p1, Action: "confirm"})
	e.answer(e.mom, capture.Answer{ProposalID: p2, Action: "confirm"})
	get()
	if f.BalancePaise != 40000 || f.DrawnPaise != 460000 || f.PendingPaise != 0 {
		t.Fatalf("drawn: %+v", f)
	}
	var n int
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { n, err = floats.CheckLow(e.ctx, tx, e.hh, e.now); return }))
	if n != 1 || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'float_low' AND member_id = $1 AND status = 'open'`, e.dad) != 1 {
		t.Fatalf("low alert: %d", n)
	}
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { n, err = floats.CheckLow(e.ctx, tx, e.hh, e.now); return }))
	if n != 0 {
		t.Fatal("alerted twice")
	}
	// Kairav may not close it; Dad gets the remainder back.
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		if _, err := floats.Close(e.ctx, tx, e.hh, e.kairav, f.ID, floats.Return, "", e.now); err != floats.ErrNotFound {
			t.Fatalf("kairav closed: %v", err)
		}
		return nil
	}))
	var closed floats.Float
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		closed, err = floats.Close(e.ctx, tx, e.hh, e.dad, f.ID, floats.Return, "", e.now)
		return
	}))
	var bal map[string]int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { bal, err = ledger.Balances(e.ctx, tx, e.hh); return }))
	if closed.Status != "closed" || bal["Assets:Cash:Float:Mom"] != 0 || bal["Assets:Cash:Dad"] != -460000 {
		t.Fatalf("close: %+v %v", closed, bal)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'float_low' AND status = 'open'`) != 0 {
		t.Fatal("low item left open")
	}
	// A cash hand-over to someone outside the household is a cash payment.
	r = e.say(e.dad, "gave Ramesh 500 cash")
	if r.Outcome != dictation.OutProposal {
		t.Fatalf("non-member: %+v", r)
	}
}

func TestRemindersAndContext(t *testing.T) {
	e := setup(t)
	r := e.say(e.kairav, "remind me if MakeMyTrip hasn't refunded 2,400 by Friday")
	if r.Outcome != dictation.OutObligation {
		t.Fatalf("%+v", r)
	}
	if e.count(`SELECT count(*) FROM obligation WHERE kind = 'refund' AND member_id = $1 AND due_by = '2026-12-04'
		AND counterparty = 'makemytrip' AND expected_paise = 240000 AND opened_by = 'user'`, e.kairav) != 1 {
		t.Fatal("obligation")
	}
	r = e.say(e.kairav, "remind me to pay the maid on 5 Jan")
	if r.Outcome != dictation.OutReminder || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'dictation_reminder'
		AND member_id = $1 AND payload->>'due_on' = '2027-01-05'`, e.kairav) != 1 {
		t.Fatalf("todo %+v", r)
	}
	r = e.say(e.kairav, "in Goa till Sunday with the ACM folks")
	if r.Outcome != dictation.OutContext || e.count(`SELECT count(*) FROM context WHERE name = 'Goa' AND status = 'proposed'
		AND proposed_from = 'dictation' AND ends_on = '2026-12-06'`) != 1 {
		t.Fatalf("context %+v", r)
	}
	r = e.say(e.kairav, "start a project for the kitchen renovation, budget 2 lakh")
	if r.Outcome != dictation.OutContext || e.count(`SELECT count(*) FROM context c WHERE c.name = 'Kitchen Renovation'
		AND c.kind = 'project' AND c.budget_paise = 20000000 AND c.status = 'proposed' AND c.proposed_from = 'dictation'
		AND NOT EXISTS (SELECT 1 FROM context_place p WHERE p.context_id = c.id)`) != 1 {
		t.Fatalf("budgeted context %+v", r)
	}
	if e.count(`SELECT count(*) FROM txn_proposal`) != 0 {
		t.Fatal("a budget became an expense")
	}
	r = e.say(e.kairav, "blah blah")
	if r.Status != "not_understood" {
		t.Fatalf("%+v", r)
	}
}

// fakeModels reads every transcript as a ₹750 expense at a florist, and records labels.
type fakeModels struct{ labels []dictation.Intent }

func (f *fakeModels) Transcribe(ctx context.Context, hh, id int64, audio []byte, mime string) (string, error) {
	return "seven fifty for flowers", nil
}

func (f *fakeModels) Intent(ctx context.Context, hh, id int64, transcript string, now time.Time) (*dictation.Intent, error) {
	return &dictation.Intent{Intent: dictation.Expense, AmountPaise: 75000, AmountText: "seven fifty", What: "flowers",
		PaidWith: "cash", Confidence: 0.9}, nil
}

func (f *fakeModels) Label(ctx context.Context, hh, id int64, transcript string, in dictation.Intent, edited bool, member int64) error {
	f.labels = append(f.labels, in)
	return nil
}

func TestUnsureAsksAndConfirmWithEdits(t *testing.T) {
	e := setup(t)
	// No model: an unsure reading comes back to confirm, and nothing is proposed.
	r := e.say(e.kairav, "gave Papa 3000")
	if r.Status != "needs_confirm" || e.count(`SELECT count(*) FROM txn_proposal`)+e.count(`SELECT count(*) FROM cash_float`) != 0 {
		t.Fatalf("%+v", r)
	}
	// The member fixes it: it was cash for the household's dad.
	edit := r.Intent
	edit.PaidWith = "cash"
	edit.PersonMemberID = &e.dad
	c, err := e.svc.Confirm(e.ctx, e.caller(e.kairav), r.ID, &edit, false)
	e.must(err)
	if c.Status != "done" || c.Outcome != dictation.OutFloat || c.ParsedBy != "member" {
		t.Fatalf("confirm %+v", c)
	}
	if _, err := e.svc.Confirm(e.ctx, e.caller(e.kairav), r.ID, nil, false); err != dictation.ErrDecided {
		t.Fatalf("second confirm: %v", err)
	}
	// Someone else's dictation is not found.
	r2 := e.say(e.kairav, "remind me to renew the car insurance")
	if _, err := e.svc.Confirm(e.ctx, e.caller(e.mom), r2.ID, nil, true); err != dictation.ErrNotFound {
		t.Fatalf("other member: %v", err)
	}
	rej, err := e.svc.Confirm(e.ctx, e.caller(e.kairav), r2.ID, nil, true)
	e.must(err)
	if rej.Status != "rejected" {
		t.Fatalf("%+v", rej)
	}

	// With a model: audio is transcribed, the model's reading always asks first, and confirming it
	// posts and labels.
	fm := &fakeModels{}
	e.svc.Models = fm
	r, err = e.svc.Submit(e.ctx, e.caller(e.kairav), dictation.Request{Audio: []byte("synthetic audio"), AudioMIME: "audio/ogg"})
	e.must(err)
	if r.Status != "needs_confirm" || r.ParsedBy != "model" || r.Transcript != "seven fifty for flowers" {
		t.Fatalf("model reading %+v", r)
	}
	c, err = e.svc.Confirm(e.ctx, e.caller(e.kairav), r.ID, nil, false)
	e.must(err)
	if c.Outcome != dictation.OutProposal || len(fm.labels) != 1 {
		t.Fatalf("model confirm %+v %d", c, len(fm.labels))
	}
	var amount int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT amount_paise FROM txn_proposal WHERE id = $1`, pid(t, c)).Scan(&amount))
	if amount != 75000 {
		t.Fatalf("amount %d", amount)
	}
}
