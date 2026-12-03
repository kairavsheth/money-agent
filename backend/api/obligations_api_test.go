package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestObligationsAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var dad int64
		var err error
		if hh, dad, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad}); err != nil {
			return err
		}
		memberCode, err = household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	st, acct := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"})
	if st != 201 {
		t.Fatalf("account: %d %v", st, acct)
	}
	reg := int64(acct["id"].(float64))

	if st, _ := (&phone{t: t, srv: srv}).json("GET", "/obligations", nil); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}
	if st, out := kairav.json("POST", "/obligations", map[string]any{"kind": "subscription", "counterparty": "X"}); st != 400 {
		t.Fatalf("bad kind: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/obligations", map[string]any{"kind": "refund", "counterparty": "X", "due_by": "9/11/2026"}); st != 400 {
		t.Fatalf("bad date: %d %v", st, out)
	}
	if st, out := dad.json("POST", "/obligations", map[string]any{"kind": "refund", "counterparty": "X", "registry_id": reg}); st != 400 {
		t.Fatalf("someone else's private account: %d %v", st, out)
	}
	body := map[string]any{"kind": "refund", "counterparty": "Acme Stores", "expected_paise": 50000,
		"due_from": "2026-11-02", "due_by": "2026-11-09", "registry_id": reg, "client_ref": "r1"}
	st, out := kairav.json("POST", "/obligations", body)
	if st != 201 || out["new"] != true {
		t.Fatalf("open: %d %v", st, out)
	}
	id := int64(out["id"].(float64))
	if st, out := kairav.json("POST", "/obligations", body); st != 200 || int64(out["id"].(float64)) != id {
		t.Fatalf("retry: %d %v", st, out)
	}

	st, out = kairav.json("GET", "/obligations?kind=refund", nil)
	list := out["obligations"].([]any)
	if st != 200 || len(list) != 1 {
		t.Fatalf("list: %d %v", st, out)
	}
	o := list[0].(map[string]any)
	if o["status"] != "open" || o["due_by"] != "2026-11-09" || o["opened_by"] != "user" ||
		o["matcher"].(map[string]any)["direction"] != "credit" {
		t.Fatalf("listed: %v", o)
	}
	// Kairav's obligation is his: Dad (the admin) neither sees it nor settles it.
	if _, out := dad.json("GET", "/obligations", nil); len(out["obligations"].([]any)) != 0 {
		t.Fatalf("dad sees: %v", out)
	}

	// A credit on Kairav's account to settle it by hand.
	var entry int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var acc int64
		if err := tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg).Scan(&acc); err != nil {
			return err
		}
		inc, err := ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedIncome)
		if err != nil {
			return err
		}
		entry, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC),
			Narration: "NEFT CR", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: 50000}, {AccountID: inc, Paise: -50000}}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/obligations/%d/close", id)
	if st, out := dad.json("POST", path, map[string]any{"entry_id": entry}); st != 404 {
		t.Fatalf("dad closing: %d %v", st, out)
	}
	if st, out := kairav.json("POST", path, map[string]any{"entry_id": entry + 1000}); st != 404 {
		t.Fatalf("unknown entry: %d %v", st, out)
	}
	if st, out := kairav.json("POST", path, map[string]any{"entry_id": entry}); st != 200 {
		t.Fatalf("close: %d %v", st, out)
	}
	if st, out := kairav.json("POST", path, map[string]any{"entry_id": entry}); st != 409 {
		t.Fatalf("close twice: %d %v", st, out)
	}
	st, out = kairav.json("GET", "/obligations?status=closed", nil)
	o = out["obligations"].([]any)[0].(map[string]any)
	m := o["matches"].([]any)[0].(map[string]any)
	if st != 200 || o["status"] != "closed" || m["matched_by"] != "user" || int64(m["entry_id"].(float64)) != entry {
		t.Fatalf("closed: %d %v", st, o)
	}

	// Cancel.
	st, out = kairav.json("POST", "/obligations", map[string]any{"kind": "reimbursement", "title": "Club trip fuel", "expected_paise": 250000})
	if st != 201 {
		t.Fatalf("reimbursement: %d %v", st, out)
	}
	rid := int64(out["id"].(float64))
	if st, _ := dad.json("POST", fmt.Sprintf("/obligations/%d/cancel", rid), nil); st != 404 {
		t.Fatalf("dad cancelling: %d", st)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/obligations/%d/cancel", rid), nil); st != 200 || out["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", st, out)
	}
	if st, _ := kairav.json("POST", fmt.Sprintf("/obligations/%d/cancel", rid), nil); st != 409 {
		t.Fatalf("cancel twice: %d", st)
	}
	if _, out := kairav.json("GET", "/obligations", nil); len(out["obligations"].([]any)) != 0 {
		t.Fatalf("open list: %v", out)
	}
}
