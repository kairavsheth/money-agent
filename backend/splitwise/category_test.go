package splitwise_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// splitFake serves one round of expenses, friends and groups at a time.
type splitFake struct {
	expenses []map[string]any
	groups   []map[string]any
	friends  []map[string]any
}

func (f *splitFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/get_expenses":
		json.NewEncoder(w).Encode(map[string]any{"expenses": f.expenses})
	case "/get_friends":
		json.NewEncoder(w).Encode(map[string]any{"friends": f.friends})
	case "/get_groups":
		json.NewEncoder(w).Encode(map[string]any{"groups": f.groups})
	case "/get_current_user":
		json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"id": me, "first_name": "Kairav"}})
	default:
		w.WriteHeader(404)
	}
}

// A Splitwise share someone else paid is filed under the member's category, counts there, and
// keeps that category when Splitwise sends a new version of the expense.
func TestSplitwiseCategory(t *testing.T) {
	cab := func(cost, share, updated string) map[string]any {
		return map[string]any{"id": 2, "group_id": 77, "description": "Cab", "cost": cost, "currency_code": "INR", "payment": false,
			"date": "2026-11-19T20:00:00Z", "updated_at": updated,
			"users":      []any{u(priya, "Priya", cost, share), u(me, "Kairav", "0.0", share)},
			"repayments": []any{rp(me, priya, share)}}
	}
	dinner := map[string]any{"id": 1, "description": "Dinner", "cost": "3000.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T15:00:00Z", "updated_at": "2026-11-20T10:00:00Z",
		"users":      []any{u(me, "Kairav", "3000.0", "1500.0"), u(priya, "Priya", "0.0", "1500.0")},
		"repayments": []any{rp(priya, me, "1500.0")}}
	fake := &splitFake{expenses: []map[string]any{cab("600.0", "300.0", "2026-11-20T10:00:00Z"), dinner},
		friends: []map[string]any{{"id": priya, "first_name": "Priya"}, {"id": rohan, "first_name": "Rohan", "last_name": "M"}},
		groups: []map[string]any{{"id": 0, "name": "Non-group expenses"},
			{"id": 77, "name": "Goa", "updated_at": "2026-11-20T10:00:00Z", "members": []any{map[string]any{"id": me, "first_name": "Kairav"}, map[string]any{"id": priya, "first_name": "Priya"}}}}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	api := &splitwise.Client{BaseURL: srv.URL, Token: "test-key"}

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
		return splitwise.Link(ctx, tx, hh, kairav, me, "SPLITWISE_TOKEN_KAIRAV")
	}))
	var conn splitwise.Connection
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		conn, err = splitwise.GetConnection(ctx, tx, kairav)
		return
	}))
	sync := func() {
		t.Helper()
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
			_, err := splitwise.Sync(ctx, tx, conn, api, time.Now())
			return err
		}))
	}
	balances := func() map[string]int64 {
		t.Helper()
		var b map[string]int64
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
			b, err = ledger.Balances(ctx, tx, hh)
			return
		}))
		return b
	}
	linkEntry := func(expense int64) (link, entry int64) {
		t.Helper()
		must(d.Sys.QueryRow(ctx, `SELECT id, entry_id FROM splitwise_link WHERE splitwise_expense_id = $1`, expense).Scan(&link, &entry))
		return
	}
	sync()
	link, entry := linkEntry(2)
	var food int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if food, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Transport:Cabs", "expense", nil); err != nil {
			return err
		}
		// Found from any entry of the row.
		got, err := splitwise.EntryLink(ctx, tx, hh, entry)
		if err != nil || got != link {
			t.Fatalf("EntryLink = %d, %v; want %d", got, err, link)
		}
		moved, err := splitwise.SetCategory(ctx, tx, hh, link, food)
		if err != nil || moved == nil {
			t.Fatalf("SetCategory: %v %v", moved, err)
		}
		// Again: nothing more to move.
		again, err := splitwise.SetCategory(ctx, tx, hh, link, food)
		if err != nil || again != nil {
			t.Fatalf("SetCategory again: %v %v", again, err)
		}
		return nil
	}))
	if b := balances(); b["Expenses:Transport:Cabs"] != 30000 || b["Expenses:Splitwise:Uncategorized"] != -150000 {
		t.Fatalf("after filing: %v", b)
	}
	// The dinner was paid by the member: its category is on the bank payment.
	dlink, _ := linkEntry(1)
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		if _, err := splitwise.SetCategory(ctx, tx, hh, dlink, food); !errors.Is(err, splitwise.ErrYouPaid) {
			t.Fatalf("member paid: %v", err)
		}
		return nil
	}))

	// A comment on the old version follows the expense to the new one.
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO txn_comment (household_id, entry_id, member_id, body) VALUES ($1, $2, $3, 'auto to Baga')`, hh, entry, kairav)
		return err
	}))
	// Splitwise sends a new version: the share grows to 400 and stays under Cabs.
	fake.expenses = []map[string]any{cab("800.0", "400.0", "2026-11-25T10:00:00Z")}
	sync()
	if b := balances(); b["Expenses:Transport:Cabs"] != 40000 || b["Expenses:Splitwise:Uncategorized"] != -150000 {
		t.Fatalf("after new version: %v", b)
	}
	_, entry2 := linkEntry(2)
	var onNew int
	must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM txn_comment WHERE entry_id = $1`, entry2).Scan(&onNew))
	if entry2 == entry || onNew != 1 {
		t.Fatalf("comment on new version: entry %d→%d, %d comments", entry, entry2, onNew)
	}

	// Groups and friends for the split question.
	n, err := splitwise.RefreshContacts(ctx, d.Sys, conn, api, time.Now())
	if err != nil || n != 3 {
		t.Fatalf("RefreshContacts = %d, %v", n, err)
	}
	if n, _ := splitwise.RefreshContacts(ctx, d.Sys, conn, api, time.Now()); n != 0 {
		t.Fatalf("refreshed again too soon: %d", n)
	}
	list, err := splitwise.Contacts(ctx, d.Sys, kairav)
	if err != nil || len(list) != 3 || list[0].Kind != "group" || list[0].Name != "Goa" || len(list[0].People) != 1 ||
		list[0].People[0] != "Priya" || list[1].Name != "Priya" || list[2].Name != "Rohan M" {
		t.Fatalf("contacts: %+v %v", list, err)
	}
}
