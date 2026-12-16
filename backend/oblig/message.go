package oblig

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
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
	if off, err := mandateOff(ctx, q, m); off || err != nil {
		return 0, false, err // a mandate revoked or paused: marked on the mandate list
	}
	sig, ok := Detect(m.Text)
	confirmedBy := int64(0) // the debit that shows money left, for a failure that doesn't say so
	if !ok {
		if !failedOnly(m.Text) {
			return 0, false, nil
		}
		sig = Signal{Kind: SignalFailed, Reference: refOf(m.Text), Counterparty: counterpartyOf(m.Text)}
		if mm := amountRe.FindStringSubmatch(m.Text); mm != nil {
			sig.AmountPaise, _ = parsePaise(mm[1])
		}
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
	if !ok {
		// The message says the payment failed but not that money left: it did if the household
		// already has the debit (same reference, or the same amount just before the failure).
		id, err := debitBefore(ctx, q, m.HouseholdID, sig, m.ReceivedAt)
		if err != nil || id == 0 {
			return 0, false, err
		}
		confirmedBy = id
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

	if amount != nil && *amount < minRefundPaise && sig.Kind != SignalMandate {
		return 0, false, nil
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
				WHERE id = $1 AND status IN ('open','escalated')`, id, due, raw)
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
	id, isNew, err := Open(ctx, q, Obligation{HouseholdID: m.HouseholdID, MemberID: &member, Kind: Refund, Title: title,
		ExpectedPaise: amount, DueFrom: &day, DueBy: &due, Counterparty: sig.Counterparty, Matcher: mt.Map(),
		OpenedBy: "system", SourceRawEvent: &raw, DedupeKey: key})
	if err != nil || !isNew {
		return id, isNew, err
	}
	if confirmedBy != 0 {
		// The failure notice backs the debit it is about (it shows on the payment's sources).
		if _, err := q.Exec(ctx, `INSERT INTO proposal_evidence (proposal_id, raw_event_id, household_id, kind)
			VALUES ($1, $2, $3, 'refund_notice') ON CONFLICT DO NOTHING`, confirmedBy, raw, m.HouseholdID); err != nil {
			return id, isNew, err
		}
	}
	if sig.Kind == SignalFailed {
		err = refundWatchCard(ctx, q, m.HouseholdID, member, id, sig, amount, due)
	}
	return id, isNew, err
}

// KindRefundWatch is the flag kind on the card a failed payment opens (agent card payload "flag").
const KindRefundWatch = "refund_watch"

// refundWatchCard tells the member a failed payment took money and that the refund is being watched.
// It is an agent question card (tap "It's back" or "OK", or answer in words), so the agent can
// take a reply; Reply handles the flag's options without a model.
func refundWatchCard(ctx context.Context, q db.Q, hh, member, obligID int64, sig Signal, amount *int64, due time.Time) error {
	who := nameOr(sig.Counterparty, "the payee")
	title := fmt.Sprintf("Payment to %s failed, but %s left", who, amountText(amount))
	if amount == nil {
		title = fmt.Sprintf("Payment to %s failed after money left", who)
	}
	body := fmt.Sprintf("I'm watching for it to come back by %s and will close this when the credit lands. "+
		"If it doesn't, I'll draft a follow-up for you.", due.Format("2 Jan"))
	key := fmt.Sprintf("refund_watch:%d", obligID)
	_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "agent_question",
		DedupeKey: fmt.Sprintf("agent:%d:%s", member, key), Title: title,
		Payload: map[string]any{"body": body, "key": key, "options": []string{RefundBackOption, "OK"},
			"flag": map[string]any{"kind": KindRefundWatch, "obligation_id": obligID}}})
	return err
}

// RefundBackOption is the refund watch card's "the money is already back" answer.
const RefundBackOption = "It's back already"

// failedOnly: the text says a payment failed without saying money left, and doesn't give a reason
// that means nothing could have (no balance, wrong PIN, limit).
func failedOnly(text string) bool {
	if conditionalRe.MatchString(text) && !cardCreditRe.MatchString(text) && !notYetRe.MatchString(text) &&
		(failedRe.MatchString(text) || strings.Contains(strings.ToLower(text), "not completed")) {
		return true // "failed / not completed ... if debited, refunded": only with the debit on record
	}
	return failedRe.MatchString(text) && !moneyLeftRe.MatchString(text) && !nothingLeftRe.MatchString(text) &&
		!mandateRe.MatchString(text) && !(doneRe.MatchString(text) && !strings.Contains(strings.ToLower(text), "will be"))
}

var nothingLeftRe = regexp.MustCompile(`(?i)\b(?:insufficient|low\s+balance|incorrect|wrong|invalid|exceed(?:s|ed)?|limit|expired|blocked|otp)\b`)

func refOf(text string) string {
	if m := refRe.FindStringSubmatch(text); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// debitBefore is the one debit the household recorded that a failure notice is about: the same
// reference (from 3 days before), else the same amount in the 30 minutes before the notice with a
// payee name that agrees (when both have one). 0 when none, or more than one, fits.
func debitBefore(ctx context.Context, q db.Q, hh int64, sig Signal, at time.Time) (int64, error) {
	if sig.Reference != "" {
		var id int64
		err := q.QueryRow(ctx, `SELECT id FROM txn_proposal WHERE household_id = $1 AND direction = 'debit'
			AND status <> 'rejected' AND dedupe_key LIKE 'R|' || $2 || '|%' AND occurred_at BETWEEN $3 AND $4
			ORDER BY id LIMIT 1`, hh, sig.Reference, at.Add(-72*time.Hour), at.Add(time.Hour)).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !isNoRows(err) {
			return 0, err
		}
	}
	if sig.AmountPaise == 0 {
		return 0, nil
	}
	rows, err := q.Query(ctx, `SELECT id, COALESCE(counterparty, '') FROM txn_proposal WHERE household_id = $1
		AND direction = 'debit' AND status <> 'rejected' AND amount_paise = $2 AND occurred_at BETWEEN $3 AND $4
		ORDER BY id LIMIT 3`, hh, sig.AmountPaise, at.Add(-30*time.Minute), at.Add(time.Minute))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var found []int64
	for rows.Next() {
		var id int64
		var party string
		if err := rows.Scan(&id, &party); err != nil {
			return 0, err
		}
		if sig.Counterparty != "" && party != "" && match.TextScore(party, sig.Counterparty) == 0 {
			continue
		}
		found = append(found, id)
	}
	if err := rows.Err(); err != nil || len(found) != 1 {
		return 0, err
	}
	return found[0], nil
}

// existingRefund finds an open refund the signal is about: the same reference, else the same amount
// and an agreeing merchant name, opened in the last refundMergeDays.
func existingRefund(ctx context.Context, q db.Q, hh, member int64, sig Signal, day time.Time) (int64, bool, error) {
	rows, err := q.Query(ctx, `SELECT `+rowCols+` FROM obligation
		WHERE household_id = $1 AND kind = 'refund' AND status <> 'cancelled'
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
		// A bank's own notice names the bank, not the merchant: same amount is enough then.
		sameName := sig.Counterparty != "" && match.TextScore(o.counterparty, sig.Counterparty) > 0 ||
			bankNameRe.MatchString(sig.Counterparty) || bankNameRe.MatchString(o.counterparty)
		if sameAmount && sameName && found == 0 {
			found = o.id
		}
	}
	return found, found != 0, rows.Err()
}

var bankNameRe = regexp.MustCompile(`(?i)\bbank\b|^(hdfc|icici|sbi|axis|kotak|idfc|yes|indusind)\b`)

// minRefundPaise: a refund under ₹10 isn't worth a card or a watch.
const minRefundPaise = 1000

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
	id, isNew, err := mandateSubscription(ctx, q, m, sig, day, amount)
	if err != nil {
		return id, isNew, err
	}
	// Every mandate seen goes on the household's autopay list, with the subscription it pays.
	member, raw := m.MemberID, m.RawEventID
	var obl *int64
	if id != 0 {
		obl = &id
	}
	_, err = RecordMandate(ctx, q, Mandate{HouseholdID: m.HouseholdID, MemberID: &member, RegistryID: m.RegistryID,
		Payee: sig.Counterparty, MerchantKey: merchantKey(sig.Counterparty, m.VPA), Kind: mandateKind(m.Text),
		AmountPaise: amount, Recurrence: sig.Recurrence, Seen: m.ReceivedAt, Charged: mandateChargedRe.MatchString(m.Text),
		ObligationID: obl, RawEventID: &raw})
	return id, isNew, err
}

func mandateSubscription(ctx context.Context, q db.Q, m Message, sig Signal, day time.Time, amount *int64) (int64, bool, error) {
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
