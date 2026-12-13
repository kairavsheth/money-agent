package classify_test

import (
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/classify"
)

func TestClassifyRunsEveryReaderOnce(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	stmt := classify.Classify(classify.Event{Source: "sms", Sender: "VM-SYNBNK", From: "VM-SYNBNK", Received: at, Sent: at,
		Text: "Statement for Synthetic Card Credit Card ending XX4417 generated. Total Amt Due: Rs.10,000.00, Min Amt Due: Rs.500.00. Pay by 20-Dec-2026."})
	if stmt.Card == nil || stmt.Order != nil || !stmt.NotPayment() {
		t.Fatalf("statement SMS: %+v", stmt)
	}
	order := classify.Classify(classify.Event{Source: "email", EmailKind: "other", From: "auto-confirm@amazon.in", Subject: "Your Amazon.in order",
		Text: "Order ID 408-1234567-7654321\nOrder Total: ₹2,499.00", Received: at, Sent: at})
	if order.Order == nil || order.Order.AmountPaise != 249900 || order.Card != nil {
		t.Fatalf("order mail: %+v", order)
	}
	debit := classify.Classify(classify.Event{Source: "sms", Sender: "VM-SYNBNK", From: "VM-SYNBNK", Received: at, Sent: at,
		Text: "Rs.450.00 debited from a/c XX2210 to VPA swiggy@icici"})
	if debit.NotPayment() || debit.Order != nil {
		t.Fatalf("debit: %+v", debit)
	}
}
