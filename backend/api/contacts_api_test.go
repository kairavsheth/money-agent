package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestContactsAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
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

	if st, _ := (&phone{t: t, srv: srv}).json("GET", "/contacts", nil); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}
	h := sha256.Sum256([]byte("+919800000001"))
	hash := hex.EncodeToString(h[:])

	// A raw phone number is refused.
	if st, out := kairav.json("POST", "/contacts", map[string]any{"contacts": []any{
		map[string]any{"name": "Priya", "phone_sha256": "+919800000001"}}}); st != 400 {
		t.Fatalf("raw number: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/contacts", map[string]any{"contacts": []any{
		map[string]any{"name": "Priya", "phone": "+919800000001"}}}); st != 400 {
		t.Fatalf("unknown field: %d %v", st, out)
	}
	st, out := kairav.json("POST", "/contacts", map[string]any{"contacts": []any{
		map[string]any{"name": "Priya Shah", "phone_sha256": hash, "vpas": []string{"priya.s@okhdfc"}, "splitwise_user_id": 200}}})
	if st != 200 {
		t.Fatalf("link: %d %v", st, out)
	}
	list := out["contacts"].([]any)
	c := list[0].(map[string]any)
	if len(list) != 1 || c["name"] != "Priya Shah" || c["splitwise_user_id"].(float64) != 200 {
		t.Fatalf("linked: %v", out)
	}
	v := c["vpas"].([]any)[0].(map[string]any)
	if v["vpa"] != "priya.s@okhdfc" || v["confirmed"] != true || v["learned_from"] != "manual" {
		t.Fatalf("vpa: %v", v)
	}

	st, out = kairav.json("GET", "/contacts", nil)
	if st != 200 || len(out["contacts"].([]any)) != 1 {
		t.Fatalf("list: %d %v", st, out)
	}
	// Contacts are per member.
	st, out = dad.json("GET", "/contacts", nil)
	if st != 200 || len(out["contacts"].([]any)) != 0 {
		t.Fatalf("dad's list: %d %v", st, out)
	}
}
