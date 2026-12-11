package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// My details are write-only: the app sets and clears them, and only sees which are set.
func TestDetailsWriteOnly(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	var me int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		var hh int64
		hh, me, err = household.Create(ctx, tx, "Sheth", "Kairav")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &me})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{7}, 32)
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, SecretsKey: key}).Handler())
	defer srv.Close()
	p := register(t, srv, code)

	st, out := p.json("GET", "/me/details", nil)
	if st != 200 || out["configured"] != true || out["pan"].(map[string]any)["set"] != false {
		t.Fatalf("empty: %d %v", st, out)
	}
	st, out = p.json("PUT", "/me/details", map[string]any{"legal_name": " Kairav  N Sheth", "dob": "2001-02-03",
		"pan": "abcde1234f", "mobile": "+91 98765 43210"})
	if st != 200 {
		t.Fatalf("save: %d %v", st, out)
	}
	b, _ := json.Marshal(out)
	for _, secret := range []string{"Kairav", "2001", "ABCDE", "1234F", "98765"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("answer leaks %q: %s", secret, b)
		}
	}
	if out["pan"].(map[string]any)["hint"] != "••••4F" || out["mobile"].(map[string]any)["hint"] != "••••10" ||
		out["dob"].(map[string]any)["set"] != true {
		t.Fatalf("view: %v", out)
	}
	// An update changes only what is sent; clear removes a field.
	if st, out := p.json("PUT", "/me/details", map[string]any{"mobile": "9999900000", "clear": []string{"dob"}}); st != 200 {
		t.Fatalf("update: %d %v", st, out)
	}
	id, ok, err := secrets.Get(ctx, d.Sys, key, me)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if id != (secrets.Identity{LegalName: "Kairav N Sheth", PAN: "ABCDE1234F", Mobile: "9999900000"}) {
		t.Fatalf("stored: %+v", id)
	}
	if st, _ := p.json("PUT", "/me/details", map[string]any{"pan": "12345"}); st != 400 {
		t.Fatalf("bad PAN: %d", st)
	}
	if st, _ := p.json("PUT", "/me/details", map[string]any{"clear": []string{"password"}}); st != 400 {
		t.Fatalf("bad clear: %d", st)
	}
}
