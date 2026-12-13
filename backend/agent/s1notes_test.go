package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/router"
)

// note_payee adds a "note" edge for the payee and Undo takes it back out.
func TestIntegrationNotePayee(t *testing.T) {
	e := setup(t)
	entry := e.spend(e.kAcc, e.dining, 300_00, "2026-12-05", "UPI/BIGBASKET/1")
	var raw int64
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'gmail', 'bb-1', now(), 'HDFCBK', 'x', 'x') RETURNING id`, e.hh, e.kairav).Scan(&raw))
	_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
		direction, confidence, counterparty, merchant_key, entry_id, status) VALUES ($1, $2, $4, 'bb-1', '2026-12-05', 30000, 'debit', 0.9,
		'BIGBASKET', 'bigbasket', $3, 'auto_posted')`, e.hh, e.kairav, entry, raw)
	e.must(err)
	out := map[string]string{}
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out["bad"] = call("note_payee", `{"entry_id": `+itoa(entry)+`, "category": "Expenses:Nope", "why": "x"}`)
		out["ok"] = call("note_payee", `{"entry_id": `+itoa(entry)+`, "category": "Expenses:Food:Dining", "for": "family", "why": "member said so"}`)
		return `{"answer":"Noted.","entry_ids":[],"follow_ups":[]}`
	}
	if _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "bigbasket is always for the house"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out["bad"], "not a category") {
		t.Fatalf("bad category: %s", out["bad"])
	}
	if n := e.count(`SELECT count(*) FROM assoc WHERE src_id = 'bigbasket' AND rel = 'note' AND n > 0`); n != 2 {
		t.Fatalf("note edges: %d (%s)", n, out["ok"])
	}
	var g struct {
		ActionID int64 `json:"action_id"`
	}
	if err := json.Unmarshal([]byte(out["ok"]), &g); err != nil || g.ActionID == 0 {
		t.Fatalf("note: %s", out["ok"])
	}
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, g.ActionID); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM assoc WHERE src_id = 'bigbasket' AND rel = 'note'`); n != 0 {
		t.Fatalf("note not undone: %d", n)
	}
}
