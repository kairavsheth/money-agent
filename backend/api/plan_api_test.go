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

// Dad starts a shared goal; Mom puts money in, and each one's share shows. The forecast answers
// "can I afford it?" and a member never sees another's private goal.
func TestGoalsAndForecastAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, momCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		momCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Mom"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	mom := register(t, srv, momCode)
	if st, out := dad.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "1002"}); st != 201 {
		t.Fatalf("account: %d %v", st, out)
	}

	st, out := dad.json("POST", "/goals", map[string]any{"name": "Goa trip", "target_paise": 6000000, "due_on": "2099-02-10", "shared": true})
	if st != 201 {
		t.Fatalf("create: %d %v", st, out)
	}
	trip := int64(out["id"].(float64))
	st, out = dad.json("POST", "/goals", map[string]any{"name": "Watch", "target_paise": 1000000})
	if st != 201 {
		t.Fatalf("private: %d %v", st, out)
	}
	watch := int64(out["id"].(float64))
	if st, _ := mom.json("GET", fmt.Sprintf("/goals/%d", watch), nil); st != 404 {
		t.Fatalf("mom sees dad's private goal: %d", st)
	}
	if st, out := mom.json("POST", fmt.Sprintf("/goals/%d/contribute", trip), map[string]any{"amount_paise": 2000000}); st != 200 {
		t.Fatalf("mom adds: %d %v", st, out)
	}
	st, out = dad.json("POST", fmt.Sprintf("/goals/%d/reply", trip), map[string]any{"text": "put 5k"})
	if st != 200 || out["filed"] != true {
		t.Fatalf("dad says: %d %v", st, out)
	}
	g := out["goal"].(map[string]any)
	if g["saved_paise"].(float64) != 2500000 || len(g["by_member"].([]any)) != 2 {
		t.Fatalf("shares: %v", g)
	}
	if st, out := dad.json("POST", "/goals", map[string]any{"name": "", "target_paise": 5}); st != 400 {
		t.Fatalf("bad goal: %d %v", st, out)
	}

	st, out = dad.json("GET", "/forecast?spend_paise=4000000&label=Phone", nil)
	if st != 200 || out["what_if_included"] != true || out["lowest_paise"].(float64) != -4000000 || out["short_paise"].(float64) != 4000000 {
		t.Fatalf("forecast: %d %v", st, out)
	}
	if st, _ := dad.json("GET", "/forecast?spend_paise=abc", nil); st != 400 {
		t.Fatalf("bad spend: %d", st)
	}
	st, out = dad.json("POST", "/forecast/reply", map[string]any{"text": "hello"})
	if st != 200 || out["question"] == nil {
		t.Fatalf("reply: %d %v", st, out)
	}
}
