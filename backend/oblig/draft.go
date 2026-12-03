package oblig

import (
	"fmt"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// FollowUp is a drafted email the member can send as is, plus what to do if it doesn't work.
type FollowUp struct {
	Subject string   `json:"subject"`
	Body    string   `json:"body"`
	Steps   []string `json:"steps"`
}

// Facts are what a follow-up names.
type Facts struct {
	Kind         string // Refund | Reimbursement
	Counterparty string
	AmountPaise  *int64
	PaidOn       time.Time // the payment (refund) or the expense (reimbursement)
	DueBy        *time.Time
	Reference    string
	Title        string
}

// Draft writes the follow-up for an overdue refund or reimbursement. Deterministic: a template filled
// with the obligation's facts; nothing is sent.
func Draft(f Facts) FollowUp {
	who := strings.TrimSpace(f.Counterparty)
	if who == "" {
		who = "the merchant"
	}
	amount := "the amount"
	if f.AmountPaise != nil {
		amount = splitwise.Rupees(*f.AmountPaise)
	}
	on := f.PaidOn.Format("2 January 2006")
	ref := ""
	if f.Reference != "" {
		ref = fmt.Sprintf(" (reference %s)", f.Reference)
	}
	due := ""
	if f.DueBy != nil {
		due = fmt.Sprintf(" It was due by %s.", f.DueBy.Format("2 January 2006"))
	}
	if f.Kind == Reimbursement {
		what := strings.TrimSpace(f.Title)
		if what == "" {
			what = "my expenses"
		}
		return FollowUp{
			Subject: fmt.Sprintf("Reimbursement of %s: %s", amount, what),
			Body: fmt.Sprintf("Hello,\n\nI'm following up on the reimbursement of %s for %s, spent on %s%s.%s "+
				"I haven't received it yet.\n\nCould you let me know when it will be paid, or whether you need anything "+
				"more from me (bills, approvals)?\n\nThank you.", amount, what, on, ref, due),
			Steps: []string{
				"Send this to whoever approves reimbursements (the club treasurer or your manager), with the bills attached.",
				"If it is stuck in approval, ask who needs to sign it off and by when.",
				"Mark it closed here when the money arrives, or cancel it if it won't be paid.",
			},
		}
	}
	return FollowUp{
		Subject: fmt.Sprintf("Refund of %s not received: payment on %s%s", amount, on, ref),
		Body: fmt.Sprintf("Hello %s,\n\nOn %s I paid %s%s. The payment failed or was cancelled and a refund was due, "+
			"but it has not reached my account.%s\n\nPlease refund %s to the original payment method and send me the "+
			"refund reference number (ARN or RRN) so I can trace it with my bank.\n\nThank you.",
			who, on, amount, ref, due, amount),
		Steps: []string{
			fmt.Sprintf("Send this to %s's support and ask for the refund's ARN/RRN.", who),
			"No refund within 7 days of that: raise a dispute with your bank (a chargeback for a card payment), quoting the reference.",
			"For a UPI payment: raise a complaint on the transaction in your UPI app (NPCI's dispute process), then the bank's grievance officer, then the RBI Ombudsman if it is still unresolved after 30 days.",
		},
	}
}
