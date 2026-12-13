package agent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// filedCard posts a payment and files its card (confirmed) to cat; it returns the entry.
func (e *env) filedCard(day, payee, dir string, paise, cat int64) int64 {
	e.t.Helper()
	on, _ := time.ParseInLocation("2006-01-02", day, agent.IST)
	var entry int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var ev int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', $3, now(), 'VM-SYNBNK', 'redacted', 'x') RETURNING id`, e.hh, e.kairav, day+payee).Scan(&ev); err != nil {
			return err
		}
		signed := -paise
		if dir == "credit" {
			signed = paise
		}
		var err error
		if entry, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: on, Narration: payee, RawEventID: &ev, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: e.kAcc, Paise: signed}, {AccountID: cat, Paise: -signed}}}); err != nil {
			return err
		}
		_, err = tx.Exec(e.ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, counterparty, confidence, status, entry_id, category_account_id, registry_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0.9, 'confirmed', $9, $10, $11)`,
			e.hh, e.kairav, ev, "k-"+itoa(ev), day, paise, dir, payee, entry, cat, e.kReg)
		return err
	}))
	return entry
}

func (e *env) sum(acc int64) (n int64) {
	e.t.Helper()
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT COALESCE(SUM(amount_paise), 0) FROM posting WHERE account_id = $1`, acc).Scan(&n))
	return
}

func (e *env) approvalCard(key string) (int64, string, []string) {
	return e.card("approve:" + key)
}

func TestIntegrationRecategorizeNeedsApproval(t *testing.T) {
	e := setup(t)
	entry := e.filedCard("2026-12-04", "IRCTC", "debit", 1800_00, e.dining)
	var out string
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out = call("propose_recategorize", `{"entry_ids":[`+itoa(entry)+`],"category":"Expenses:Travel","why":"IRCTC is train tickets."}`)
		return `{"answer":"I've put a card on Home to move it to Travel.","entry_ids":[]}`
	}
	if _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "IRCTC isn't food"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "nothing has changed yet") {
		t.Fatal(out)
	}
	// Asking changes nothing in the books.
	if e.sum(e.travel) != 0 || e.sum(e.dining) != 1800_00 {
		t.Fatalf("moved before approval: travel %d dining %d", e.sum(e.travel), e.sum(e.dining))
	}
	id, title, opts := e.approvalCard("recat:Expenses:Travel:" + itoa(entry))
	if title != "Move ₹1,800 at IRCTC to Travel?" || len(opts) != 2 {
		t.Fatalf("%q %v", title, opts)
	}
	// A bad category or someone else's entry goes back to the model.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out = call("propose_recategorize", `{"entry_ids":[`+itoa(entry)+`],"category":"Expenses:Made-Up","why":"x y z"}`)
		return `{"answer":"ok","entry_ids":[]}`
	}
	e.must(func() error { _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "x"}); return err }())
	if !strings.Contains(out, "no category") {
		t.Fatal(out)
	}
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out = call("propose_recategorize", `{"entry_ids":[`+itoa(entry)+`],"category":"Expenses:Travel","why":"x y z"}`)
		return `{"answer":"ok","entry_ids":[]}`
	}
	e.must(func() error { _, err := e.a.Ask(e.ctx, e.hh, e.priya, agent.AskRequest{Question: "x"}); return err }())
	if !strings.Contains(out, "isn't one you can see") {
		t.Fatal(out)
	}

	// The tap applies it, without a model.
	e.a.Models = nil
	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: opts[0]})
	if err != nil || !strings.Contains(ans.Done, "Moved 1 payment(s) to Travel") {
		t.Fatalf("%+v %v", ans, err)
	}
	if e.sum(e.travel) != 1800_00 || e.sum(e.dining) != 0 {
		t.Fatalf("after approval: travel %d dining %d", e.sum(e.travel), e.sum(e.dining))
	}
	if ans, _ := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: opts[0]}); ans.Done != "Already done" {
		t.Fatalf("second tap: %+v", ans)
	}
	// Undo moves it back (a new entry; history is kept).
	var action int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM agent_log WHERE tool = 'recategorize'`).Scan(&action))
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, action); err != nil {
		t.Fatal(err)
	}
	if e.sum(e.travel) != 0 || e.sum(e.dining) != 1800_00 {
		t.Fatalf("after undo: travel %d dining %d", e.sum(e.travel), e.sum(e.dining))
	}
}

func TestIntegrationSplitApprovalDeclined(t *testing.T) {
	e := setup(t)
	entry := e.filedCard("2026-12-04", "TOIT", "debit", 2400_00, e.dining)
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		call("propose_split", `{"entry_id":`+itoa(entry)+`,"with":["Rohan","rohan","Priya"],"why":"You said dinner was with Rohan and Priya."}`)
		return `{"answer":"Card's on Home.","entry_ids":[]}`
	}
	e.must(func() error {
		_, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "toit was split"})
		return err
	}())
	id, title, opts := e.approvalCard("split:" + itoa(entry))
	if title != "Was ₹2,400 at TOIT split with Rohan and Priya?" {
		t.Fatal(title)
	}
	e.a.Models = nil
	if ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: opts[1]}); err != nil || ans.Done == "" {
		t.Fatalf("%+v %v", ans, err)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE entry_id = $1 AND split_with IS NOT NULL`, entry); n != 0 {
		t.Fatal("declined but split")
	}
	// Approved this time (a new card): split_with is set, and undo clears it.
	e.must2(e.d.Sys.Exec(e.ctx, `DELETE FROM inbox_item WHERE id = $1`, id))
	e.a.Models = e.s
	e.must(func() error {
		_, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "toit was split"})
		return err
	}())
	id, _, _ = e.approvalCard("split:" + itoa(entry))
	e.a.Models = nil
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: opts[0]}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE entry_id = $1 AND split_with = '{Rohan,Priya}'`, entry); n != 1 {
		t.Fatal("not split")
	}
	var action int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM agent_log WHERE tool = 'split'`).Scan(&action))
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, action); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE entry_id = $1 AND split_with IS NOT NULL`, entry); n != 0 {
		t.Fatal("undo kept the split")
	}
}

func (e *env) must2(_ any, err error) { e.t.Helper(); e.must(err) }

// fakeSW records what was written to Splitwise.
type fakeSW struct {
	created []splitwise.NewExpense
	deleted []int64
}

func (f *fakeSW) CurrentUser(context.Context) (splitwise.User, error) { return splitwise.User{}, nil }
func (f *fakeSW) Expenses(context.Context, time.Time) ([]splitwise.Expense, error) {
	return nil, nil
}
func (f *fakeSW) Friends(context.Context) ([]splitwise.Friend, error) { return nil, nil }
func (f *fakeSW) CreateExpense(_ context.Context, x splitwise.NewExpense) (int64, error) {
	if err := x.Validate(); err != nil {
		return 0, err
	}
	f.created = append(f.created, x)
	return 9001, nil
}
func (f *fakeSW) DeleteExpense(_ context.Context, id int64) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func TestIntegrationSettleUpCardWritesSplitwiseOnlyOnTap(t *testing.T) {
	e := setup(t)
	const me, rohan = 101, 202
	sw := &fakeSW{}
	e.a.Splitwise = func(splitwise.Connection) (splitwise.API, error) { return sw, nil }
	var rohanAcc, other int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(e.ctx, `INSERT INTO splitwise_connection (household_id, member_id, splitwise_user_id, token_env)
			VALUES ($1, $2, $3, 'SPLITWISE_TEST')`, e.hh, e.kairav, me); err != nil {
			return err
		}
		var err error
		if rohanAcc, err = ledger.EnsureAccount(e.ctx, tx, e.hh, "Liabilities:Splitwise:Rohan", "liability", nil); err != nil {
			return err
		}
		if other, err = ledger.EnsureAccount(e.ctx, tx, e.hh, "Expenses:Splitwise", "expense", nil); err != nil {
			return err
		}
		if _, err := tx.Exec(e.ctx, `INSERT INTO splitwise_person (splitwise_user_id, name, account_id, household_id, member_id)
			VALUES ($1, 'Rohan Mehta', $2, $3, $4)`, rohan, rohanAcc, e.hh, e.kairav); err != nil {
			return err
		}
		// Kairav owes Rohan ₹750 on Splitwise.
		_, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: e.now, Narration: "Dinner", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: rohanAcc, Paise: -750_00}, {AccountID: other, Paise: 750_00}}})
		return err
	}))
	e.filedCard("2026-12-03", "ROHAN MEHTA", "debit", 750_00, e.dining) // pays him back
	e.filedCard("2026-12-03", "ROHIT", "debit", 750_00, e.dining)       // someone else, same amount
	e.filedCard("2026-12-06", "ROHAN MEHTA", "debit", 750_00, e.dining) // too recent to ask about yet

	n, err := agent.SuggestSettleUps(e.ctx, e.d.Sys, e.hh, e.now)
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if n, _ := agent.SuggestSettleUps(e.ctx, e.d.Sys, e.hh, e.now); n != 0 {
		t.Fatal("asked twice")
	}
	var id int64
	var title, body string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id, title, payload->>'body' FROM inbox_item WHERE dedupe_key LIKE '%approve:settle:p%'`).Scan(&id, &title, &body))
	if title != "Record ₹750 you paid Rohan in Splitwise?" || !strings.Contains(body, "Splitwise says you owe Rohan ₹750.") {
		t.Fatalf("%q %q", title, body)
	}
	if len(sw.created) != 0 {
		t.Fatal("wrote before the tap")
	}
	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: "Record in Splitwise"})
	if err != nil || !strings.Contains(ans.Done, "Recorded in Splitwise: ₹750, you paid Rohan.") {
		t.Fatalf("%+v %v", ans, err)
	}
	x := sw.created[0]
	if !x.Payment || x.PayerID != me || x.CostPaise != 750_00 || len(x.Shares) != 1 || x.Shares[0].UserID != rohan {
		t.Fatalf("%+v", x)
	}
	var action int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM agent_log WHERE tool = 'splitwise_settle_up'`).Scan(&action))
	if a, err := e.a.Undo(e.ctx, e.hh, e.kairav, action); err != nil || !a.Undone || len(sw.deleted) != 1 || sw.deleted[0] != 9001 {
		t.Fatalf("%+v %v %v", a, err, sw.deleted)
	}
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, action); err != nil || len(sw.deleted) != 1 {
		t.Fatalf("undo twice: %v %v", err, sw.deleted)
	}
}
