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

func TestMedicalAndEmergencyAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App}).Handler())
	defer srv.Close()
	dad := register(t, srv, code)
	st, out := dad.json("POST", "/household/invite", map[string]any{"display_name": "Asha"})
	if st != 201 {
		t.Fatalf("invite: %d %v", st, out)
	}
	asha := register(t, srv, out["code"].(string))

	// Asha adds a claim she filed; Dad sees it and marks it approved: the reimbursement is owed.
	st, out = asha.json("POST", "/medical/claims", map[string]any{"claim_ref": "CL-2026-7781", "insurer": "Star Health",
		"patient": "Dad", "hospital": "City Hospital", "claimed_paise": 2500000, "treated_on": "2026-11-02"})
	if st != 201 || out["status"] != "filed" || out["claim_ref"] != "CL20267781" || out["owed_paise"] != float64(2500000) {
		t.Fatalf("add claim: %d %v", st, out)
	}
	id := int64(out["id"].(float64))
	st, out = dad.json("PATCH", fmt.Sprintf("/medical/claims/%d", id), map[string]any{"status": "approved", "approved_paise": 2300000})
	if st != 200 || out["status"] != "approved" || out["owed_paise"] != float64(2300000) {
		t.Fatalf("approve: %d %v", st, out)
	}
	st, out = dad.json("GET", "/medical/claims", nil)
	if st != 200 || len(out["claims"].([]any)) != 1 {
		t.Fatalf("list: %d %v", st, out)
	}
	if st, out = asha.json("POST", "/medical/claims", map[string]any{"claim_ref": "CL-2026-7781"}); st != 400 {
		t.Fatalf("duplicate: %d %v", st, out)
	}

	// The emergency list: anyone adds, anyone edits, and a full number keeps its last 4 digits only.
	st, out = asha.json("POST", "/emergency/items", map[string]any{"kind": "policy", "title": "Family floater", "institution": "Star Health",
		"ref_hint": "99887766", "nominee": "Asha", "kept_where": "Blue file, study"})
	if st != 201 || out["ref_hint"] != "7766" || out["nominee_status"] != "set" || out["updated_by"] != "Asha" {
		t.Fatalf("add item: %d %v", st, out)
	}
	item := int64(out["id"].(float64))
	if st, out = dad.json("PATCH", fmt.Sprintf("/emergency/items/%d", item), map[string]any{"contact": "Agent: Ramesh"}); st != 200 || out["contact"] != "Agent: Ramesh" {
		t.Fatalf("edit item: %d %v", st, out)
	}
	if st, out = dad.json("POST", "/emergency/items", map[string]any{"kind": "spaceship", "title": "x"}); st != 400 {
		t.Fatalf("bad kind: %d %v", st, out)
	}
	st, out = dad.json("GET", "/emergency", nil)
	if st != 200 || len(out["items"].([]any)) != 1 || len(out["members"].([]any)) != 2 {
		t.Fatalf("list emergency: %d %v", st, out)
	}
	if st, _ = asha.json("DELETE", fmt.Sprintf("/emergency/items/%d", item), nil); st != 200 {
		t.Fatalf("delete: %d", st)
	}
}
