package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/money"
)

// SMSParser reads a redacted bank SMS, notification or alert email the templates don't recognise,
// through the sms_parse task (Qwen3, then Haiku). It implements parsers.LLM.
//
// The model returns values as written in the text; every one is checked against the text by the
// router, and the amount becomes paise here, in code. The model never produces a number that lands in
// the ledger.
type SMSParser struct {
	R *Router
}

const smsSystem = `You read one Indian bank or payment-app message (SMS, app notification or alert email).
Account and card numbers are masked and OTPs and balances are removed.
Decide whether it reports a completed transaction on the holder's account: money debited, credited, spent,
received, sent or refunded. OTPs, offers, reminders, due-date notices, failed or declined payments, and
balance updates are not transactions. Neither are notices from a fund house, broker, travel or shopping
site about money that the bank reports separately: "your SIP of Rs 5000 has been processed", "refund
of Rs 3516 initiated to your source account", order or booking confirmations.
If it is one, copy each field exactly as it is written in the message: amount (the transaction amount, not a
balance or limit, with its digits, commas and decimals as printed), the account's last four digits, the
reference (UTR, RRN, reference or approval number), the counterparty (merchant, payee or payer name), the
UPI ID (VPA) if one is printed, and the transaction date as printed. Use null for anything not printed.
Never compute, convert or guess a value. direction is debit when money left the holder's account, credit
when it arrived. account_kind is card for credit or debit card spends, upi for UPI transfers, wallet for
wallets, otherwise bank. confidence is your probability, from 0 to 1, that your whole answer is right,
including whether it is a transaction at all.`

// smsSchema is the sms_parse output. Every extracted value carries x-literal.
var smsSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["is_transaction", "amount", "direction", "account_last4", "account_kind", "reference",
               "counterparty", "vpa", "date", "confidence"],
  "properties": {
    "is_transaction": {"type": "boolean"},
    "amount":        {"type": ["string", "null"], "x-literal": "amount"},
    "direction":     {"type": ["string", "null"], "enum": ["debit", "credit", null]},
    "account_last4": {"type": ["string", "null"], "x-literal": "text", "pattern": "^[0-9]{4}$"},
    "account_kind":  {"type": ["string", "null"], "enum": ["bank", "card", "upi", "wallet", null]},
    "reference":     {"type": ["string", "null"], "x-literal": "text"},
    "counterparty":  {"type": ["string", "null"], "x-literal": "text"},
    "vpa":           {"type": ["string", "null"], "x-literal": "text"},
    "date":          {"type": ["string", "null"], "x-literal": "date"},
    "confidence":    {"type": "number", "minimum": 0, "maximum": 1}
  }
}`)

type smsOutput struct {
	IsTransaction bool    `json:"is_transaction"`
	Amount        *string `json:"amount"`
	Direction     *string `json:"direction"`
	AccountLast4  *string `json:"account_last4"`
	AccountKind   *string `json:"account_kind"`
	Reference     *string `json:"reference"`
	Counterparty  *string `json:"counterparty"`
	VPA           *string `json:"vpa"`
	Date          *string `json:"date"`
	Confidence    float64 `json:"confidence"`
}

func smsSubject(rawEventID int64) string { return fmt.Sprintf("raw_event:%d", rawEventID) }

// SMSInput is the text the model sees, and the label's input: the sender header and the message.
func SMSInput(sender, text string) string {
	if sender == "" {
		return text
	}
	return "From: " + sender + "\n" + text
}

// ParseTxn implements parsers.LLM. It returns nil when the message is not a transaction. An error
// wrapping ErrNeedsOwner means no model produced a valid reading (the owner has been asked).
func (p *SMSParser) ParseTxn(ctx context.Context, householdID, rawEventID int64, sender, text string) (*capture.Parsed, float64, error) {
	res, err := p.R.Run(ctx, Call{HouseholdID: householdID, Task: "sms_parse", Subject: smsSubject(rawEventID),
		System: smsSystem, Input: SMSInput(sender, text), Schema: smsSchema})
	if err != nil {
		return nil, 0, err
	}
	return smsFromOutput(res.Output)
}

// smsFromOutput turns a checked sms_parse answer into a reading; the amount becomes paise here.
func smsFromOutput(out json.RawMessage) (*capture.Parsed, float64, error) {
	var o smsOutput
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, 0, fmt.Errorf("sms_parse output: %w", err)
	}
	if !o.IsTransaction {
		return nil, o.Confidence, nil
	}
	if o.Amount == nil || o.Direction == nil {
		return nil, 0, errors.New("sms_parse: a transaction without an amount or direction")
	}
	paise, err := money.ParsePaise(*o.Amount)
	if err != nil {
		return nil, 0, fmt.Errorf("sms_parse amount: %w", err)
	}
	if paise < 0 {
		paise = -paise // direction carries the sign
	}
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return strings.TrimSpace(*s)
	}
	parsed := &capture.Parsed{
		AmountPaise:  paise,
		Direction:    *o.Direction,
		AccountLast4: str(o.AccountLast4),
		AccountKind:  str(o.AccountKind),
		Reference:    str(o.Reference),
		Counterparty: str(o.Counterparty),
		VPA:          str(o.VPA),
	}
	if o.Date != nil {
		if d, ok := parseOneDate(strings.TrimSpace(*o.Date)); ok {
			parsed.PrintedDate = &d
		}
	}
	return parsed, o.Confidence, nil
}

// SMSLabel is the confirmed reading of a parsed message, for Record: what the member's confirmation
// says the fields were. Amounts are written back in rupees so they compare with the model's text.
func SMSLabel(householdID, rawEventID int64, sender, text string, p capture.Parsed, edited bool, memberID *int64) Label {
	nul := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	ans, _ := json.Marshal(map[string]any{
		"is_transaction": true,
		"amount":         money.Format(p.AmountPaise),
		"direction":      p.Direction,
		"account_last4":  nul(p.AccountLast4),
		"reference":      nul(p.Reference),
		"counterparty":   nul(p.Counterparty),
	})
	src := "confirmed"
	if edited {
		src = "edited"
	}
	return Label{HouseholdID: householdID, Task: "sms_parse", Subject: smsSubject(rawEventID),
		Input: SMSInput(sender, text), Answer: ans, Source: src, MemberID: memberID}
}

// Label records a member's confirmation of a model's reading (parsers.Labeler).
func (p *SMSParser) Label(ctx context.Context, householdID, rawEventID int64, sender, text string, parsed capture.Parsed, memberID *int64) error {
	return p.R.Record(ctx, SMSLabel(householdID, rawEventID, sender, text, parsed, false, memberID))
}
