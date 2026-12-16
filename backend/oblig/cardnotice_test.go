package oblig_test

import (
	"strings"
	"testing"

	"github.com/kairavsheth/money-agent/backend/oblig"
)

// A statement SMS (no PDF) opens the card bill; the 5-day nudge warns before only the minimum is paid;
// the emailed statement for the same bill adds nothing twice; reward points expiring open a card.
func TestCardStatementSMSOpensBillAndWarns(t *testing.T) {
	e := setup(t)
	stmt := "Statement for Synthetic Card Credit Card ending XX4417 generated. Total Amt Due: Rs.10,000.00, Min Amt Due: Rs.500.00. Pay by 20-Dec-2026."
	if r := e.sms(stmt, at(2026, 12, 1)); r.Status != "ignored" || r.ProposalID != nil {
		t.Fatalf("statement SMS proposed as a payment: %+v", r)
	}
	// A card not on file: kept, no bill.
	e.sms("HDFC Bank Credit Card XX9999 statement: Total Amt Due Rs.2,000; Min Amt Due Rs.100; Payment Due Date 22/12/2026.", at(2026, 12, 1))
	// The same bill again by email-like text on another message: still one bill.
	e.sms("Reminder: Payment of INR 10,000.00 towards your Credit Card XX4417 is due on 20-12-2026.", at(2026, 12, 2))
	res := e.run(at(2026, 12, 2))
	if e.read.Cards.Statements != 3 || res.CardBillsOpened != 1 {
		t.Fatalf("run %+v", res)
	}
	os := e.obligations(oblig.CardBill)
	if len(os) != 1 || *os[0].expected != 1000000 || !os[0].dueBy.Equal(day(2026, 12, 20)) || *os[0].member != e.dad ||
		os[0].matcher["minimum_paise"].(float64) != 50000 {
		t.Fatalf("card bill %+v", os)
	}
	if n := e.count(`SELECT count(*) FROM card_statement WHERE household_id = $1 AND registry_id IS NULL`, e.hh); n != 1 {
		t.Fatalf("unknown card notices %d", n)
	}
	e.run(at(2026, 12, 15))
	items := e.inbox(oblig.KindCardBillDue)
	if len(items) != 1 || items[0]["stage"] != "5d" {
		t.Fatalf("5 days %+v", items)
	}
	w, _ := items[0]["warning"].(string)
	if !strings.Contains(w, "Pay the full ₹10,000") || !strings.Contains(w, "minimum ₹500") || !strings.Contains(w, "₹350 a month") {
		t.Fatalf("warning %q", w)
	}
	// Points: on file and expiring in 20 days, warned once; at 7 days, again.
	e.sms("1,250 Reward Points on your Credit Card XX4417 will expire on 31-Dec-2026. Redeem now.", at(2026, 12, 3))
	e.run(at(2026, 12, 11))
	e.run(at(2026, 12, 12))
	pts := e.inbox("reward_points_expiring")
	if len(pts) != 1 || pts[0]["_member"] != e.dad || !strings.Contains(pts[0]["_title"].(string), "1,250 reward points") {
		t.Fatalf("points %+v", pts)
	}
	e.run(at(2026, 12, 25))
	if n := len(e.inbox("reward_points_expiring")); n != 2 {
		t.Fatalf("points warnings %d", n)
	}
}

// Kairav's 4250 bill (2026-12-16): read from history, the only notice of a bill was a due reminder that
// came after the payment, so the bill counted payments only from the reminder on and showed overdue
// though paid. A bill counts payments from 18 days before its due date at the latest.
func TestReminderAfterPaymentStillCountsIt(t *testing.T) {
	e := setup(t)
	e.post(e.cardAcc, day(2026, 12, 7), 694200, "PAYMENT RECEIVED THANK YOU")
	e.sms("Reminder: Payment of INR 6,942.00 towards your Credit Card XX4417 is due on 07-12-2026.", at(2026, 12, 8))
	e.run(at(2026, 12, 16))
	os := e.obligations(oblig.CardBill)
	if len(os) != 1 || os[0].status != "closed" {
		t.Fatalf("bill %+v", os)
	}
	for _, it := range e.inbox(oblig.KindCardBillDue) {
		if it["_status"] != "resolved" {
			t.Fatalf("card up %+v", it)
		}
	}
}

// Statements read out of order: the older bill took a payment made after the newer statement. Once the
// newer bill is known, the payment moves to it and the newer bill closes.
func TestPaymentMovesToNewerBill(t *testing.T) {
	e := setup(t)
	e.sms("Statement for Synthetic Card Credit Card ending XX4417 generated. Total Amt Due: Rs.5,000.00, Min Amt Due: Rs.250.00. Pay by 07-Nov-2026.", at(2026, 10, 18))
	e.post(e.cardAcc, day(2026, 12, 7), 694200, "PAYMENT RECEIVED THANK YOU")
	e.run(at(2026, 12, 8))
	if os := e.obligations(oblig.CardBill); len(os) != 1 || os[0].status != "closed" {
		t.Fatalf("older bill %+v", os)
	}
	e.sms("Statement for Synthetic Card Credit Card ending XX4417 generated. Total Amt Due: Rs.6,942.00, Min Amt Due: Rs.350.00. Pay by 07-Dec-2026.", at(2026, 11, 17))
	e.run(at(2026, 12, 16))
	var newer *obl
	for _, o := range e.obligations(oblig.CardBill) {
		if o.dueBy != nil && o.dueBy.Equal(day(2026, 12, 7)) {
			o := o
			newer = &o
		}
	}
	if newer == nil || newer.status != "closed" {
		t.Fatalf("newer bill %+v", e.obligations(oblig.CardBill))
	}
	if n := e.count(`SELECT count(*) FROM obligation_match WHERE obligation_id = $1`, newer.id); n != 1 {
		t.Fatalf("newer bill has %d payments", n)
	}
}
