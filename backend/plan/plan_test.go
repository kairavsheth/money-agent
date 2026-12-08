package plan_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/plan"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestProgress(t *testing.T) {
	today := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	due := "2027-03-12"
	// Dec, Jan, Feb, Mar: 4 months for ₹24,000 = ₹6,000 a month.
	p := plan.Progress(2400000, 0, 0, "2026-12-08", &due, today)
	if p.MonthsLeft != 4 || p.Monthly != 600000 || p.DueThisMonth != 600000 || !p.OnTrack {
		t.Fatalf("fresh: %+v", p)
	}
	// ₹2,000 set aside this month: ₹4,000 still due this month, the monthly need is unchanged.
	p = plan.Progress(2400000, 200000, 200000, "2026-12-08", &due, today)
	if p.Monthly != 600000 || p.DueThisMonth != 400000 {
		t.Fatalf("part: %+v", p)
	}
	// Due on the 1st: that month doesn't count. Rounded up to the rupee.
	first := "2027-02-01"
	p = plan.Progress(1000001, 0, 0, "2026-12-08", &first, today)
	if p.MonthsLeft != 2 || p.Monthly != 500100 {
		t.Fatalf("first: %+v", p)
	}
	// Far behind a steady pace: not on track.
	p = plan.Progress(1200000, 0, 0, "2026-06-08", &due, today)
	if p.OnTrack {
		t.Fatalf("behind but on track: %+v", p)
	}
	// No date: nothing monthly.
	p = plan.Progress(1200000, 0, 0, "2026-06-08", nil, today)
	if p.Monthly != 0 || !p.OnTrack {
		t.Fatalf("no date: %+v", p)
	}
}

func TestMatchItems(t *testing.T) {
	items := []plan.Item{
		{Key: "bill:1@2026-12-10", Label: "Rent", Source: "bill", AmountPaise: -3000000},
		{Key: "card_bill:4", Label: "HDFC 4321 card bill", Source: "card_bill", AmountPaise: -2500000},
		{Key: "income:vpa:acme@x@2027-01", Label: "From ACME PAYROLL", Source: "income", AmountPaise: 10000000},
	}
	if m := plan.MatchItems(items, "rent is already paid"); len(m) != 1 || m[0].Key != "bill:1@2026-12-10" {
		t.Fatalf("rent: %+v", m)
	}
	if m := plan.MatchItems(items, "hdfc card is cleared"); len(m) != 1 || m[0].Source != "card_bill" {
		t.Fatalf("card: %+v", m)
	}
	if m := plan.MatchItems(items, "that's not my salary"); len(m) != 1 || m[0].Source != "income" {
		t.Fatalf("salary: %+v", m)
	}
	if m := plan.MatchItems(items, "already paid"); len(m) != 0 {
		t.Fatalf("nothing named: %+v", m)
	}
}

type env struct {
	t        *testing.T
	d        *testdb.DB
	ctx      context.Context
	hh       int64
	dad, mom int64
	bankReg  int64
	bankAcc  int64
	cardReg  int64
	now      time.Time
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) tx(f func(tx pgx.Tx) error) {
	e.t.Helper()
	e.must(db.InTx(e.ctx, e.d.Sys, f))
}

func (e *env) count(q string, args ...any) (n int) {
	e.t.Helper()
	e.must(e.d.Sys.QueryRow(e.ctx, q, args...).Scan(&n))
	return
}

func strp(s string) *string { return &s }

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background(), now: time.Date(2026, 12, 8, 9, 0, 0, 0, plan.IST)}
	e.tx(func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Mom', 'member') RETURNING id`, e.hh).Scan(&e.mom)
	})
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: strp("2210")})
		if err != nil {
			return err
		}
		e.bankReg = a.ID
		if err := tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&e.bankAcc); err != nil {
			return err
		}
		c, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "card", Institution: "Synthetic Card", Last4: strp("4321")})
		e.cardReg = c.ID
		return err
	}))
	// ₹50,000 stated by the bank on 5 Dec.
	e.tx(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `INSERT INTO balance_assertion (household_id, account_id, as_of, balance_paise, source)
			VALUES ($1, $2, '2026-12-05', 5000000, 'alert')`, e.hh, e.bankAcc)
		return err
	})
	return e
}

func (e *env) credit(n int, on string, paise int64, who, key string) {
	e.tx(func(tx pgx.Tx) error {
		var ev int64
		ref := fmt.Sprintf("cr-%d", n)
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', $3, $4::date, 'AX-SYNBNK', 'credited', $3) RETURNING id`, e.hh, e.dad, ref, on).Scan(&ev); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, counterparty, merchant_key, confidence, registry_id) VALUES ($1, $2, $3, $4, $5::date, $6, 'credit', $7, $8, 0.9, $9)`,
			e.hh, e.dad, ev, ref, on, paise, who, key, e.bankReg)
		return err
	})
}

func (e *env) forecast(what *plan.WhatIf) plan.Forecast {
	e.t.Helper()
	var f plan.Forecast
	e.tx(func(tx pgx.Tx) (err error) { f, err = plan.Compute(e.ctx, tx, e.hh, e.dad, e.now, 30, what); return })
	return f
}

func TestForecastFromSources(t *testing.T) {
	e := setup(t)
	// Salary on the 1st for three months: expected again on 1 Jan.
	e.credit(1, "2026-10-01", 10000000, "ACME PAYROLL", "name:acme payroll")
	e.credit(2, "2026-11-01", 10000000, "ACME PAYROLL", "name:acme payroll")
	e.credit(3, "2026-12-01", 10200000, "ACME PAYROLL", "name:acme payroll")
	// A one-off credit never repeats.
	e.credit(4, "2026-11-20", 500000, "FRIEND", "vpa:friend@ok")
	e.tx(func(tx pgx.Tx) error {
		// Rent ₹30,000 due on the 10th, paid by Dad.
		if _, err := tx.Exec(e.ctx, `INSERT INTO household_bill (household_id, kind, name, payer_member_id, expected_paise, cadence, due_day,
			next_due_on, created_by_member_id) VALUES ($1, 'rent', 'Rent', $2, 3000000, 'monthly', 10, '2026-12-10', $2)`, e.hh, e.dad); err != nil {
			return err
		}
		// Mom's bill is not Dad's forecast.
		if _, err := tx.Exec(e.ctx, `INSERT INTO household_bill (household_id, kind, name, payer_member_id, expected_paise, cadence, due_day,
			next_due_on, created_by_member_id) VALUES ($1, 'gas', 'Gas', $2, 100000, 'monthly', 12, '2026-12-12', $2)`, e.hh, e.mom); err != nil {
			return err
		}
		// Card bill ₹25,000 due 18 Dec, ₹5,000 already paid towards it.
		var ob, entry int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO obligation (household_id, member_id, kind, expected_paise, due_by, counterparty, matcher, opened_by)
			VALUES ($1, $2, 'card_bill', 2500000, '2026-12-18', 'Synthetic Card', jsonb_build_object('registry_id', $3::bigint), 'system')
			RETURNING id`, e.hh, e.dad, e.cardReg).Scan(&ob); err != nil {
			return err
		}
		if err := tx.QueryRow(e.ctx, `INSERT INTO journal_entry (entry_date, narration, created_by, household_id) VALUES ('2026-12-06', 'card payment', 'system', $1)
			RETURNING id`, e.hh).Scan(&entry); err != nil {
			return err
		}
		var cardAcc int64
		if err := tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, e.cardReg).Scan(&cardAcc); err != nil {
			return err
		}
		if _, err := tx.Exec(e.ctx, `INSERT INTO posting (entry_id, account_id, amount_paise) VALUES ($1, $2, 500000), ($1, $3, -500000)`,
			entry, cardAcc, e.bankAcc); err != nil {
			return err
		}
		if _, err := tx.Exec(e.ctx, `INSERT INTO obligation_match (obligation_id, entry_id, matched_by) VALUES ($1, $2, 'auto')`, ob, entry); err != nil {
			return err
		}
		// Car insurance premium ₹18,000 yearly, in March: outside the 30 days.
		_, err := tx.Exec(e.ctx, `INSERT INTO family_deadline (household_id, kind, title, responsible_member_id, due_on, recurrence, amount_paise,
			created_by_member_id) VALUES ($1, 'vehicle_insurance', 'Car insurance', $2, '2027-03-12', 'yearly', 1800000, $2)`, e.hh, e.dad)
		return err
	})
	f := e.forecast(nil)
	// ₹50,000 stated, less the ₹5,000 card payment since = ₹45,000. Rent ₹30,000 on the 10th, card
	// ₹20,000 on the 18th: -₹5,000 on the 18th. Salary ₹1,00,000 on 1 Jan.
	if f.StartPaise != 4500000 {
		t.Fatalf("start %d", f.StartPaise)
	}
	if f.LowestPaise != -500000 || f.LowestOn != "2026-12-18" || f.ShortPaise != 500000 || f.ShortOn != "2026-12-18" {
		t.Fatalf("lowest: %+v", f)
	}
	if len(f.Items) != 3 || f.Items[2].Source != "income" || f.Items[2].On != "2027-01-01" || f.Items[2].AmountPaise != 10000000 {
		t.Fatalf("items: %+v", f.Items)
	}
	if f.EndPaise != 9500000 {
		t.Fatalf("end %d", f.EndPaise)
	}
	// Can I afford ₹10,000 on the 20th? It deepens the low point.
	w := e.forecast(&plan.WhatIf{AmountPaise: 1000000, On: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), Label: "Phone"})
	if !w.WhatIfIncluded || w.LowestPaise != -1500000 {
		t.Fatalf("what if: %+v", w)
	}

	// The daily run raises one shortfall card, once.
	var r plan.Result
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Short != 1 || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'forecast_short' AND status = 'open' AND member_id = $1`, e.dad) != 1 {
		t.Fatalf("short card: %+v", r)
	}
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Short != 0 {
		t.Fatalf("raised twice: %+v", r)
	}
	// "Rent is already paid": rent leaves the forecast, the shortfall goes and the card resolves.
	var a plan.Answer
	e.tx(func(tx pgx.Tx) (err error) {
		a, err = plan.ReplyForecast(e.ctx, tx, e.hh, e.dad, "rent is already paid", e.now)
		return
	})
	if !a.Filed || a.Forecast == nil || a.Forecast.ShortPaise != 0 {
		t.Fatalf("reply: %+v", a)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'forecast_short' AND status = 'open'`) != 0 {
		t.Fatal("card still open")
	}
	// Words that name nothing ask which one.
	e.tx(func(tx pgx.Tx) (err error) {
		a, err = plan.ReplyForecast(e.ctx, tx, e.hh, e.dad, "already paid", e.now)
		return
	})
	if a.Filed || a.Question == "" {
		t.Fatalf("vague: %+v", a)
	}
}

func TestFundsAndGoals(t *testing.T) {
	e := setup(t)
	var dl int64
	e.tx(func(tx pgx.Tx) error {
		// Car insurance ₹18,000 yearly on 12 Mar: a fund. A ₹900 one is too small; one due in 20 days is a bill.
		if err := tx.QueryRow(e.ctx, `INSERT INTO family_deadline (household_id, kind, title, responsible_member_id, due_on, recurrence, amount_paise,
			created_by_member_id) VALUES ($1, 'vehicle_insurance', 'Car insurance', $2, '2027-03-12', 'yearly', 1800000, $2) RETURNING id`,
			e.hh, e.dad).Scan(&dl); err != nil {
			return err
		}
		if _, err := tx.Exec(e.ctx, `INSERT INTO family_deadline (household_id, kind, title, responsible_member_id, due_on, recurrence, amount_paise,
			created_by_member_id) VALUES ($1, 'puc', 'PUC', $2, '2027-04-01', 'yearly', 90000, $2),
			($1, 'insurance_premium', 'Health insurance', $2, '2026-12-28', 'yearly', 3000000, $2)`, e.hh, e.dad); err != nil {
			return err
		}
		// A trip budget starting in February, with Dad and Mom: a shared savings goal.
		var ctxID int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO context (household_id, kind, name, starts_on, ends_on, status, budget_paise, created_by_member_id)
			VALUES ($1, 'trip', 'Goa trip', '2027-02-10', '2027-02-15', 'active', 6000000, $2) RETURNING id`, e.hh, e.mom).Scan(&ctxID); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO context_member (context_id, member_id) VALUES ($1, $2), ($1, $3)`, ctxID, e.dad, e.mom)
		return err
	})
	var r plan.Result
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Found != 2 || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'goal_found'`) != 2 {
		t.Fatalf("found: %+v", r)
	}
	var fund, trip int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM goal WHERE source_key = $1`, fmt.Sprintf("deadline:%d", dl)).Scan(&fund))
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM goal WHERE source = 'budget'`).Scan(&trip))
	dad := plan.Viewer{HouseholdID: e.hh, MemberID: e.dad}
	mom := plan.Viewer{HouseholdID: e.hh, MemberID: e.mom}
	// Mom can't see Dad's own fund; both see the shared trip.
	e.tx(func(tx pgx.Tx) error {
		if _, err := plan.Get(e.ctx, tx, mom, fund, e.now); err != plan.ErrNotFound {
			t.Fatalf("mom sees dad's fund: %v", err)
		}
		_, err := plan.Get(e.ctx, tx, dad, trip, e.now)
		return err
	})
	// Dad says yes in words, then sets aside ₹6,000; the fund shows ₹6,000 a month, all done this month.
	var a plan.Answer
	e.tx(func(tx pgx.Tx) (err error) { a, err = plan.ReplyGoal(e.ctx, tx, dad, fund, "yes", e.now); return })
	if !a.Filed || a.Goal.Status != "active" || a.Goal.MonthlyPaise != 450000 {
		t.Fatalf("accept: %+v", a.Goal)
	}
	e.tx(func(tx pgx.Tx) (err error) {
		a, err = plan.ReplyGoal(e.ctx, tx, dad, fund, "set aside 4,500", e.now)
		return
	})
	if a.Goal.SavedPaise != 450000 || a.Goal.DueThisMonthPaise != 0 || !a.Goal.OnTrack {
		t.Fatalf("set aside: %+v", a.Goal)
	}
	// Both put money into the trip; each one's share shows.
	e.tx(func(tx pgx.Tx) error {
		if _, err := plan.SetStatus(e.ctx, tx, mom, trip, "active", e.now); err != nil {
			return err
		}
		if _, err := plan.Contribute(e.ctx, tx, mom, trip, 2000000, nil, "", e.now); err != nil {
			return err
		}
		g, err := plan.Contribute(e.ctx, tx, dad, trip, 1000000, nil, "", e.now)
		if err != nil {
			return err
		}
		if g.SavedPaise != 3000000 || len(g.ByMember) != 2 {
			t.Fatalf("trip: %+v", g)
		}
		return nil
	})
	// The rest of the trip money arrives: reached, with one card.
	e.tx(func(tx pgx.Tx) error {
		_, err := plan.Contribute(e.ctx, tx, dad, trip, 3000000, nil, "", e.now)
		return err
	})
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Reached != 1 || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'goal_reached'`) != 1 {
		t.Fatalf("reached: %+v", r)
	}
	// The premium is paid in March: the deadline moves to next year and the fund starts a new cycle.
	e.tx(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE family_deadline SET due_on = '2028-03-12', amount_paise = 1900000 WHERE id = $1`, dl)
		return err
	})
	later := time.Date(2027, 3, 13, 9, 0, 0, 0, plan.IST)
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, later); return })
	if r.Moved != 1 {
		t.Fatalf("moved: %+v", r)
	}
	e.tx(func(tx pgx.Tx) error {
		g, err := plan.Get(e.ctx, tx, dad, fund, later)
		if err != nil {
			return err
		}
		if g.DueOn == nil || *g.DueOn != "2028-03-12" || g.TargetPaise != 1900000 || g.SavedPaise != 0 || g.CycleStart != "2027-03-13" {
			t.Fatalf("new cycle: %+v", g)
		}
		return nil
	})
	// Dismissed suggestions are never offered again.
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Found != 0 {
		t.Fatalf("found again: %+v", r)
	}
}

func TestCheckinAndTransfers(t *testing.T) {
	e := setup(t)
	dad := plan.Viewer{HouseholdID: e.hh, MemberID: e.dad}
	var savingsAcc int64
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "bank", Institution: "Synthetic Savings", Last4: strp("7777")})
		if err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&savingsAcc)
	}))
	created := e.now.AddDate(0, 0, -10)
	var g plan.Goal
	e.tx(func(tx pgx.Tx) (err error) {
		g, err = plan.Create(e.ctx, tx, dad, plan.Input{Name: strp("New laptop"), TargetPaise: ptr(int64(12000000)),
			DueOn: strp("2027-05-20"), AccountID: &savingsAcc}, created)
		return
	})
	e.tx(func(tx pgx.Tx) (err error) { g, err = plan.Get(e.ctx, tx, dad, g.ID, e.now); return })
	if g.Kind != "savings" || g.MonthsLeft != 6 || g.MonthlyPaise != 2000000 {
		t.Fatalf("created: %+v", g)
	}
	// ₹15,000 moved from the main account to the laptop account counts by itself.
	e.tx(func(tx pgx.Tx) error {
		var entry int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO journal_entry (entry_date, narration, created_by, household_id) VALUES ('2026-12-07', 'to savings', 'system', $1)
			RETURNING id`, e.hh).Scan(&entry); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO posting (entry_id, account_id, amount_paise) VALUES ($1, $2, 1500000), ($1, $3, -1500000)`,
			entry, savingsAcc, e.bankAcc)
		return err
	})
	var r plan.Result
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Linked != 1 || r.Checkins != 1 {
		t.Fatalf("run: %+v", r)
	}
	e.tx(func(tx pgx.Tx) (err error) { g, err = plan.Get(e.ctx, tx, dad, g.ID, e.now); return })
	if g.SavedPaise != 1500000 || g.DueThisMonthPaise != 500000 {
		t.Fatalf("after transfer: %+v", g)
	}
	// The card asks for the ₹5,000 still due; tapping it closes the card.
	var amt int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT (payload->>'amount_paise')::bigint FROM inbox_item WHERE kind = 'goal_checkin'`).Scan(&amt))
	if amt != 500000 {
		t.Fatalf("checkin amount %d", amt)
	}
	e.tx(func(tx pgx.Tx) error {
		_, err := plan.Contribute(e.ctx, tx, dad, g.ID, amt, nil, "", e.now)
		return err
	})
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'goal_checkin' AND status = 'open'`) != 0 {
		t.Fatal("checkin still open")
	}
	e.tx(func(tx pgx.Tx) (err error) { r, err = plan.Run(e.ctx, tx, e.hh, e.now); return })
	if r.Linked != 0 || r.Checkins != 0 {
		t.Fatalf("not idempotent: %+v", r)
	}
	// Set-asides still due show up in the forecast's free-to-spend figure.
	f := e.forecast(nil)
	if f.SetAsidePaise != 0 || f.FreePaise != f.LowestPaise {
		t.Fatalf("forecast set aside: %+v", f)
	}
}

func ptr[T any](v T) *T { return &v }
