package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/router"
)

// people_ledger reads only the member's own loans (and household gifts); record_gift is undoable;
// note_loan only posts a card, nothing is booked.
func TestIntegrationPeopleTools(t *testing.T) {
	e := setup(t)
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		if _, err := people.RecordLoan(e.ctx, tx, e.hh, e.priya, people.LoanInput{Person: "Secret Friend", Kind: "lent",
			AmountPaise: 900000, How: "earlier", On: "2026-11-01"}, "member", e.now); err != nil {
			return err
		}
		_, err := people.RecordLoan(e.ctx, tx, e.hh, e.kairav, people.LoanInput{Person: "Ravi Kumar", Kind: "lent",
			AmountPaise: 250000, How: "cash", On: "2026-12-01"}, "member", e.now)
		return err
	}))
	out := map[string]string{}
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out["ledger"] = call("people_ledger", `{}`)
		out["gift"] = call("record_gift", `{"person": "Neha Mehta", "direction": "received", "amount_rupees": 5100, "occasion": "wedding", "household": true}`)
		out["loan"] = call("note_loan", `{"person": "Amit", "kind": "borrowed", "amount_rupees": 3000, "how": "cash"}`)
		out["one"] = call("people_ledger", `{"person": "neha"}`)
		return `{"answer":"Ravi owes you ₹2,500.","entry_ids":[],"follow_ups":[]}`
	}
	if _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "who owes me?"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out["ledger"], "Ravi Kumar") || !strings.Contains(out["ledger"], "₹2,500") || strings.Contains(out["ledger"], "Secret") {
		t.Fatalf("ledger: %s", out["ledger"])
	}
	if !strings.Contains(out["one"], "Neha Mehta") || strings.Contains(out["one"], "Ravi") {
		t.Fatalf("one person: %s", out["one"])
	}
	if !strings.Contains(out["loan"], "card posted") {
		t.Fatalf("note_loan: %s", out["loan"])
	}
	if n := e.count(`SELECT count(*) FROM person_money WHERE person = 'Amit'`); n != 0 {
		t.Fatalf("note_loan booked %d rows", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'loan_confirm' AND status = 'open'`); n != 1 {
		t.Fatalf("loan_confirm cards: %d", n)
	}
	var g struct {
		ActionID int64 `json:"action_id"`
	}
	if err := json.Unmarshal([]byte(out["gift"]), &g); err != nil || g.ActionID == 0 {
		t.Fatalf("gift: %s", out["gift"])
	}
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, g.ActionID); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM person_money WHERE person = 'Neha Mehta'`); n != 0 {
		t.Fatalf("gift not undone: %d", n)
	}
}
