package found_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/found"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t        *testing.T
	d        *testdb.DB
	ctx      context.Context
	hh       int64
	dad, mom int64
	bankAcc  int64
	uncat    int64
	n        int
}

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background()}
	e.must(db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if err := tx.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Mom', 'member') RETURNING id`, e.hh).Scan(&e.mom); err != nil {
			return err
		}
		e.uncat, err = ledger.SystemAccount(e.ctx, tx, e.hh, ledger.KeyUncategorizedExpense)
		return err
	}))
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		last4 := "2210"
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		if err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&e.bankAcc)
	}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func at(date string) time.Time {
	d, _ := time.Parse("2006-01-02", date)
	return time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, found.IST)
}

// msg stores an email or SMS as it arrives (redacted text).
func (e *env) msg(member int64, source, sender, text, date string) int64 {
	e.n++
	var id int64
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $4) RETURNING id`, e.hh, member, source, fmt.Sprintf("t:%d", e.n), at(date), sender, text).Scan(&id))
	return id
}

func (e *env) run(date string) found.Result {
	e.t.Helper()
	var res found.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		// New messages through the one classifier pass, then the daily payments look.
		c, err := classify.Run(e.ctx, tx, e.hh, at(date))
		if err != nil {
			return err
		}
		p, err := found.Run(e.ctx, tx, e.hh, at(date))
		res = c.Found
		res.Updated += p.Updated
		res.Asked += p.Asked
		res.Jumps += p.Jumps
		res.FromPayments += p.FromPayments
		return err
	}))
	return res
}

func (e *env) card(kind string) (int64, int64, string) {
	e.t.Helper()
	var id, member int64
	var title string
	err := e.d.Sys.QueryRow(e.ctx, `SELECT (payload->>'found_id')::bigint, member_id, title FROM inbox_item WHERE household_id = $1 AND kind = $2
		AND status = 'open' ORDER BY id DESC LIMIT 1`, e.hh, kind).Scan(&id, &member, &title)
	if err == pgx.ErrNoRows {
		return 0, 0, ""
	}
	e.must(err)
	return id, member, title
}

func (e *env) count(kind string) int {
	var n int
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = $2 AND status = 'open'`, e.hh, kind).Scan(&n))
	return n
}

func (e *env) sys(f func(tx pgx.Tx) error) { e.must(db.InTx(e.ctx, e.d.Sys, f)) }

func TestBillFoundAcceptedThenUpdated(t *testing.T) {
	e := setup(t)
	e.msg(e.dad, "email", "Tata Power <billing@tatapower.com>",
		"Your electricity bill\nConsumer No: XX4417\nBill Amount: Rs. 2,000.00\nDue Date: 12/12/2026", "2026-12-01")
	e.msg(e.dad, "sms", "AX-HDFCBK", "Rs 500 debited from A/c XX2210 to Swiggy", "2026-12-01")
	r := e.run("2026-12-01")
	if r.Read != 2 || r.Notices != 1 || r.Asked != 1 {
		t.Fatalf("run: %+v", r)
	}
	id, member, title := e.card("bill_found")
	if id == 0 || member != e.dad {
		t.Fatalf("card %d to %d: %s", id, member, title)
	}
	// Re-running reads nothing again.
	if r := e.run("2026-12-01"); r.Read != 0 || r.Asked != 0 {
		t.Fatalf("rerun: %+v", r)
	}
	var done string
	e.sys(func(tx pgx.Tx) (err error) {
		done, err = found.Accept(e.ctx, tx, e.hh, e.dad, id, e.mom, at("2026-12-01"))
		return
	})
	if e.count("bill_found") != 0 || done == "" {
		t.Fatalf("card left open: %q", done)
	}
	var b bills.Bill
	e.sys(func(tx pgx.Tx) (err error) {
		var ok bool
		b, ok, err = bills.ByBiller(e.ctx, tx, e.hh, "tata_power", "4417")
		if err == nil && !ok {
			t.Fatal("no bill")
		}
		return
	})
	if b.PayerMemberID != e.mom || b.Source != "found" || b.NextDueOn != "2026-12-12" || b.BilledPaise == nil || *b.BilledPaise != 200000 {
		t.Fatalf("bill %+v", b)
	}
	// Paid; next month's bill is 30% dearer and due on another day: jump now, date moves.
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE household_bill SET last_paid_paise = 200000, next_due_on = '2027-01-12' WHERE id = $1`, b.ID)
		return err
	})
	e.msg(e.dad, "email", "Tata Power <billing@tatapower.com>",
		"Your electricity bill\nConsumer No: XX4417\nBill Amount: Rs. 2,600.00\nDue Date: 09/01/2027", "2026-12-30")
	r = e.run("2026-12-30")
	if r.Updated != 1 || r.Jumps != 1 || r.Asked != 0 || e.count("bill_jump") != 1 {
		t.Fatalf("second bill: %+v", r)
	}
	var next string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT to_char(next_due_on, 'YYYY-MM-DD') FROM household_bill WHERE id = $1`, b.ID).Scan(&next))
	if next != "2027-01-09" {
		t.Fatalf("next due %s", next)
	}
}

func TestDeadlineFoundReplyAndMoved(t *testing.T) {
	e := setup(t)
	e.msg(e.mom, "email", "LIC of India <noreply@licindia.com>",
		"Premium due for Policy No XX5521. Premium Amount Rs 12,450 due date 15-Jan-2027.", "2026-12-01")
	e.run("2026-12-01")
	id, member, _ := e.card("deadline_found")
	if id == 0 || member != e.mom {
		t.Fatalf("card %d to %d", id, member)
	}
	var ans found.Answer
	e.sys(func(tx pgx.Tx) (err error) {
		ans, err = found.Reply(e.ctx, tx, e.hh, e.mom, id, "hmm", at("2026-12-01"))
		return
	})
	if ans.Question == "" {
		t.Fatalf("no question back: %+v", ans)
	}
	e.sys(func(tx pgx.Tx) (err error) {
		ans, err = found.Reply(e.ctx, tx, e.hh, e.mom, id, "Dad handles it", at("2026-12-01"))
		return
	})
	if ans.Done == "" {
		t.Fatalf("not accepted: %+v", ans)
	}
	var who int64
	var due, rec, source string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT responsible_member_id, to_char(due_on, 'YYYY-MM-DD'), recurrence, source FROM family_deadline
		WHERE household_id = $1`, e.hh).Scan(&who, &due, &rec, &source))
	if who != e.dad || due != "2027-01-15" || rec != "yearly" || source != "found" {
		t.Fatalf("deadline %d %s %s %s", who, due, rec, source)
	}
	// The grace-period reminder names a later date: the deadline follows it, nothing is asked.
	e.msg(e.mom, "sms", "VM-LICIND", "LIC: Premium due for Policy XX5521 Rs 12,450. Pay by 14/02/2027 to avoid lapse.", "2027-01-20")
	if r := e.run("2027-01-20"); r.Updated != 1 || r.Asked != 0 {
		t.Fatalf("second notice: %+v", r)
	}
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT to_char(due_on, 'YYYY-MM-DD') FROM family_deadline WHERE household_id = $1`, e.hh).Scan(&due))
	if due != "2027-02-14" {
		t.Fatalf("moved to %s", due)
	}
}

func TestNotOursAndPayments(t *testing.T) {
	e := setup(t)
	e.msg(e.dad, "sms", "VM-ACTBRD", "ACT Fibernet: Amount due Rs 1,179 for A/c XX9001. Due on 10/12/2026", "2026-12-01")
	e.run("2026-12-01")
	id, _, _ := e.card("bill_found")
	e.sys(func(tx pgx.Tx) error { return found.Ignore(e.ctx, tx, e.hh, id) })
	e.msg(e.dad, "sms", "VM-ACTBRD", "ACT Fibernet: Amount due Rs 1,179 for A/c XX9001. Due on 10/01/2027", "2026-12-31")
	if r := e.run("2026-12-31"); r.Notices != 1 || r.Asked != 0 {
		t.Fatalf("asked again: %+v", r)
	}

	// Paying BESCOM with no bill tracked: found from the payment, asked once.
	e.sys(func(tx pgx.Tx) error {
		_, err := ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: at("2026-12-20"), Narration: "UPI/BESCOM BILLPAY", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: e.bankAcc, Paise: -182000}, {AccountID: e.uncat, Paise: 182000}}})
		return err
	})
	r := e.run("2027-01-02")
	if r.FromPayments != 1 {
		t.Fatalf("payments: %+v", r)
	}
	id, member, title := e.card("bill_found")
	if member != e.dad {
		t.Fatalf("payment card to %d: %s", member, title)
	}
	if r := e.run("2027-01-03"); r.FromPayments != 0 {
		t.Fatalf("asked twice: %+v", r)
	}
	e.sys(func(tx pgx.Tx) (err error) {
		_, err = found.Accept(e.ctx, tx, e.hh, e.dad, id, e.dad, at("2027-01-03"))
		return
	})
	var exp int64
	var day int
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT expected_paise, due_day FROM household_bill WHERE biller_key = 'bescom'`).Scan(&exp, &day))
	if exp != 182000 || day != 20 {
		t.Fatalf("bescom bill %d day %d", exp, day)
	}
}

func TestManualBillTakesBiller(t *testing.T) {
	e := setup(t)
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		k, n, d := "gas", "Piped gas", 20
		_, err := bills.Create(e.ctx, tx, e.hh, e.dad, bills.Input{Kind: &k, Name: &n, DueDay: &d}, at("2026-12-01"))
		return err
	}))
	e.msg(e.mom, "sms", "AD-MGLTD", "Mahanagar Gas: Amount due Rs.640 for BP No 1234567 pay by 18 Dec 2026", "2026-12-05")
	if r := e.run("2026-12-05"); r.Updated != 1 || r.Asked != 0 {
		t.Fatalf("run: %+v", r)
	}
	var key, next string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT biller_key, to_char(next_due_on, 'YYYY-MM-DD') FROM household_bill WHERE household_id = $1`, e.hh).Scan(&key, &next))
	if key != "mgl" || next != "2026-12-18" {
		t.Fatalf("%s %s", key, next)
	}
}
