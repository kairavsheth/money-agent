package api_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Without a model, Ask still answers the fixed questions (through dictation), and the agent's
// other endpoints answer sensibly.
func TestAskWithoutModel(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, code)

	st, out := dad.json("POST", "/ask", map[string]any{"question": "how much did I spend this month?"})
	if st != 200 || !strings.Contains(out["answer"].(string), "₹0 spent this month") {
		t.Fatalf("ask: %d %v", st, out)
	}
	if st, out := dad.json("POST", "/ask", map[string]any{"question": ""}); st != 400 {
		t.Fatalf("empty question: %d %v", st, out)
	}
	if st, out := dad.json("GET", "/agent/actions", nil); st != 200 || len(out["actions"].([]any)) != 0 {
		t.Fatalf("actions: %d %v", st, out)
	}
	if st, _ := dad.json("POST", "/agent/cards/999/reply", map[string]any{"text": "yes"}); st != 404 {
		t.Fatalf("reply to a missing card: %d", st)
	}
	if st, _ := dad.json("POST", "/agent/actions/999/undo", nil); st != 404 {
		t.Fatalf("undo a missing action: %d", st)
	}
}
