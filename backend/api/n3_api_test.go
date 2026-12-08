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

const aisUpload = `Annual Information Statement (AIS)
Financial Year 2025-26  Assessment Year 2026-27
PAN ABCDE1234F
Part B2 Information relating to specified financial transaction (SFT)
1 SFT-015 Dividend income ITC LIMITED (AAACI5678D) 1 850.00
`

func TestIncomeAndAISAPI(t *testing.T) {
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

	st, out = dad.json("GET", "/invest/income?fy=2025-26", nil)
	if st != 200 || len(out["sips"].([]any)) != 0 || out["ais"].(map[string]any)["imported"] != false {
		t.Fatalf("empty income: %d %v", st, out)
	}
	ct, body := uploadForm(nil, "ais.txt", []byte(aisUpload))
	st, out = dad.do("POST", "/tax/ais", ct, body)
	if st != 201 || out["fy"] != "2025-26" || out["checks"].(map[string]any)["cards"].(float64) != 1 {
		t.Fatalf("ais upload: %d %v", st, out)
	}
	st, out = dad.json("GET", "/tax/ais?fy=2025-26", nil)
	checks := out["checks"].([]any)
	if st != 200 || len(checks) != 1 || out["open_mismatches"].(float64) != 1 {
		t.Fatalf("ais: %d %v", st, out)
	}
	id := int64(checks[0].(map[string]any)["id"].(float64))
	// Asha can't answer Dad's AIS.
	if st, _ := asha.json("POST", fmt.Sprintf("/tax/ais/checks/%d", id), map[string]any{"right": "ais"}); st != 404 {
		t.Fatalf("asha answered: %d", st)
	}
	if st, out := dad.json("POST", fmt.Sprintf("/tax/ais/checks/%d", id), map[string]any{"right": "maybe"}); st != 400 {
		t.Fatalf("bad answer: %d %v", st, out)
	}
	if st, out := dad.json("POST", fmt.Sprintf("/tax/ais/checks/%d", id), map[string]any{"right": "ours"}); st != 200 || out["done"] == nil {
		t.Fatalf("answer: %d %v", st, out)
	}
	// Asha sees none of it.
	st, out = asha.json("GET", "/tax/ais?fy=2025-26", nil)
	if st != 200 || out["imported"] != false {
		t.Fatalf("asha sees: %v", out)
	}
	if st, _ := dad.json("POST", "/invest/sips/999/stop", nil); st != 404 {
		t.Fatalf("unknown sip: %d", st)
	}
}
