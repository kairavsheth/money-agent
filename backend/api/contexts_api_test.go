package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestContextsAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var codes [4]string
	var hh int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var dad int64
		var err error
		if hh, dad, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if codes[0], err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad}); err != nil {
			return err
		}
		for i, n := range []string{"Kairav", "Priya"} {
			if codes[i+1], err = household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: n}); err != nil {
				return err
			}
		}
		other, oadmin, err := household.Create(ctx, tx, "Neighbours", "Stranger")
		if err != nil {
			return err
		}
		codes[3], err = household.CreateInvite(ctx, tx, other, nil, household.InviteRequest{MemberID: &oadmin})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := &api.Server{Sys: d.Sys, App: d.App}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	dad, kairav, priya, stranger := register(t, srv, codes[0]), register(t, srv, codes[1]), register(t, srv, codes[2]), register(t, srv, codes[3])

	st, c := kairav.json("POST", "/contexts", map[string]any{"name": "Goa trip", "starts_on": "2026-12-12", "ends_on": "2026-12-17",
		"budget_paise": 2000000, "places": []string{"Goa"}, "reimbursable": true, "reimbursed_by": "Campus Club"})
	if st != 201 || c["status"] != "active" || !strings.HasPrefix(c["summary"].(string), "0% spent") {
		t.Fatalf("create: %d %v", st, c)
	}
	id := int64(c["id"].(float64))
	path := fmt.Sprintf("/contexts/%d", id)
	if st, out := kairav.json("POST", "/contexts", map[string]any{"name": "x", "member_ids": []int64{999}}); st != 400 {
		t.Errorf("foreign member: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/contexts", map[string]any{"name": "x", "starts_on": "2026-12-12", "ends_on": "2026-12-01"}); st != 400 {
		t.Errorf("backwards dates: %d %v", st, out)
	}

	// Household members see it; another household doesn't.
	if st, out := priya.json("GET", path, nil); st != 200 || out["name"] != "Goa trip" {
		t.Errorf("priya get: %d %v", st, out)
	}
	if st, _ := stranger.json("GET", path, nil); st != 404 {
		t.Errorf("stranger get: %d", st)
	}
	if st, out := stranger.json("GET", "/contexts", nil); st != 200 || len(out["contexts"].([]any)) != 0 {
		t.Errorf("stranger list: %d %v", st, out)
	}
	// Only its members (or the admin) change it.
	if st, _ := priya.json("PATCH", path, map[string]any{"budget_paise": 1}); st != 403 {
		t.Errorf("priya patch: %d", st)
	}
	if st, _ := stranger.json("POST", path+"/close", nil); st != 404 {
		t.Errorf("stranger close: %d", st)
	}
	if st, out := kairav.json("PATCH", path, map[string]any{"budget_paise": 1000000, "ends_on": "2026-12-18"}); st != 200 ||
		out["budget_paise"].(float64) != 1000000 || out["ends_on"] != "2026-12-18" {
		t.Errorf("patch: %d %v", st, out)
	}
	if st, _ := kairav.json("PATCH", path, map[string]any{"bogus": 1}); st != 400 {
		t.Errorf("unknown field: %d", st)
	}

	// Tagging: only entries the member may see.
	var mine, hers int64
	_, acct := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"})
	_, acct2 := priya.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "3301"})
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		uncat, err := ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedExpense)
		if err != nil {
			return err
		}
		for _, x := range []struct {
			reg float64
			out *int64
		}{{acct["id"].(float64), &mine}, {acct2["id"].(float64), &hers}} {
			var a int64
			if err := tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, int64(x.reg)).Scan(&a); err != nil {
				return err
			}
			if *x.out, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: mustDate("2026-12-13"), Narration: "UPI CAFE",
				CreatedBy: "system", Postings: []ledger.Posting{{AccountID: a, Paise: -850000}, {AccountID: uncat, Paise: 850000}}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st, _ := kairav.json("POST", path+"/tag", map[string]any{"entry_ids": []int64{hers}}); st != 404 {
		t.Errorf("tagging an entry he can't see: %d", st)
	}
	st, out := kairav.json("POST", path+"/tag", map[string]any{"entry_ids": []int64{mine}})
	if st != 200 || out["spent_paise"].(float64) != 850000 || out["pct_spent"].(float64) != 85 || len(out["entries"].([]any)) != 1 {
		t.Errorf("tag: %d %v", st, out)
	}
	// Priya can see the trip but not Kairav's private spending on it.
	if _, out := priya.json("GET", path, nil); out["spent_paise"].(float64) != 0 {
		t.Errorf("priya sees %v", out["spent_paise"])
	}
	if st, out := kairav.json("DELETE", path+"/tag", map[string]any{"entry_ids": []int64{mine}}); st != 200 || out["spent_paise"].(float64) != 0 {
		t.Errorf("untag: %d %v", st, out)
	}
	kairav.json("POST", path+"/tag", map[string]any{"entry_ids": []int64{mine}})

	// Confirming an active context is a conflict; the admin may close it, which opens the reimbursement.
	if st, _ := kairav.json("POST", path+"/confirm", nil); st != 409 {
		t.Errorf("confirm active: %d", st)
	}
	st, out = dad.json("POST", path+"/close", nil)
	if st != 200 || out["reimbursement_obligation_id"] == nil || out["context"].(map[string]any)["status"] != "closed" {
		t.Errorf("close: %d %v", st, out)
	}
	if st, out := kairav.json("GET", "/contexts?status=closed", nil); st != 200 || len(out["contexts"].([]any)) != 1 {
		t.Errorf("list closed: %d %v", st, out)
	}
	if st, _ := kairav.json("GET", "/contexts?status=bogus", nil); st != 400 {
		t.Errorf("bad status: %d", st)
	}
	if st, out := kairav.json("GET", "/bookings", nil); st != 200 || len(out["bookings"].([]any)) != 0 {
		t.Errorf("bookings: %d %v", st, out)
	}
}

func mustDate(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}
