package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/drafts"
	"github.com/kairavsheth/money-agent/backend/router"
)

// draft reads the email on a draft card.
func (e *env) draft(key string) (id int64, title string, d drafts.Draft) {
	e.t.Helper()
	var payload []byte
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id, title, payload FROM inbox_item WHERE dedupe_key = $1 AND kind = 'agent_insight'`,
		"agent:"+itoa(e.kairav)+":draft:"+key).Scan(&id, &title, &payload))
	var p struct {
		Draft drafts.Draft `json:"draft"`
	}
	e.must(json.Unmarshal(payload, &p))
	return id, title, p.Draft
}

func (e *env) mail(from, to string) {
	e.t.Helper()
	var id int64
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'gmail', $3, now(), $4, 'x', 'x') RETURNING id`, e.hh, e.kairav, "m-"+from, from).Scan(&id))
	_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
		subject, sent_at, object_key, size_bytes, kind) VALUES ($1, $2, $3, $4, $5, $4, 'x', now(), 'mail/raw/x', 100, 'other')`,
		id, e.hh, e.kairav, from, to)
	e.must(err)
}

func TestIntegrationDraftEmailsFromCards(t *testing.T) {
	e := setup(t)
	e.mail("Zomato <noreply@zomato.com>", "k@example.com")
	e.mail("Zomato Care <support@zomato.com>", "k@example.com")
	a := e.spend(e.kAcc, e.dining, 799_00, "2026-12-06", "UPI/ZOMATO/1")
	b := e.spend(e.kAcc, e.dining, 799_00, "2026-12-06", "UPI/ZOMATO/2")
	unk := e.spend(e.kAcc, e.travel, 6000_00, "2026-12-07", "UPI/QWERTYPAY/9")
	e.a.Models = nil
	if _, err := agent.FlagCharges(e.ctx, e.d.Sys, e.d.App, e.hh, e.now); err != nil {
		t.Fatal(err)
	}
	dupKey := "dup:" + itoa(min(a, b)) + ":" + itoa(max(a, b))
	dup, _, _ := e.card(dupKey)
	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, dup, agent.ReplyRequest{Option: "Charged twice"})
	if err != nil || !strings.Contains(ans.Done, "email is on your home screen") {
		t.Fatalf("%+v %v", ans, err)
	}
	_, title, d := e.draft("flag:" + dupKey)
	if title != "Ask Zomato for ₹799 back" || d.Kind != drafts.DisputeCharge || d.To != "support@zomato.com" || d.From != "k@example.com" {
		t.Fatalf("%q %+v", title, d)
	}
	for _, w := range []string{"charged twice", "₹799 on 6 December 2026 from my Synthetic Bank account ending 2210", "Kairav"} {
		if !strings.Contains(d.Body, w) {
			t.Errorf("body lacks %q: %s", w, d.Body)
		}
	}

	// Not mine: the email goes to the bank, not the payee.
	nm, _, _ := e.card("new:" + itoa(unk))
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, nm, agent.ReplyRequest{Option: "Not mine"}); err != nil {
		t.Fatal(err)
	}
	_, title, d = e.draft("flag:new:" + itoa(unk))
	if d.Kind != drafts.ReportUnauthorised || d.Label != "Email Synthetic Bank" || title != "Report the Qwertypay charge to Synthetic Bank" ||
		!strings.Contains(d.Body, "₹6,000") {
		t.Fatalf("%q %+v", title, d)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE member_id = $1`, e.priya); n != 0 {
		t.Fatal("Priya got cards")
	}
}

func TestIntegrationStatementMissingAndDraftTool(t *testing.T) {
	e := setup(t)
	e.spend(e.kAcc, e.dining, 300_00, "2026-12-01", "UPI/SWIGGY/1")
	x := e.spend(e.kAcc, e.dining, 450_00, "2026-12-02", "UPI/SWIGGY/2")
	var raw int64
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'gmail', 'stmt', '2026-10-20', 'x', 'x', 'x') RETURNING id`, e.hh, e.kairav).Scan(&raw))
	_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO statement_import (household_id, registry_id, raw_event_id, profile, period_from, period_to,
		rows_total, rows_new, imported_at) VALUES ($1, $2, $3, 'x', '2026-09-16', '2026-10-15', 10, 10, '2026-10-20')`, e.hh, e.kReg, raw)
	e.must(err)

	res, err := agent.ReviewStatements(e.ctx, e.d.Sys, e.hh, e.now)
	if err != nil || res.Cards != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if res, _ := agent.ReviewStatements(e.ctx, e.d.Sys, e.hh, e.now); res.Cards != 0 {
		t.Fatalf("again: %+v", res)
	}
	card, title, d := e.draft("statement:" + itoa(e.kReg) + ":2026-10-20")
	if title != "No statement for Synthetic Bank account ending 2210 since 15 Oct" || d.Kind != drafts.RequestStatement ||
		!strings.Contains(d.Body, "from 16 October 2026 to date") {
		t.Fatalf("%q %+v", title, d)
	}

	// Words on the card go to the model, which drafts a dispute with the tool.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out := call("draft_email", `{"kind":"dispute_charge","entry_id":`+itoa(x)+`,"why":"charged_twice"}`)
		if !strings.Contains(out, "on the member's home screen") {
			e.t.Errorf("draft_email: %s", out)
		}
		if out := call("draft_email", `{"kind":"dispute_charge","entry_id":`+itoa(x)+`}`); !strings.Contains(out, "needs why") {
			e.t.Errorf("no why: %s", out)
		}
		return `{"answer":"The email to Swiggy is on your home screen.","entry_ids":[],"resolved":true}`
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, card, agent.ReplyRequest{Text: "also Swiggy charged me twice on the 2nd"}); err != nil {
		t.Fatal(err)
	}
	_, title, d = e.draft("dispute_charge:" + itoa(x))
	if title != "Ask Swiggy for ₹450 back" || !strings.Contains(d.Body, "₹450") {
		t.Fatalf("%q %+v", title, d)
	}
	acts, err := e.a.Actions(e.ctx, e.hh, e.kairav, 0)
	if err != nil || len(acts) != 1 || acts[0].Tool != "draft_email" {
		t.Fatalf("%+v %v", acts, err)
	}
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, acts[0].ID); err != nil {
		t.Fatal(err)
	}
}
