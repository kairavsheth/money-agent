package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/splitwise/composiotest"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestSplitwiseLinkAPI(t *testing.T) {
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
	fake := composiotest.New(t)
	link := &splitwise.Linker{Sys: d.Sys, Composio: &splitwise.Composio{BaseURL: fake.URL, APIKey: composiotest.Key, AuthConfigID: "ac_splitwise"}}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, SplitwiseLink: link}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	if st, _ := (&phone{t: t, srv: srv}).json("POST", "/splitwise/link", nil); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}
	if st, out := kairav.json("GET", "/splitwise/link", nil); st != 200 || out["status"] != "none" {
		t.Fatalf("before: %d %v", st, out)
	}
	st, out := kairav.json("POST", "/splitwise/link", nil)
	if st != 201 || !strings.HasPrefix(out["url"].(string), "https://connect.composio.example/") || out["linking"] != true {
		t.Fatalf("start: %d %v", st, out)
	}
	if st, out = kairav.json("GET", "/splitwise/link", nil); st != 200 || out["status"] != "pending" || out["linking"] != true {
		t.Fatalf("waiting: %d %v", st, out)
	}
	// Kairav allows access in the browser; Composio sends the browser to the callback page.
	fake.Allow("ca_1", func(tool string, _ map[string]any) (any, error) {
		return map[string]any{"user": map[string]any{"id": 100, "first_name": "Kairav"}}, nil
	})
	resp, err := http.Get(srv.URL + "/splitwise/linked?status=success&connected_account_id=ca_1")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "Splitwise is linked") {
		t.Fatalf("callback: %d %s", resp.StatusCode, page)
	}
	if st, out = kairav.json("GET", "/splitwise/link", nil); st != 200 || out["status"] != "active" || out["splitwise_user"] != "Kairav" ||
		out["splitwise_user_id"].(float64) != 100 || out["linking"] != false {
		t.Fatalf("linked: %d %v", st, out)
	}
	// Each member sees only their own link.
	if st, out = dad.json("GET", "/splitwise/link", nil); st != 200 || out["status"] != "none" {
		t.Fatalf("dad: %d %v", st, out)
	}
	if st, out = dad.json("DELETE", "/splitwise/link", nil); st != 404 {
		t.Fatalf("dad unlink: %d %v", st, out)
	}
	if st, out = kairav.json("DELETE", "/splitwise/link", nil); st != 200 || out["status"] != "revoked" || !fake.Account("ca_1").Deleted {
		t.Fatalf("unlink: %d %v", st, out)
	}

	// Not configured: 503.
	srv2 := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv2.Close()
	kairav.srv = srv2
	if st, out = kairav.json("POST", "/splitwise/link", nil); st != 503 {
		t.Fatalf("not configured: %d %v", st, out)
	}
}
