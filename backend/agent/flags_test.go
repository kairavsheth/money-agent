package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/router"
)

func (e *env) card(key string) (id int64, title string, opts []string) {
	e.t.Helper()
	var payload []byte
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id, title, payload FROM inbox_item WHERE dedupe_key = $1`,
		"agent:"+itoa(e.kairav)+":"+key).Scan(&id, &title, &payload))
	var p struct {
		Options []string `json:"options"`
	}
	e.must(json.Unmarshal(payload, &p))
	return id, title, p.Options
}

func TestIntegrationFlagCardsWithoutModel(t *testing.T) {
	e := setup(t)
	// Chai Point is usually ₹200; today ₹1,200.
	for _, d := range []string{"2026-09-10", "2026-10-10", "2026-11-10"} {
		e.spend(e.kAcc, e.dining, 200_00, d, "UPI/CHAIPOINT/1")
	}
	big := e.spend(e.kAcc, e.dining, 1200_00, "2026-12-06", "UPI/CHAIPOINT/2")
	a := e.spend(e.kAcc, e.dining, 799_00, "2026-12-06", "UPI/ZOMATO/1")
	b := e.spend(e.kAcc, e.dining, 799_00, "2026-12-06", "UPI/ZOMATO/2")
	unk := e.spend(e.kAcc, e.travel, 6000_00, "2026-12-07", "UPI/QWERTYPAY/9")
	e.a.Models = nil // cards come without a model

	res, err := agent.FlagCharges(e.ctx, e.d.Sys, e.d.App, e.hh, e.now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Cards != 3 {
		t.Fatalf("cards: %+v", res)
	}
	if res, _ := agent.FlagCharges(e.ctx, e.d.Sys, e.d.App, e.hh, e.now); res.Cards != 0 {
		t.Fatalf("again: %+v", res)
	}
	lo, hi := min(a, b), max(a, b)
	dup, title, opts := e.card("dup:" + itoa(lo) + ":" + itoa(hi))
	if title != "Charged twice by Zomato?" || len(opts) != 2 || opts[0] != "Charged twice" {
		t.Fatalf("%q %v", title, opts)
	}

	// Charged twice: a refund of one charge to expect, from Zomato, undoable.
	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, dup, agent.ReplyRequest{Option: "Charged twice"})
	if err != nil || !strings.Contains(ans.Done, "₹799") {
		t.Fatalf("%+v %v", ans, err)
	}
	if n := e.count(`SELECT count(*) FROM obligation WHERE kind = 'refund' AND expected_paise = 79900
		AND counterparty = 'Zomato' AND status = 'open' AND member_id = $1`, e.kairav); n != 1 {
		t.Fatal("no refund to expect")
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE id = $1 AND status = 'resolved'`, dup); n != 1 {
		t.Fatal("card open")
	}
	acts, err := e.a.Actions(e.ctx, e.hh, e.kairav, 0)
	if err != nil || len(acts) != 1 || acts[0].Tool != "expect_refund" {
		t.Fatalf("%+v %v", acts, err)
	}
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, acts[0].ID); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM obligation WHERE status = 'cancelled'`); n != 1 {
		t.Fatal("undo didn't cancel")
	}

	// Above usual: "That's right" keeps a note and opens nothing.
	bigCard, title, _ := e.card("big:" + itoa(big))
	if title != "Chaipoint charged more than usual" {
		t.Fatal(title)
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, bigCard, agent.ReplyRequest{Option: "That's right"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM agent_note WHERE text LIKE '%That''s right'`); n != 1 {
		t.Fatal("no note")
	}
	if _, title, opts := e.card("new:" + itoa(unk)); title != "Do you know Qwertypay?" || opts[0] != "Not mine" {
		t.Fatalf("%q %v", title, opts)
	}
	// Priya sees no card of Kairav's.
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE member_id = $1`, e.priya); n != 0 {
		t.Fatal("Priya got cards")
	}
}

func TestIntegrationExpectRefundToolAndCardStates(t *testing.T) {
	e := setup(t)
	for _, d := range []string{"2026-09-10", "2026-10-10", "2026-11-10"} {
		e.spend(e.kAcc, e.dining, 200_00, d, "UPI/CHAIPOINT/1")
	}
	big := e.spend(e.kAcc, e.dining, 1200_00, "2026-12-06", "UPI/CHAIPOINT/2")
	if _, err := agent.FlagCharges(e.ctx, e.d.Sys, e.d.App, e.hh, e.now); err != nil {
		t.Fatal(err)
	}
	card, _, _ := e.card("big:" + itoa(big))
	// Words go to the model, which reads the finding (with its card's state) and opens the refund.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		if out := call("find_unusual", `{"since":"2026-12-01"}`); !strings.Contains(out, `"card":"open"`) {
			e.t.Errorf("find_unusual: %s", out)
		}
		out := call("expect_refund", `{"entry_id":`+itoa(big)+`,"why":"overcharged"}`)
		if !strings.Contains(out, "₹1,000") {
			e.t.Errorf("expect_refund: %s", out)
		}
		return `{"answer":"I'll watch for ₹1,000 back from Chaipoint.","entry_ids":[],"resolved":true}`
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, card, agent.ReplyRequest{Text: "they billed me for 6 chais, I had 1"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM obligation WHERE kind = 'refund' AND expected_paise = 100000 AND opened_by = 'user'`); n != 1 {
		t.Fatal("no refund of the excess")
	}
}
