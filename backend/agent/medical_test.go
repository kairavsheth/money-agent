package agent_test

import (
	"testing"

	"github.com/kairavsheth/money-agent/backend/agent"
)

func TestIntegrationMedicalCards(t *testing.T) {
	e := setup(t)
	var bill, query, nominee int64
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO medical_claim (household_id, member_id, claim_ref, hospital, status, treated_on, status_on, bill_paise)
		VALUES ($1, $2, 'pay:1', 'Sunrise Hospital', 'asked', '2026-12-01', '2026-12-01', 4850000) RETURNING id`, e.hh, e.kairav).Scan(&bill))
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO medical_claim (household_id, member_id, claim_ref, insurer, status, kind, treated_on, status_on, claimed_paise)
		VALUES ($1, $2, 'XX4471', 'Medi Assist', 'query', 'reimbursement', '2026-11-20', '2026-12-05', 1200000) RETURNING id`, e.hh, e.kairav).Scan(&query))
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO emergency_item (household_id, kind, title, ref_hint, holder_member_id, source_ref, created_at)
		VALUES ($1, 'account', 'Synthetic Bank bank account', '2210', $2, 'registry:x', '2026-11-01') RETURNING id`, e.hh, e.kairav).Scan(&nominee))

	res, err := agent.ReviewMedical(e.ctx, e.d.Sys, e.hh, e.now)
	if err != nil || res.Cards != 3 {
		t.Fatalf("review %+v %v", res, err)
	}
	if res, _ := agent.ReviewMedical(e.ctx, e.d.Sys, e.hh, e.now); res.Cards != 0 {
		t.Fatalf("again %+v", res)
	}
	id, title, opts := e.card("medical_bill:" + itoa(bill))
	if title != "Claim ₹48,500 at Sunrise Hospital from insurance?" || len(opts) != 3 {
		t.Fatalf("%q %v", title, opts)
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: agent.MedClaimIt}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM medical_claim WHERE status = 'to_file' AND id = ` + itoa(bill)); n != 1 {
		t.Fatal("not to_file")
	}
	id, title, _ = e.card("medical_query:" + itoa(query) + ":2026-12-05")
	if title != "Medi Assist needs documents for claim XX4471" {
		t.Fatal(title)
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: agent.MedSent}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM medical_claim WHERE status = 'filed' AND id = ` + itoa(query)); n != 1 {
		t.Fatal("not filed")
	}
	// Words on the nominee card are the nominee.
	id, title, _ = e.card("emergency_nominee:" + itoa(nominee))
	if title != "Who's the nominee on Synthetic Bank bank account ••2210?" {
		t.Fatal(title)
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Text: "Priya"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM emergency_item WHERE nominee = 'Priya' AND nominee_status = 'set'`); n != 1 {
		t.Fatal("nominee not saved")
	}
	// Answered once, the nominee is never asked again.
	if res, _ := agent.ReviewMedical(e.ctx, e.d.Sys, e.hh, e.now); res.Cards != 0 {
		t.Fatalf("asked again %+v", res)
	}
}
