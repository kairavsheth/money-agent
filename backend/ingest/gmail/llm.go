package gmail

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kairavsheth/money-agent/backend/router"
)

// RouterTriage decides, from sender and redacted subject lines alone, which emails are about the
// household's money (the email_triage task). It implements Triager. Nothing it says lands in
// the ledger: a kept email still goes through the parsers.
type RouterTriage struct {
	R *router.Router
}

const triageSystem = `You sort a household's incoming email in India by sender and subject only.
Keep an email when it is about the household's money: bank, card, wallet or UPI transaction alerts;
account, card, loan, demat or mutual-fund statements; broker contract notes, payouts and fund mail;
orders, invoices and receipts; travel, hotel, ticket and event bookings and their cancellations; bills
and utility, phone or internet payments; subscriptions and renewals; refunds and cashback; insurance
premiums and policies; tax, salary and reimbursement mail.
Skip everything else: personal and work conversation, newsletters, marketing and offers, social
networks, security codes, and account notices that involve no money.
kind is "alert" for a transaction alert on a bank, card or wallet account, otherwise "other".
Answer once for every numbered line, with its number as i.`

var triageSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["items"],
  "properties": {
    "items": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["i", "keep", "kind"],
        "properties": {
          "i":    {"type": "integer", "minimum": 1},
          "keep": {"type": "boolean"},
          "kind": {"type": "string", "enum": ["alert", "other"]}
        }
      }
    }
  }
}`)

// TriageInput is the text the model sees: one numbered "From | Subject" line per email.
func TriageInput(items []TriageItem) string {
	var b strings.Builder
	for i, it := range items {
		fmt.Fprintf(&b, "%d. From: %s | Subject: %s\n", i+1,
			strings.ReplaceAll(it.From, "\n", " "), strings.ReplaceAll(it.Subject, "\n", " "))
	}
	return b.String()
}

func (t *RouterTriage) Triage(ctx context.Context, householdID int64, items []TriageItem) ([]Verdict, error) {
	res, err := t.R.Run(ctx, router.Call{HouseholdID: householdID, Task: "email_triage", System: triageSystem,
		Input: TriageInput(items), Schema: triageSchema})
	if err != nil {
		return nil, err
	}
	var o struct {
		Items []struct {
			I    int    `json:"i"`
			Keep bool   `json:"keep"`
			Kind string `json:"kind"`
		} `json:"items"`
	}
	if err := json.Unmarshal(res.Output, &o); err != nil {
		return nil, fmt.Errorf("email_triage output: %w", err)
	}
	// A line the model left out is skipped.
	out := make([]Verdict, len(items))
	for _, x := range o.Items {
		if x.I >= 1 && x.I <= len(items) {
			out[x.I-1] = Verdict{Keep: x.Keep, Kind: x.Kind}
		}
	}
	return out, nil
}
