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

// A reversal lands on the original's date and raw event, and entry_lines then shows the
// transaction's money where it sits now: nothing once it is fully reversed, the current category
// after a move.
func TestReverseAndEntryLines(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var hh, raw int64
		if err := tx.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Test') RETURNING id`).Scan(&hh); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, source, source_ref, received_at, body_redacted, content_sha256)
			VALUES ($1, 'manual', 'r1', now(), 'x', 'r1') RETURNING id`, hh).Scan(&raw); err != nil {
			return err
		}
		acc := func(name, kind string) int64 {
			id, err := ledger.EnsureAccount(ctx, tx, hh, name, kind, nil)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		bank, food, dining := acc("Assets:Bank:B", "asset"), acc("Expenses:Food", "expense"), acc("Expenses:Food:Dining", "expense")
		nov := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
		head, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: nov, Narration: "Dinner", RawEventID: &raw, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: bank, Paise: -300000}, {AccountID: food, Paise: 300000}}})
		if err != nil {
			return err
		}
		move, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: nov, Narration: "Categorised", RawEventID: &raw, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: food, Paise: -300000}, {AccountID: dining, Paise: 300000}}})
		if err != nil {
			return err
		}
		lines := func() map[int64]int64 {
			rows, err := tx.Query(ctx, `SELECT account_id, amount_paise FROM entry_lines($1)`, head)
			if err != nil {
				t.Fatal(err)
			}
			m := map[int64]int64{}
			var a, p int64
			if _, err := pgx.ForEachRow(rows, []any{&a, &p}, func() error { m[a] = p; return nil }); err != nil {
				t.Fatal(err)
			}
			return m
		}
		if l := lines(); len(l) != 2 || l[bank] != -300000 || l[dining] != 300000 {
			t.Fatalf("after the move: %v", l)
		}
		rev, err := ledger.Reverse(ctx, tx, hh, move, "Undo the move", "user")
		if err != nil {
			return err
		}
		var date time.Time
		var gotRaw *int64
		if err := tx.QueryRow(ctx, `SELECT entry_date, raw_event_id FROM journal_entry WHERE id = $1`, rev).Scan(&date, &gotRaw); err != nil {
			return err
		}
		if !date.Equal(nov) || gotRaw == nil || *gotRaw != raw {
			t.Fatalf("reversal dated %v raw %v", date, gotRaw)
		}
		if l := lines(); len(l) != 2 || l[food] != 300000 {
			t.Fatalf("after undoing the move: %v", l)
		}
		if _, err := ledger.Reverse(ctx, tx, hh, head, "Not ours", "user"); err != nil {
			return err
		}
		if l := lines(); len(l) != 0 {
			t.Fatalf("fully reversed: %v", l)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
