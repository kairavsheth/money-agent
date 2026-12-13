package agent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/orders"
	"github.com/kairavsheth/money-agent/backend/router"
)

func TestIntegrationPurchaseCards(t *testing.T) {
	e := setup(t)
	n := 0
	raw := func(at time.Time, from, body string) int64 {
		n++
		var id int64
		e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'gmail', $3, $4, $5, $6, 'x') RETURNING id`, e.hh, e.kairav, "g-"+itoa(int64(n)), at, from, body).Scan(&id))
		return id
	}
	mail := func(day, from, subject, body string) {
		at, _ := time.ParseInLocation("2006-01-02 15:04", day+" 10:00", agent.IST)
		id := raw(at, from, body)
		_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
			subject, sent_at, object_key, size_bytes, kind) VALUES ($1, $2, $3, $4, 'k@example.com', $4, $5, $6, 'mail/raw/x', 100, 'other')`,
			id, e.hh, e.kairav, from, subject, at)
		e.must(err)
	}
	pay := func(day string, paise int64, payee string) {
		at, _ := time.ParseInLocation("2006-01-02", day, agent.IST)
		id := raw(at, "HDFCBK", "Txn at "+payee)
		_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, confidence, counterparty) VALUES ($1, $2, $3, $4, $5, $6, 'debit', 0.9, $7)`, e.hh, e.kairav, id, "d-"+itoa(id), day, paise, payee)
		e.must(err)
	}
	amz := "Amazon.in <auto-confirm@amazon.in>"
	pay("2026-11-28", 2499_00, "AMAZON PAY INDIA")
	pay("2026-11-28", 999_00, "AMAZON PAY INDIA")
	mail("2026-11-28", amz, `Your Amazon.in order of "Boat Headphones"`, "Order ID 408-1234567-7654321\nOrder Total: ₹2,499.00\nArriving 1 December")
	mail("2026-12-01", amz, `Delivered: "Boat Headphones"`, "Order # 408-1234567-7654321\n7 days replacement. 1 year warranty.")
	mail("2026-11-28", amz, `Your Amazon.in order of "Phone Case"`, "Order ID 408-7654321-1234567\nOrder Total: ₹999.00\nArriving 2 December")
	mail("2025-12-20", "noreply@flipkart.com", "Tax Invoice for your purchase", "Order ID OD1234567890\nWarranty valid till 25/12/2026")

	if err := db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { _, err := classify.Run(e.ctx, tx, e.hh, e.now); return err }); err != nil {
		t.Fatal(err)
	}
	st, err := orders.Process(e.ctx, e.d.Sys, e.hh, e.now, 50)
	if err != nil || st.Matched != 2 || st.Purchases.Purchases != 4 {
		t.Fatalf("orders: %+v %v", st, err)
	}
	if n := e.count(`SELECT count(*) FROM purchase`); n != 3 {
		t.Fatalf("purchases: %d", n)
	}
	res, err := agent.ReviewPurchases(e.ctx, e.d.Sys, e.hh, e.now)
	if err != nil || res.Cards != 3 {
		t.Fatalf("review: %+v %v", res, err)
	}
	if res, _ := agent.ReviewPurchases(e.ctx, e.d.Sys, e.hh, e.now); res.Cards != 0 {
		t.Fatalf("again: %+v", res)
	}
	ids := map[string]int64{}
	rows, err := e.d.Sys.Query(e.ctx, `SELECT p.id, coalesce(p.item, p.merchant) FROM purchase p`)
	e.must(err)
	for rows.Next() {
		var id int64
		var item string
		e.must(rows.Scan(&id, &item))
		ids[item] = id
	}
	ret, title, opts := e.card("return:" + itoa(ids["Boat Headphones"]))
	if title != "Return window for Boat Headphones closes tomorrow" || len(opts) != 2 {
		t.Fatalf("%q %v", title, opts)
	}
	und, title, _ := e.card("undelivered:" + itoa(ids["Phone Case"]))
	if title != "Did Phone Case arrive?" {
		t.Fatal(title)
	}
	war, title, _ := e.card("warranty:" + itoa(ids["flipkart"]) + ":2026-12-25")
	if title != "Warranty on Flipkart order ends 25 Dec" {
		t.Fatal(title)
	}

	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, ret, agent.ReplyRequest{Option: agent.PurchaseReturn})
	if err != nil || !strings.Contains(ans.Done, "by 8 Dec") || !strings.Contains(ans.Done, "₹2,499") {
		t.Fatalf("%+v %v", ans, err)
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, und, agent.ReplyRequest{Option: agent.PurchaseNotCame}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM obligation WHERE kind = 'refund' AND counterparty = 'Amazon' AND expected_paise IN (249900, 99900)`); n != 2 {
		t.Fatalf("refunds to expect: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM purchase WHERE verdict IN ('returning', 'not_arrived')`); n != 2 {
		t.Fatal("verdicts")
	}
	// Each comes with an email: Amazon only wrote from no-reply addresses, so To is left to the member.
	_, title, d := e.draft("chase_order:" + itoa(ids["Phone Case"]))
	if title != "Chase Phone Case" || d.To != "" || d.From != "k@example.com" || !strings.Contains(d.Body, "order 408-7654321-1234567 (Phone Case)") {
		t.Fatalf("%q %+v", title, d)
	}
	if _, _, d := e.draft("return_request:" + itoa(ids["Boat Headphones"])); !strings.Contains(d.Body, "return window, which ends on 8 December 2026") {
		t.Fatalf("%+v", d)
	}
	var claim string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT payload->'draft'->>'subject' FROM inbox_item WHERE id = $1`, war).Scan(&claim))
	if claim != "Warranty claim: order OD1234567890" {
		t.Fatal(claim)
	}
	// Words go to the model, which reads list_purchases.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		if out := call("list_purchases", `{}`); !strings.Contains(out, `"warranty_until":"2026-12-25"`) || !strings.Contains(out, `"member_said":"returning"`) {
			e.t.Errorf("list_purchases: %s", out)
		}
		return `{"answer":"It's under warranty till 25 Dec.","entry_ids":[],"resolved":true}`
	}
	if _, err := e.a.Reply(e.ctx, e.hh, e.kairav, war, agent.ReplyRequest{Text: "is it still under warranty?"}); err != nil {
		t.Fatal(err)
	}
	// Priya sees none of Kairav's purchases.
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE member_id = $1`, e.priya); n != 0 {
		t.Fatal("Priya got cards")
	}
}
