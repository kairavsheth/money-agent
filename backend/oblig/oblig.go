// Package oblig keeps obligations: money the household expects to move later (spec, Context model).
// Each has an expected amount, a due window, a counterparty, a matcher that closes it and an
// escalation plan. This file is the shared way to open one; matching and escalation live beside it.
package oblig

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Kinds (the obligation.kind check).
const (
	Refund        = "refund"
	CardBill      = "card_bill"
	Settlement    = "settlement"
	Reimbursement = "reimbursement"
	Subscription  = "subscription"
	ReturnWindow  = "return_window"
)

// Obligation is one to open. DedupeKey makes Open idempotent: the same key in a household is the same
// obligation (e.g. "refund:booking:<id>", "card_bill:<registry id>:<due date>").
type Obligation struct {
	HouseholdID    int64
	MemberID       *int64 // who is nudged; nil: the household admin
	Kind           string
	Title          string
	ExpectedPaise  *int64
	DueFrom        *time.Time
	DueBy          *time.Time
	Counterparty   string
	ContactID      *int64
	ContextID      *int64
	Matcher        map[string]any // how a ledger entry closes it; see Match
	OpenedBy       string         // system | agent | user
	SourceRawEvent *int64
	DedupeKey      string
}

// ErrInvalid: the obligation can't be opened as given.
var ErrInvalid = errors.New("invalid obligation")

// Open creates the obligation unless one with the same dedupe key exists, and returns its id and
// whether it was new.
func Open(ctx context.Context, q db.Q, o Obligation) (int64, bool, error) {
	switch o.Kind {
	case Refund, CardBill, Settlement, Reimbursement, Subscription, ReturnWindow:
	default:
		return 0, false, ErrInvalid
	}
	if o.OpenedBy == "" {
		o.OpenedBy = "system"
	}
	if o.Matcher == nil {
		o.Matcher = map[string]any{}
	}
	m, err := json.Marshal(o.Matcher)
	if err != nil {
		return 0, false, err
	}
	var key *string
	if o.DedupeKey != "" {
		key = &o.DedupeKey
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO obligation (household_id, member_id, kind, title, expected_paise, due_from, due_by,
		counterparty, contact_id, context_id, matcher, opened_by, source_raw_event_id, dedupe_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10, $11, $12, $13, $14)
		ON CONFLICT (household_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING RETURNING id`,
		o.HouseholdID, o.MemberID, o.Kind, o.Title, o.ExpectedPaise, o.DueFrom, o.DueBy, o.Counterparty,
		o.ContactID, o.ContextID, m, o.OpenedBy, o.SourceRawEvent, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `SELECT id FROM obligation WHERE household_id = $1 AND dedupe_key = $2`, o.HouseholdID, o.DedupeKey).Scan(&id)
		return id, false, err
	}
	return id, err == nil, err
}

// Cancel closes an obligation that is no longer expected (status cancelled).
func Cancel(ctx context.Context, q db.Q, hh, id int64) error {
	_, err := q.Exec(ctx, `UPDATE obligation SET status = 'cancelled', closed_at = now()
		WHERE household_id = $1 AND id = $2 AND status IN ('open','escalated')`, hh, id)
	return err
}

// Inbox kinds obligations escalate to (migration 007).
const (
	KindCardBillDue       = "card_bill_due"          // 5 and 1 days before, overdue, only the minimum paid
	KindSubscriptionAlert = "subscription_alert"     // missed charge, price change
	KindRefundOverdue     = "refund_overdue"         // with a drafted follow-up email and dispute steps
	KindReimbursement     = "reimbursement_followup" // weekly once due
)
