package bills_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestDueDates(t *testing.T) {
	d := func(s string) time.Time { x, _ := time.Parse("2006-01-02", s); return x }
	cases := []struct {
		due, cadence string
		day          int
		want         string
	}{
		{"2026-12-10", "monthly", 10, "2027-01-10"},
		{"2027-01-31", "monthly", 31, "2027-02-28"},
		{"2027-02-28", "monthly", 31, "2027-03-31"},
		{"2026-12-05", "bimonthly", 5, "2027-02-05"},
		{"2026-11-30", "quarterly", 30, "2027-02-28"},
		{"2026-12-15", "yearly", 15, "2027-12-15"},
	}
	for _, c := range cases {
		if got := bills.Next(d(c.due), c.cadence, c.day).Format("2006-01-02"); got != c.want {
			t.Errorf("Next(%s, %s): %s, want %s", c.due, c.cadence, got, c.want)
		}
	}
	if got := bills.FirstDue(d("2026-12-03"), 2).Format("2006-01-02"); got != "2027-01-02" {
		t.Errorf("FirstDue: %s", got)
	}
	if got := bills.FirstDue(d("2026-12-03"), 3).Format("2006-01-02"); got != "2026-12-03" {
		t.Errorf("FirstDue today: %s", got)
	}
}

func TestPick(t *testing.T) {
	b := bills.Bill{Name: "Electricity", MatchWords: []string{"bescom"}}
	day := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	cands := []bills.Candidate{
		{EntryID: 1, Date: day, Paise: 210000, Text: "UPI BESCOM BILLPAY"},
		{EntryID: 2, Date: day, Paise: 210000, Text: "Swiggy order"},
	}
	if i, ok := bills.Pick(b, 200000, cands); !ok || i != 0 {
		t.Fatalf("pick %d %v", i, ok)
	}
	// Two payments to the same payee: ask, don't guess.
	cands[1].Text = "BESCOM bill"
	if _, ok := bills.Pick(b, 200000, cands); ok {
		t.Fatal("picked one of two look-alikes")
	}
	// Words that don't name the bill never match.
	if _, ok := bills.Pick(b, 200000, []bills.Candidate{{EntryID: 3, Date: day, Paise: 200000, Text: "Amazon"}}); ok {
		t.Fatal("matched by amount alone")
	}
}

type env struct {
	t        *testing.T
	d        *testdb.DB
	ctx      context.Context
	hh       int64
	dad, mom int64
	bankAcc  int64
	uncat    int64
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
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: strp("2210")})
		if err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&e.bankAcc)
	}))
	return e
}

func strp(s string) *string { return &s }

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pay(date string, paise int64, narration string) int64 {
	d, _ := time.Parse("2006-01-02", date)
	var id int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: d, Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: e.bankAcc, Paise: -paise}, {AccountID: e.uncat, Paise: paise}}})
		return
	}))
	return id
}

func (e *env) run(date string) bills.Result {
	e.t.Helper()
	d, _ := time.Parse("2006-01-02", date)
	now := time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, bills.IST)
	var res bills.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { res, err = bills.Run(e.ctx, tx, e.hh, now); return }))
	return res
}

func (e *env) open(kind string) int {
	var n int
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT count(*) FROM inbox_item WHERE kind = $1 AND status = 'open' AND member_id = $2`, kind, e.dad).Scan(&n))
	return n
}

func TestBillNudgeMissedPaidJump(t *testing.T) {
	e := setup(t)
	var b bills.Bill
	exp := int64(200000)
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.mom, func(tx pgx.Tx) (err error) {
		b, err = bills.Create(e.ctx, tx, e.hh, e.mom, bills.Input{Kind: strp("electricity"), Name: strp("Electricity"),
			PayerMemberID: &e.dad, ExpectedPaise: &exp, DueDay: intp(10), MatchWords: []string{"bescom"}},
			time.Date(2026, 12, 3, 10, 0, 0, 0, bills.IST))
		return
	}))
	if b.NextDueOn != "2026-12-10" {
		t.Fatalf("next due %s", b.NextDueOn)
	}
	if r := e.run("2026-12-06"); r.Due != 0 {
		t.Fatalf("too early: %+v", r)
	}
	if r := e.run("2026-12-07"); r.Due != 1 || e.open("bill_due") != 1 {
		t.Fatalf("nudge: %+v", r)
	}
	e.run("2026-12-08")
	if e.open("bill_due") != 1 {
		t.Fatal("nudged twice")
	}
	e.pay("2026-12-09", 50000, "Swiggy dinner") // not the bill
	if r := e.run("2026-12-11"); r.Missed != 1 || e.open("bill_missed") != 1 || e.open("bill_due") != 0 {
		t.Fatalf("missed: %+v", r)
	}
	// Paid late and dearer: missed resolves, a jump is raised, the bill moves on.
	entry := e.pay("2026-12-12", 260000, "UPI/BESCOM BILL PAYMENT")
	r := e.run("2026-12-12")
	if r.Paid != 1 || r.Jumps != 1 || e.open("bill_missed") != 0 || e.open("bill_jump") != 1 {
		t.Fatalf("paid: %+v", r)
	}
	var next string
	var last int64
	var cycleEntry int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT to_char(b.next_due_on, 'YYYY-MM-DD'), b.last_paid_paise, c.entry_id FROM household_bill b
		JOIN bill_cycle c ON c.bill_id = b.id AND c.due_on = '2026-12-10' WHERE b.id = $1`, b.ID).Scan(&next, &last, &cycleEntry))
	if next != "2027-01-10" || last != 260000 || cycleEntry != entry {
		t.Fatalf("after paying: %s %d %d", next, last, cycleEntry)
	}
	// Paid early next month at about the same amount: no nudge, no jump.
	e.pay("2027-01-04", 265000, "BESCOM")
	r = e.run("2027-01-07")
	if r.Paid != 1 || r.Due != 0 || r.Jumps != 0 {
		t.Fatalf("early: %+v", r)
	}
	// February is never paid: after the give-up window the bill is left missed and moves on.
	r = e.run("2027-02-27")
	if r.Missed != 1 {
		t.Fatalf("give up: %+v", r)
	}
	var status string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT status FROM bill_cycle WHERE bill_id = $1 AND due_on = '2027-02-10'`, b.ID).Scan(&status))
	if status != "missed" {
		t.Fatalf("february %s", status)
	}
}

func TestBillAccess(t *testing.T) {
	e := setup(t)
	var kid int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Kid', 'member') RETURNING id`, e.hh).Scan(&kid)
	}))
	var b bills.Bill
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.mom, func(tx pgx.Tx) (err error) {
		b, err = bills.Create(e.ctx, tx, e.hh, e.mom, bills.Input{Kind: strp("gas"), Name: strp("Gas"), DueDay: intp(5)}, time.Now())
		return
	}))
	// Everyone sees it; only the creator, payer or admin may change it.
	name := "Piped gas"
	err := db.AsMember(e.ctx, e.d.App, e.hh, kid, func(tx pgx.Tx) error {
		list, err := bills.List(e.ctx, tx)
		if err != nil || len(list) != 1 {
			t.Fatalf("kid sees %d: %v", len(list), err)
		}
		_, err = bills.Update(e.ctx, tx, e.hh, b.ID, bills.Input{Name: &name})
		return err
	})
	if err != bills.ErrForbidden {
		t.Fatalf("kid updated: %v", err)
	}
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		_, err := bills.Update(e.ctx, tx, e.hh, b.ID, bills.Input{Name: &name})
		return err
	}))
	bad := "weekly"
	err = db.AsMember(e.ctx, e.d.App, e.hh, e.mom, func(tx pgx.Tx) error {
		_, err := bills.Update(e.ctx, tx, e.hh, b.ID, bills.Input{Cadence: &bad})
		return err
	})
	if err == nil {
		t.Fatal("bad cadence accepted")
	}
}

func intp(i int) *int { return &i }
