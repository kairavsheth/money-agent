package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// A budgeted context that isn't a trip: kind, match terms and linked categories through the API.
func TestContextsAPIGeneric(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code, code2 string
	var repairs, foreign int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, admin, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		if code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &admin}); err != nil {
			return err
		}
		if repairs, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Home:Repairs", "expense", nil); err != nil {
			return err
		}
		other, oadmin, err := household.Create(ctx, tx, "Neighbours", "Stranger")
		if err != nil {
			return err
		}
		if code2, err = household.CreateInvite(ctx, tx, other, nil, household.InviteRequest{MemberID: &oadmin}); err != nil {
			return err
		}
		foreign, err = ledger.EnsureAccount(ctx, tx, other, "Expenses:Home:Repairs", "expense", nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := &api.Server{Sys: d.Sys, App: d.App}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	dad := register(t, srv, code)
	register(t, srv, code2)
	_, bank := dad.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"})
	var bankAcct int64
	if err := d.Sys.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, int64(bank["id"].(float64))).Scan(&bankAcct); err != nil {
		t.Fatal(err)
	}

	st, c := dad.json("POST", "/contexts", map[string]any{"name": "Kitchen renovation", "starts_on": "2026-10-01",
		"ends_on": "2026-12-31", "budget_paise": 20000000, "match_terms": []string{" tiles ", "Contractor", "TILES"},
		"category_account_ids": []int64{repairs}})
	if st != 201 || c["kind"] != "other" || len(c["match_terms"].([]any)) != 2 || c["match_terms"].([]any)[0] != "tiles" ||
		len(c["category_account_ids"].([]any)) != 1 || c["learned_terms"] == nil {
		t.Fatalf("create: %d %v", st, c)
	}
	path := fmt.Sprintf("/contexts/%d", int64(c["id"].(float64)))

	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("term%d", i)
	}
	for name, body := range map[string]map[string]any{
		"one-letter term":   {"match_terms": []string{"a"}},
		"long term":         {"match_terms": []string{strings.Repeat("t", 41)}},
		"21 terms":          {"match_terms": many},
		"other household's": {"category_account_ids": []int64{foreign}},
		"a bank account":    {"category_account_ids": []int64{bankAcct}},
		"unknown account":   {"category_account_ids": []int64{987654}},
		"unknown kind":      {"kind": "holiday"},
	} {
		if st, out := dad.json("PATCH", path, body); st != 400 {
			t.Errorf("patch with %s: %d %v", name, st, out)
		}
		body["name"] = "x"
		if st, out := dad.json("POST", "/contexts", body); st != 400 {
			t.Errorf("create with %s: %d %v", name, st, out)
		}
	}
	st, out := dad.json("PATCH", path, map[string]any{"kind": "project", "match_terms": []string{"plumber"}, "category_account_ids": []int64{}})
	if st != 200 || out["kind"] != "project" || len(out["match_terms"].([]any)) != 1 || len(out["category_account_ids"].([]any)) != 0 {
		t.Errorf("patch: %d %v", st, out)
	}
	if st, out := dad.json("GET", path, nil); st != 200 || out["match_terms"].([]any)[0] != "plumber" || out["learned_terms"] == nil {
		t.Errorf("get: %d %v", st, out)
	}
}
