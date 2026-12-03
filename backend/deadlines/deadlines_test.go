package deadlines_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestStageAndNext(t *testing.T) {
	for left, want := range map[int]int{45: 0, 31: 0, 30: 30, 12: 30, 7: 7, 2: 7, 1: 1, 0: 1, -1: 0} {
		if got := deadlines.Stage(left); got != want {
			t.Errorf("Stage(%d) = %d, want %d", left, got, want)
		}
	}
	d := func(s string) time.Time { x, _ := time.Parse("2006-01-02", s); return x }
	cases := []struct{ due, rec, want string }{
		{"2026-12-15", "monthly", "2027-01-15"},
		{"2027-01-31", "monthly", "2027-02-28"},
		{"2026-11-30", "quarterly", "2027-02-28"},
		{"2026-12-15", "half_yearly", "2027-06-15"},
		{"2028-02-29", "yearly", "2029-02-28"},
	}
	for _, c := range cases {
		if got := deadlines.Next(d(c.due), c.rec, d(c.due).Day()).Format("2006-01-02"); got != c.want {
			t.Errorf("Next(%s, %s) = %s, want %s", c.due, c.rec, got, c.want)
		}
	}
}

type env struct {
	t             *testing.T
	d             *testdb.DB
	ctx           context.Context
	hh            int64
	dad, mom, kid int64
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
		return tx.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Kid', 'member') RETURNING id`, e.hh).Scan(&e.kid)
	}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) run(date string) deadlines.Result {
	e.t.Helper()
	d, _ := time.Parse("2006-01-02", date)
	now := time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, deadlines.IST)
	var res deadlines.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { res, err = deadlines.Run(e.ctx, tx, e.hh, now); return }))
	return res
}

// open lists the open deadline_due keys for a member.
func (e *env) open(member int64) []string {
	e.t.Helper()
	rows, err := e.d.Sys.Query(e.ctx, `SELECT dedupe_key FROM inbox_item WHERE kind = 'deadline_due' AND status = 'open' AND member_id = $1 ORDER BY id`, member)
	e.must(err)
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	e.must(err)
	return keys
}

func (e *env) create(as int64, in deadlines.Input) deadlines.Deadline {
	e.t.Helper()
	var d deadlines.Deadline
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, as, func(tx pgx.Tx) (err error) {
		d, err = deadlines.Create(e.ctx, tx, e.hh, as, in)
		return
	}))
	return d
}

func sp(s string) *string { return &s }
func ip(i int64) *int64   { return &i }

func TestDeadlineStagesAndRollForward(t *testing.T) {
	e := setup(t)
	// Mom files the car insurance; Dad renews it every year.
	d := e.create(e.mom, deadlines.Input{Kind: sp("vehicle_insurance"), Title: sp("Car insurance"), ResponsibleMemberID: &e.dad,
		DueOn: sp("2027-01-15"), Recurrence: sp("yearly"), AmountPaise: ip(1850000)})
	if d.ResponsibleMemberID != e.dad || d.Status != "active" {
		t.Fatalf("created %+v", d)
	}
	if r := e.run("2026-12-15"); r.Reminders != 0 {
		t.Fatalf("31 days out: %+v", r)
	}
	if r := e.run("2026-12-16"); r.Reminders != 1 {
		t.Fatalf("30 days out: %+v", r)
	}
	e.run("2026-12-20")
	if k := e.open(e.dad); len(k) != 1 || k[0] != "deadline:"+itoa(d.ID)+":2027-01-15:30" {
		t.Fatalf("after 30: %v", k)
	}
	if len(e.open(e.mom)) != 0 {
		t.Fatal("reminder went to the creator, not the responsible member")
	}
	// 7 days: the 30-day item is superseded.
	if r := e.run("2027-01-08"); r.Reminders != 1 {
		t.Fatalf("7 days: %+v", r)
	}
	if k := e.open(e.dad); len(k) != 1 || k[0] != "deadline:"+itoa(d.ID)+":2027-01-15:7" {
		t.Fatalf("after 7: %v", k)
	}
	e.run("2027-01-14")
	if k := e.open(e.dad); len(k) != 1 || k[0] != "deadline:"+itoa(d.ID)+":2027-01-15:1" {
		t.Fatalf("after 1: %v", k)
	}
	var title string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT title FROM inbox_item WHERE dedupe_key = $1`, "deadline:"+itoa(d.ID)+":2027-01-15:1").Scan(&title))
	if title != "Car insurance is due tomorrow (Fri 15 Jan) — ₹18,500" {
		t.Fatalf("title %q", title)
	}
	// Passed: closed and rolled a year on.
	if r := e.run("2027-01-16"); r.Rolled != 1 || r.Reminders != 0 {
		t.Fatalf("roll: %+v", r)
	}
	if len(e.open(e.dad)) != 0 {
		t.Fatal("passed reminder left open")
	}
	var due string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT to_char(due_on, 'YYYY-MM-DD') FROM family_deadline WHERE id = $1`, d.ID).Scan(&due))
	if due != "2028-01-15" {
		t.Fatalf("rolled to %s", due)
	}

	// A one-off created 5 days out gets the 7-day reminder only, and is done once passed.
	o := e.create(e.mom, deadlines.Input{Kind: sp("property_tax"), Title: sp("Property tax"), DueOn: sp("2027-01-21")})
	if r := e.run("2027-01-16"); r.Reminders != 1 {
		t.Fatalf("one-off: %+v", r)
	}
	if k := e.open(e.mom); len(k) != 1 || k[0] != "deadline:"+itoa(o.ID)+":2027-01-21:7" {
		t.Fatalf("one-off keys %v", k)
	}
	if r := e.run("2027-01-22"); r.Done != 1 {
		t.Fatalf("done: %+v", r)
	}
	var status string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT status FROM family_deadline WHERE id = $1`, o.ID).Scan(&status))
	if status != "done" || len(e.open(e.mom)) != 0 {
		t.Fatalf("one-off %s %v", status, e.open(e.mom))
	}

	// A monthly SIP missed by a long gap rolls past every passed occurrence.
	s := e.create(e.dad, deadlines.Input{Kind: sp("sip"), Title: sp("SIP"), DueOn: sp("2027-01-05"), Recurrence: sp("monthly")})
	e.run("2027-03-20")
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT to_char(due_on, 'YYYY-MM-DD') FROM family_deadline WHERE id = $1`, s.ID).Scan(&due))
	if due != "2027-04-05" {
		t.Fatalf("sip rolled to %s", due)
	}
}

func TestDeadlineAccess(t *testing.T) {
	e := setup(t)
	d := e.create(e.mom, deadlines.Input{Kind: sp("fd_maturity"), Title: sp("FD matures"), DueOn: sp("2027-03-01")})
	newTitle := "FD #2 matures"
	err := db.AsMember(e.ctx, e.d.App, e.hh, e.kid, func(tx pgx.Tx) error {
		list, err := deadlines.List(e.ctx, tx)
		if err != nil || len(list) != 1 {
			t.Fatalf("kid sees %d: %v", len(list), err)
		}
		_, err = deadlines.Update(e.ctx, tx, e.hh, d.ID, deadlines.Input{Title: &newTitle})
		return err
	})
	if err != deadlines.ErrForbidden {
		t.Fatalf("kid updated: %v", err)
	}
	// The admin may.
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		_, err := deadlines.Update(e.ctx, tx, e.hh, d.ID, deadlines.Input{Title: &newTitle})
		return err
	}))
	for _, in := range []deadlines.Input{
		{Title: sp("x"), Kind: sp("lottery")},
		{Title: sp("x"), DueOn: sp("01/03/2027")},
		{Title: sp("x"), Recurrence: sp("weekly")},
		{Title: sp("  ")},
		{Title: sp("x"), ResponsibleMemberID: ip(999999)},
	} {
		in := in
		err := db.AsMember(e.ctx, e.d.App, e.hh, e.mom, func(tx pgx.Tx) error {
			if in.DueOn == nil {
				in.DueOn = sp("2027-03-01")
			}
			_, err := deadlines.Create(e.ctx, tx, e.hh, e.mom, in)
			return err
		})
		if err == nil {
			t.Fatalf("accepted %+v", in)
		}
	}
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }
