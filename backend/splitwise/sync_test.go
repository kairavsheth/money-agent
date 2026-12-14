package splitwise_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

const me, priya, rohan = 100, 200, 300

func u(id int64, first, paid, owed string) map[string]any {
	return map[string]any{"user_id": id, "user": map[string]any{"id": id, "first_name": first}, "paid_share": paid, "owed_share": owed}
}
func rp(from, to int64, amt string) map[string]any {
	return map[string]any{"from": from, "to": to, "amount": amt}
}

// fakeSplitwise serves synthetic data that changes between the two syncs.
type fakeSplitwise struct {
	round    int
	expenses [][]map[string]any
	friends  [][]map[string]any
}

func (f *fakeSplitwise) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-key" {
		w.WriteHeader(401)
		return
	}
	switch r.URL.Path {
	case "/get_expenses":
		json.NewEncoder(w).Encode(map[string]any{"expenses": f.expenses[f.round]})
	case "/get_friends":
		json.NewEncoder(w).Encode(map[string]any{"friends": f.friends[f.round]})
	case "/get_current_user":
		json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"id": me, "first_name": "Kairav"}})
	default:
		w.WriteHeader(404)
	}
}

func TestSync(t *testing.T) {
	testSync(t, func(t *testing.T, f *fakeSplitwise) splitwise.API {
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		return &splitwise.Client{BaseURL: srv.URL, Token: "test-key"}
	})
}

// testSync runs the same two syncs through any API implementation backed by the fake's data.
func testSync(t *testing.T, newAPI func(*testing.T, *fakeSplitwise) splitwise.API) {
	t1 := "2026-11-20T10:00:00Z"
	t2 := "2026-11-25T10:00:00Z"
	dinner := map[string]any{"id": 1, "description": "Dinner", "cost": "3000.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T15:00:00Z", "updated_at": t1,
		"users":      []any{u(me, "Kairav", "3000.0", "1000.0"), u(priya, "Priya", "0.0", "1000.0"), u(rohan, "Rohan", "0.0", "1000.0")},
		"repayments": []any{rp(priya, me, "1000.0"), rp(rohan, me, "1000.0")}}
	cab := map[string]any{"id": 2, "description": "Cab", "cost": "600.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T20:00:00Z", "updated_at": t1,
		"users":      []any{u(priya, "Priya", "600.0", "300.0"), u(me, "Kairav", "0.0", "300.0")},
		"repayments": []any{rp(me, priya, "300.0")}}
	settle := map[string]any{"id": 3, "description": "Payment", "cost": "1000.0", "currency_code": "INR", "payment": true,
		"date": "2026-11-20T09:00:00Z", "updated_at": t1,
		"users":      []any{u(rohan, "Rohan", "1000.0", "0.0"), u(me, "Kairav", "0.0", "1000.0")},
		"repayments": []any{rp(me, rohan, "1000.0")}}
	usd := map[string]any{"id": 4, "description": "Hostel", "cost": "40.0", "currency_code": "USD", "payment": false,
		"date": "2026-11-20T09:00:00Z", "updated_at": t1,
		"users":      []any{u(me, "Kairav", "40.0", "20.0"), u(priya, "Priya", "0.0", "20.0")},
		"repayments": []any{rp(priya, me, "20.0")}}
	dinner2 := map[string]any{}
	for k, v := range dinner {
		dinner2[k] = v
	}
	dinner2["cost"], dinner2["updated_at"] = "3600.0", t2
	dinner2["users"] = []any{u(me, "Kairav", "3600.0", "1200.0"), u(priya, "Priya", "0.0", "1200.0"), u(rohan, "Rohan", "0.0", "1200.0")}
	dinner2["repayments"] = []any{rp(priya, me, "1200.0"), rp(rohan, me, "1200.0")}
	cabDeleted := map[string]any{}
	for k, v := range cab {
		cabDeleted[k] = v
	}
	cabDeleted["updated_at"], cabDeleted["deleted_at"] = t2, t2
	fr := func(id int64, name, inr string) map[string]any {
		return map[string]any{"id": id, "first_name": name, "balance": []any{map[string]any{"currency_code": "INR", "amount": inr}}}
	}
	fake := &fakeSplitwise{
		expenses: [][]map[string]any{{dinner, cab, settle, usd}, {dinner2, cabDeleted}},
		friends:  [][]map[string]any{{fr(priya, "Priya", "700.0"), fr(rohan, "Rohan", "0.0")}, {fr(priya, "Priya", "1200.0"), fr(rohan, "Rohan", "250.0")}},
	}
	api := newAPI(t, fake)

	d := testdb.New(t)
	ctx := context.Background()
	var hh, kairav int64
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav")
		if err != nil {
			return err
		}
		user, err := api.CurrentUser(ctx)
		if err != nil {
			return err
		}
		return splitwise.Link(ctx, tx, hh, kairav, user.ID, "SPLITWISE_TOKEN_KAIRAV")
	}))
	var conn splitwise.Connection
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		conn, err = splitwise.GetConnection(ctx, tx, kairav)
		return
	}))

	sync := func() (res splitwise.SyncResult, mm []splitwise.Mismatch) {
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
			if res, err = splitwise.Sync(ctx, tx, conn, api, time.Now()); err != nil {
				return err
			}
			mm, err = splitwise.CheckBalances(ctx, tx, conn, api)
			return
		}))
		return
	}
	res, mm := sync()
	if res.Fetched != 4 || res.Posted != 3 || len(mm) != 0 {
		t.Fatalf("first sync: %+v mismatches %+v", res, mm)
	}
	// Running it again changes nothing.
	if res, _ = sync(); res.Posted != 0 || res.Skipped != 4 {
		t.Fatalf("re-sync: %+v", res)
	}
	var bals map[string]int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		bals, err = ledger.Balances(ctx, tx, hh)
		return
	}))
	if bals["Assets:Splitwise:Kairav:Priya-200"] != 70000 || bals["Assets:Splitwise:Kairav:Rohan-300"] != 0 ||
		bals["Expenses:Splitwise:Uncategorized"] != -170000 || bals["Assets:Clearing:Splitwise-Settlements"] != 100000 {
		t.Fatalf("balances after first sync: %v", bals)
	}

	fake.round = 1
	res, mm = sync()
	if res.Reversed != 2 || res.Posted != 1 {
		t.Fatalf("second sync: %+v", res)
	}
	// Rohan's Splitwise balance (250) disagrees with the ledger (200): one mismatch item.
	if len(mm) != 1 || mm[0].SplitwiseUserID != rohan || mm[0].Ledger != 20000 || mm[0].Splitwise != 25000 {
		t.Fatalf("mismatches: %+v", mm)
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		bals, err = ledger.Balances(ctx, tx, hh)
		return
	}))
	if bals["Assets:Splitwise:Kairav:Priya-200"] != 120000 {
		t.Fatalf("Priya after edit and delete: %v", bals)
	}
	var items int
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM inbox_item`).Scan(&items)
	}))
	if items != 2 { // USD expense + Rohan mismatch
		t.Fatalf("inbox items: %d", items)
	}
	// History: the edited dinner is one row (its new version) and the deleted cab is gone. Neither
	// the old versions nor their reversals show up as a spend and a "refund".
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		rows, err := home.Timeline(ctx, tx, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "", 0)
		if err != nil {
			return err
		}
		var got []string
		for _, r := range rows {
			got = append(got, fmt.Sprintf("%s %d", r.Narration, r.MySharePaise))
		}
		if len(got) != 2 || got[0] != "Splitwise settle-up: Payment 0" || got[1] != "Splitwise: Dinner 120000" {
			t.Fatalf("History after edit and delete: %q", got)
		}
		return nil
	}))
}
