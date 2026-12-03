package oblig

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Message is a captured SMS or notification (already redacted and stored as a raw_event), with
// whatever the phone's template parsed from it.
type Message struct {
	HouseholdID, MemberID int64
	RawEventID            int64
	Text                  string
	ReceivedAt            time.Time
	// From the parse, when there was one; they win over what Detect reads from the text.
	AmountPaise  int64
	Counterparty string
	VPA          string
	Reference    string
	RegistryID   *int64 // the account the message names
}

// Due windows for refunds a message opens (state choice: calendar days for a failed payment, the
// usual "5-7 working days" for a refund the merchant says it initiated).
const (
	failedRefundDays    = 7 // calendar days
	initiatedRefundDays = 7 // working days (Monday to Friday)
	refundMergeDays     = 45
)

// FromMessage opens the obligation a message announces (see Detect): a refund for a failed payment or
// an initiated refund, or a subscription for a mandate. It returns the obligation and whether it was
// new. A message about a refund the household already expects (same reference, or same amount and
// merchant) updates that one instead (a later due date wins); the same message twice is one
// obligation (dedupe by raw event or reference).
func FromMessage(ctx context.Context, q db.Q, m Message) (int64, bool, error) {
	sig, ok := Detect(m.Text)
	if !ok {
		return 0, false, nil
	}
	if m.AmountPaise > 0 {
		sig.AmountPaise = m.AmountPaise
	}
	if c := strings.TrimSpace(m.Counterparty); c != "" {
		sig.Counterparty = c
	}
	if m.Reference != "" {
		sig.Reference = strings.ToUpper(m.Reference)
	}
	day := today(m.ReceivedAt)
	var amount *int64
	if sig.AmountPaise > 0 {
		amount = &sig.AmountPaise
	}
	member := m.MemberID
	raw := m.RawEventID
	if sig.Kind == SignalMandate {
		return fromMandate(ctx, q, m, sig, day, amount)
	}

	due := day.AddDate(0, 0, failedRefundDays)
	if sig.Kind == SignalRefund {
		due = AddWorkingDays(day, initiatedRefundDays)
	}
	// The refund the household already expects?
	if id, ok, err := existingRefund(ctx, q, m.HouseholdID, member, sig, day); err != nil || ok {
		if err == nil {
			_, err = q.Exec(ctx, `UPDATE obligation SET due_by = GREATEST(due_by, $2::date),
				escalation = escalation || jsonb_build_object('also_reported_by', $3::bigint)
				WHERE id = $1`, id, due, raw)
		}
		return id, false, err
	}
	key := fmt.Sprintf("refund:raw:%d", raw)
	if sig.Reference != "" {
		key = "refund:ref:" + sig.Reference
	}
	title := "Refund"
	if sig.Counterparty != "" {
		title += " from " + sig.Counterparty
	}
	if amount != nil {
		title += ": " + splitwise.Rupees(*amount)
	}
	if sig.Kind == SignalFailed {
		title += " (failed payment)"
	}
	mt := Matcher{Direction: "credit", CounterpartyWords: Words(sig.Counterparty), Reference: sig.Reference,
		RegistryID: m.RegistryID, OpenEnded: true}
	if len(mt.CounterpartyWords) > 0 || sig.Reference != "" {
		// A refund may come back to any account the member uses; the name says which credit it is.
		mt.RegistryID = nil
	}
	return Open(ctx, q, Obligation{HouseholdID: m.HouseholdID, MemberID: &member, Kind: Refund, Title: title,
		ExpectedPaise: amount, DueFrom: &day, DueBy: &due, Counterparty: sig.Counterparty, Matcher: mt.Map(),
		OpenedBy: "system", SourceRawEvent: &raw, DedupeKey: key})
}

// existingRefund finds an open refund the signal is about: the same reference, else the same amount
// and an agreeing merchant name, opened in the last refundMergeDays.
func existingRefund(ctx context.Context, q db.Q, hh, member int64, sig Signal, day time.Time) (int64, bool, error) {
	rows, err := q.Query(ctx, `SELECT `+rowCols+` FROM obligation
		WHERE household_id = $1 AND kind = 'refund' AND status IN ('open','escalated')
		  AND (member_id IS NULL OR member_id = $2) AND created_at >= $3 ORDER BY id`,
		hh, member, day.AddDate(0, 0, -refundMergeDays))
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	var found int64
	for rows.Next() {
		o, err := scanRow(rows)
		if err != nil {
			return 0, false, err
		}
		if sig.Reference != "" && strings.EqualFold(o.matcher.Reference, sig.Reference) {
			found = o.id
			break
		}
		sameAmount := sig.AmountPaise > 0 && o.expected != nil && *o.expected == sig.AmountPaise
		sameName := sig.Counterparty != "" && match.TextScore(o.counterparty, sig.Counterparty) > 0
		if sameAmount && sameName && found == 0 {
			found = o.id
		}
	}
	return found, found != 0, rows.Err()
}

var merchantNoise = regexp.MustCompile(`[^a-z0-9@.]+`)

// merchantKey is capture.MerchantKey (the VPA, else the squashed name), so a mandate's subscription
// recognises the charges capture records.
func merchantKey(counterparty, vpa string) string {
	if v := strings.ToLower(strings.TrimSpace(vpa)); strings.Contains(v, "@") {
		return "vpa:" + v
	}
	n := merchantNoise.ReplaceAllString(strings.ToLower(counterparty), "")
	if n == "" {
		return ""
	}
	return "name:" + n
}

// fromMandate opens a subscription for an e-mandate, AutoPay or standing instruction, expecting the
// next charge on the date the message gives, else a period after it.
func fromMandate(ctx context.Context, q db.Q, m Message, sig Signal, day time.Time, amount *int64) (int64, bool, error) {
	mk := merchantKey(sig.Counterparty, m.VPA)
	mt := Matcher{Direction: "debit", RegistryID: m.RegistryID, CounterpartyWords: Words(sig.Counterparty), MerchantKey: mk,
		AmountTolerancePct: subPricePct, Recurrence: sig.Recurrence}
	if len(mt.CounterpartyWords) == 0 && mk == "" && m.RegistryID == nil {
		return 0, false, nil // nothing would ever recognise the charges
	}
	open, err := loadOpen(ctx, q, m.HouseholdID, Subscription)
	if err != nil {
		return 0, false, err
	}
	probe := debit{Entry: Entry{Paise: -sig.AmountPaise, Text: sig.Counterparty, MerchantKey: mk}}
	if m.RegistryID != nil {
		probe.RegistryID = *m.RegistryID
	}
	if sig.AmountPaise == 0 {
		probe.Paise = 0
	}
	for _, o := range open {
		if (mk != "" && o.matcher.MerchantKey == mk) || (sig.AmountPaise > 0 && covered([]row{o}, probe)) {
			return o.id, false, nil
		}
	}
	next := nextPeriod(day, sig.Recurrence)
	if sig.NextDate != nil && !sig.NextDate.Before(day) {
		next = *sig.NextDate
	}
	key := fmt.Sprintf("subscription:raw:%d", m.RawEventID)
	if mk != "" {
		key = "subscription:mandate:" + mk
	}
	name := nameOr(sig.Counterparty, "Autopay")
	title := "Subscription: " + name
	if amount != nil {
		title += ", " + splitwise.Rupees(*amount)
	}
	member, raw := m.MemberID, m.RawEventID
	return Open(ctx, q, Obligation{HouseholdID: m.HouseholdID, MemberID: &member, Kind: Subscription, Title: title,
		ExpectedPaise: amount, DueBy: &next, Counterparty: sig.Counterparty, Matcher: mt.Map(), OpenedBy: "system",
		SourceRawEvent: &raw, DedupeKey: key})
}
