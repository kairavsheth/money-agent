package ledger_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// One payment missing before a statement's first day leaves every daily balance after it off by the
// same amount: that is one card, not one per day. A second gap later is a second card.
func TestGapsOpenOneCardPerChange(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var hh int64
		if err := tx.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Test') RETURNING id`).Scan(&hh); err != nil {
			return err
		}
		bank, err := ledger.EnsureAccount(ctx, tx, hh, "Assets:Bank:B", "asset", nil)
		if err != nil {
			return err
		}
		food, err := ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food", "expense", nil)
		if err != nil {
			return err
		}
		day := func(n int) time.Time { return time.Date(2026, 6, n, 0, 0, 0, 0, time.UTC) }
		post := func(n int, p int64) {
			if _, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day(n), Narration: "x", CreatedBy: "system",
				Postings: []ledger.Posting{{AccountID: bank, Paise: p}, {AccountID: food, Paise: -p}}}); err != nil {
				t.Fatal(err)
			}
		}
		assert := func(n int, bal int64) {
			if _, err := tx.Exec(ctx, `INSERT INTO balance_assertion (household_id, account_id, as_of, balance_paise, source)
				VALUES ($1, $2, $3, $4, 'statement')`, hh, bank, day(n), bal); err != nil {
				t.Fatal(err)
			}
		}
		// Opening ₹1,000 never recorded; spends of ₹100 on days 2, 3 and 4; ₹50 missing on day 4.
		post(2, -10000)
		post(3, -10000)
		post(4, -10000)
		assert(1, 100000)
		assert(2, 90000)
		assert(3, 80000)
		assert(4, 65000)
		assert(5, 65000)
		gaps, err := ledger.CheckAssertions(ctx, tx, hh)
		if err != nil {
			return err
		}
		if len(gaps) != 2 || gaps[0].Diff() != 100000 || gaps[1].Diff() != -5000 || gaps[1].Since == nil {
			t.Fatalf("gaps: %+v", gaps)
		}
		var open int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'missing_transaction' AND status = 'open'`).Scan(&open); err != nil {
			return err
		}
		if open != 2 {
			t.Fatalf("%d cards open", open)
		}
		// The missing ₹50 turns up: its card steps down, the opening one stays.
		post(4, -5000)
		if _, err := ledger.CheckAssertions(ctx, tx, hh); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'missing_transaction' AND status = 'open'`).Scan(&open); err != nil {
			return err
		}
		if open != 1 {
			t.Fatalf("%d cards open after the payment was found", open)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A payment the books date two days off the statement opens a gap that closes again: no card.
func TestTimingDifferenceOpensNoCard(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var hh int64
		if err := tx.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Test') RETURNING id`).Scan(&hh); err != nil {
			return err
		}
		bank, err := ledger.EnsureAccount(ctx, tx, hh, "Assets:Bank:B", "asset", nil)
		if err != nil {
			return err
		}
		inc, err := ledger.EnsureAccount(ctx, tx, hh, "Income:Pocket", "income", nil)
		if err != nil {
			return err
		}
		day := func(n int) time.Time { return time.Date(2026, 11, n, 0, 0, 0, 0, time.UTC) }
		post := func(n int, p int64) {
			if _, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day(n), Narration: "x", CreatedBy: "system",
				Postings: []ledger.Posting{{AccountID: bank, Paise: p}, {AccountID: inc, Paise: -p}}}); err != nil {
				t.Fatal(err)
			}
		}
		assert := func(n int, bal int64) {
			if _, err := tx.Exec(ctx, `INSERT INTO balance_assertion (household_id, account_id, as_of, balance_paise, source)
				VALUES ($1, $2, $3, $4, 'statement')`, hh, bank, day(n), bal); err != nil {
				t.Fatal(err)
			}
		}
		// ₹6,000 came in on the 5th; the books have it on the 7th.
		post(1, 100000)
		post(7, 600000)
		assert(1, 100000)
		assert(5, 700000)
		assert(7, 700000)
		gaps, err := ledger.CheckAssertions(ctx, tx, hh)
		if err != nil {
			return err
		}
		if len(gaps) != 0 {
			t.Fatalf("gaps: %+v", gaps)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
