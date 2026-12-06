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
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestBackfillAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dadID, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		memberCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	if st, out := kairav.json("GET", "/backfill", nil); st != 200 || out["run"] != nil {
		t.Fatalf("no run yet: %d %v", st, out)
	}
	if st, _ := kairav.json("POST", "/backfill", map[string]any{"since": "yesterday"}); st != 400 {
		t.Fatalf("bad date: %d", st)
	}
	since := time.Now().AddDate(0, -6, 0).Format("2006-01-02")
	st, out := kairav.json("POST", "/backfill", map[string]any{"since": since})
	if st != 201 {
		t.Fatalf("start: %d %v", st, out)
	}
	run := out["run"].(map[string]any)
	if run["since"] != since || len(out["phones"].([]any)) != 2 {
		t.Fatalf("started: %v", out)
	}
	// Dad's phone sees the run and reports its SMS read-back.
	st, out = dad.json("GET", "/backfill", nil)
	id := int64(out["run"].(map[string]any)["id"].(float64))
	if st != 200 {
		t.Fatalf("dad status: %d", st)
	}
	if st, out := dad.json("POST", fmt.Sprintf("/backfill/%d/device", id), map[string]any{"scanned": 120, "captured": 9, "done": true}); st != 200 {
		t.Fatalf("report: %d %v", st, out)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/backfill/%d/device", id+99), map[string]any{"done": true}); st != 404 {
		t.Fatalf("unknown run: %d", st)
	}
	_, out = kairav.json("GET", "/backfill", nil)
	states := map[string]bool{}
	for _, p := range out["phones"].([]any) {
		states[p.(map[string]any)["state"].(string)] = true
	}
	if !states["done"] || !states["waiting"] || out["done"] != true {
		t.Fatalf("progress: %v", out)
	}
}
