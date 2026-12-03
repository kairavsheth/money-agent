package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// TestFamilyAPI checks who may see and change dictations, floats, bills and deadlines.
func TestFamilyAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var dadCode, momCode, kidCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		if dadCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad}); err != nil {
			return err
		}
		if momCode, err = household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Mom"}); err != nil {
			return err
		}
		kidCode, err = household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kid"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad, mom, kid := register(t, srv, dadCode), register(t, srv, momCode), register(t, srv, kidCode)
	_, out := mom.json("GET", "/members", nil)
	momID := out["me"].(float64)

	for _, path := range []string{"/dictation", "/floats", "/bills", "/deadlines"} {
		if st, _ := (&phone{t: t, srv: srv}).json("POST", path, map[string]any{}); st != 401 {
			t.Fatalf("unsigned %s: %d", path, st)
		}
	}

	// Dictation: only the speaker sees or confirms it.
	st, out := mom.json("POST", "/dictation", map[string]any{"client_id": "d1", "transcript": "remind me to pay the maid on 5 Jan"})
	if st != 200 || out["status"] != "done" || out["outcome"] != "reminder" {
		t.Fatalf("dictation: %d %v", st, out)
	}
	dict := fmt.Sprintf("/dictation/%.0f", out["id"].(float64))
	if st, out := mom.json("GET", dict, nil); st != 200 || out["outcome"] != "reminder" {
		t.Fatalf("mom reads: %d %v", st, out)
	}
	if st, _ := kid.json("GET", dict, nil); st != 404 {
		t.Fatalf("kid reads mom's dictation: %d", st)
	}
	if st, _ := kid.json("POST", dict+"/confirm", map[string]any{"reject": true}); st != 404 {
		t.Fatalf("kid confirms mom's dictation: %d", st)
	}
	if st, _ := mom.json("POST", dict+"/confirm", map[string]any{"reject": true}); st != 409 {
		t.Fatalf("confirming a done dictation: %d", st)
	}
	if st, _ := mom.json("POST", "/dictation", map[string]any{}); st != 400 {
		t.Fatalf("empty dictation: %d", st)
	}

	// Floats: the giver and holder only.
	st, out = dad.json("POST", "/floats", map[string]any{"holder_member_id": momID, "amount_paise": 500000})
	if st != 201 || out["left_paise"].(float64) != 500000 {
		t.Fatalf("float: %d %v", st, out)
	}
	fl := fmt.Sprintf("/floats/%.0f/close", out["id"].(float64))
	if st, out := dad.json("POST", "/floats", map[string]any{"holder_member_id": momID, "amount_paise": 100000}); st != 200 || out["amount_paise"].(float64) != 600000 {
		t.Fatalf("top-up: %d %v", st, out)
	}
	if st, out := kid.json("GET", "/floats", nil); st != 200 || len(out["floats"].([]any)) != 0 {
		t.Fatalf("kid sees floats: %d %v", st, out)
	}
	if st, out := mom.json("GET", "/floats", nil); st != 200 || len(out["floats"].([]any)) != 1 {
		t.Fatalf("mom's floats: %d %v", st, out)
	}
	if st, _ := kid.json("POST", fl, map[string]any{"action": "return"}); st != 404 {
		t.Fatalf("kid closes: %d", st)
	}
	if st, _ := mom.json("POST", fl, map[string]any{"action": "write_off"}); st != 400 {
		t.Fatalf("write-off without a note: %d", st)
	}
	if st, out := mom.json("POST", fl, map[string]any{"action": "return"}); st != 200 || out["status"] != "closed" {
		t.Fatalf("return: %d %v", st, out)
	}
	if st, _ := dad.json("POST", "/floats", map[string]any{"holder_member_id": momID, "amount_paise": -5}); st != 400 {
		t.Fatalf("negative float: %d", st)
	}

	// Bills: everyone sees them; only the creator, payer or admin changes them.
	st, out = mom.json("POST", "/bills", map[string]any{"kind": "electricity", "name": "Electricity", "due_day": 10, "expected_paise": 200000})
	if st != 201 {
		t.Fatalf("bill: %d %v", st, out)
	}
	bill := fmt.Sprintf("/bills/%.0f", out["id"].(float64))
	if st, out := kid.json("GET", "/bills", nil); st != 200 || len(out["bills"].([]any)) != 1 {
		t.Fatalf("kid's bills: %d %v", st, out)
	}
	if st, _ := kid.json("PUT", bill, map[string]any{"name": "Power"}); st != 403 {
		t.Fatalf("kid edits bill: %d", st)
	}
	if st, _ := kid.json("DELETE", bill, nil); st != 403 {
		t.Fatalf("kid deletes bill: %d", st)
	}
	if st, out := dad.json("PUT", bill, map[string]any{"name": "Power"}); st != 200 || out["name"] != "Power" {
		t.Fatalf("admin edits bill: %d %v", st, out)
	}
	if st, _ := mom.json("PUT", bill, map[string]any{"cadence": "weekly"}); st != 400 {
		t.Fatalf("bad cadence: %d", st)
	}
	if st, _ := mom.json("PUT", "/bills/999999", map[string]any{"name": "x"}); st != 404 {
		t.Fatalf("missing bill: %d", st)
	}
	if st, out := mom.json("DELETE", bill, nil); st != 200 || out["active"] != false {
		t.Fatalf("switch off: %d %v", st, out)
	}

	// Deadlines: the same rule.
	st, out = mom.json("POST", "/deadlines", map[string]any{"kind": "puc", "title": "Car PUC", "due_on": "2027-02-01", "recurrence": "half_yearly"})
	if st != 201 || out["responsible_member_id"].(float64) != momID {
		t.Fatalf("deadline: %d %v", st, out)
	}
	dl := fmt.Sprintf("/deadlines/%.0f", out["id"].(float64))
	if st, out := kid.json("GET", "/deadlines", nil); st != 200 || len(out["deadlines"].([]any)) != 1 {
		t.Fatalf("kid's deadlines: %d %v", st, out)
	}
	if st, _ := kid.json("PUT", dl, map[string]any{"title": "x"}); st != 403 {
		t.Fatalf("kid edits deadline: %d", st)
	}
	if st, _ := mom.json("POST", "/deadlines", map[string]any{"kind": "lottery", "title": "x", "due_on": "2027-02-01"}); st != 400 {
		t.Fatalf("bad kind: %d", st)
	}
	if st, out := mom.json("DELETE", dl, nil); st != 200 || out["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", st, out)
	}
}
