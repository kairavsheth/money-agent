package splitwise_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// A group with "simplify group debts" on: Splitwise's balances with each friend no longer follow
// the expenses, but the member's net in the group does. No mismatch is reported, and the ledger's
// person balances follow Splitwise's.
func TestSimplifiedGroupDebts(t *testing.T) {
	const goa = 7
	ts := "2026-11-20T10:00:00Z"
	stay := map[string]any{"id": 11, "group_id": goa, "description": "Stay", "cost": "600.0", "currency_code": "INR",
		"date": ts, "updated_at": ts,
		"users":      []any{u(me, "Kairav", "600.0", "200.0"), u(priya, "Priya", "0.0", "200.0"), u(rohan, "Rohan", "0.0", "200.0")},
		"repayments": []any{rp(priya, me, "200.0"), rp(rohan, me, "200.0")}}
	scooter := map[string]any{"id": 12, "group_id": goa, "description": "Scooter", "cost": "900.0", "currency_code": "INR",
		"date": ts, "updated_at": ts,
		"users":      []any{u(priya, "Priya", "900.0", "300.0"), u(me, "Kairav", "0.0", "300.0"), u(rohan, "Rohan", "0.0", "300.0")},
		"repayments": []any{rp(me, priya, "300.0"), rp(rohan, priya, "300.0")}}
	bal := func(inr string) []any { return []any{map[string]any{"currency_code": "INR", "amount": inr}} }
	// Simplified: Rohan pays Priya 400 and Kairav 100; Kairav and Priya are square.
	myGroupBalance := "100.0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/get_current_user":
			json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"id": me, "first_name": "Kairav"}})
		case "/get_expenses":
			json.NewEncoder(w).Encode(map[string]any{"expenses": []any{stay, scooter}})
		case "/get_friends":
			json.NewEncoder(w).Encode(map[string]any{"friends": []any{
				map[string]any{"id": priya, "first_name": "Priya", "balance": bal("0.0"),
					"groups": []any{map[string]any{"group_id": goa, "balance": bal("0.0")}}},
				map[string]any{"id": rohan, "first_name": "Rohan", "balance": bal("100.0"),
					"groups": []any{map[string]any{"group_id": goa, "balance": bal("100.0")}}},
			}})
		case "/get_groups":
			json.NewEncoder(w).Encode(map[string]any{"groups": []any{
				map[string]any{"id": 0, "name": "Non-group expenses", "members": []any{}},
				map[string]any{"id": goa, "name": "Goa", "simplify_by_default": true, "members": []any{
					map[string]any{"id": me, "first_name": "Kairav", "balance": bal(myGroupBalance)},
					map[string]any{"id": priya, "first_name": "Priya", "balance": bal("400.0")},
					map[string]any{"id": rohan, "first_name": "Rohan", "balance": bal("-500.0")},
				}},
			}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	api := &splitwise.Client{BaseURL: srv.URL, Token: "k"}

	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, kairav int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		if err = splitwise.Link(ctx, tx, hh, kairav, me, "SPLITWISE_TOKEN_KAIRAV"); err != nil {
			return err
		}
		// A false alarm from before this check knew about simplified groups.
		_, err = inbox.Open(ctx, tx, inbox.Item{HouseholdID: hh, MemberID: &kairav, Kind: "splitwise_mismatch",
			DedupeKey: "sw-bal:old", Title: "Splitwise says Priya is 0, the ledger says -100"})
		return err
	}))
	var conn splitwise.Connection
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		conn, err = splitwise.GetConnection(ctx, tx, kairav)
		return
	}))
	run := func() (mm []splitwise.Mismatch) {
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
			if _, err = splitwise.Sync(ctx, tx, conn, api, time.Now()); err != nil {
				return err
			}
			mm, err = splitwise.CheckBalances(ctx, tx, conn, api)
			return
		}))
		return
	}
	balances := func() map[string]int64 {
		var b map[string]int64
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
			b, err = ledger.Balances(ctx, tx, hh)
			return
		}))
		return b
	}
	openMismatches := func() int {
		var n int
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'splitwise_mismatch' AND status = 'open'`).Scan(&n)
		}))
		return n
	}

	if mm := run(); len(mm) != 0 {
		t.Fatalf("simplified debts reported as mismatches: %+v", mm)
	}
	b := balances()
	if b["Assets:Splitwise:Kairav:Priya-200"] != 0 || b["Assets:Splitwise:Kairav:Rohan-300"] != 10000 ||
		b["Expenses:Splitwise:Uncategorized"] != -10000 {
		t.Fatalf("person balances should follow Splitwise: %v", b)
	}
	if n := openMismatches(); n != 0 {
		t.Fatalf("old false alarm still open: %d", n)
	}
	// Running again posts nothing more.
	var entries int
	count := func() int {
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM journal_entry WHERE narration = $1`, splitwise.SimplifiedNarration).Scan(&entries)
		}))
		return entries
	}
	if count() != 1 {
		t.Fatalf("simplification entries: %d", entries)
	}
	run()
	if count() != 1 {
		t.Fatalf("simplification entries after re-run: %d", entries)
	}

	// A real difference in the group's net is reported once, for the group, and moves nothing.
	myGroupBalance = "150.0"
	mm := run()
	if len(mm) != 1 || mm[0].GroupID != goa || mm[0].Name != "Goa" || mm[0].Splitwise != 15000 || mm[0].Ledger != 10000 {
		t.Fatalf("group mismatch: %+v", mm)
	}
	if count() != 1 || openMismatches() != 1 {
		t.Fatalf("after a real difference: entries %d, open items %d", entries, openMismatches())
	}
}
