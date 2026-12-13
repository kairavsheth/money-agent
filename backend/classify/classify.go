// Package classify is the one pass that reads each new message (SMS, notification, email) once and
// hands what it says to the package that keeps it: card statements and reward points (cardstmt),
// bills and deadlines (found), order, invoice and bill emails (orders), and health-insurance claim
// updates (medical). One cursor over raw_event
// (raw_event_scan, migration 270) replaces the three each kept before, so a message is read once, in
// id order, and a backfill's older messages are read too.
//
// Refunds, failed payments, mandates and trial/price notices (oblig.FromMessage, FromNotice) stay at
// ingest: they need the phone's parsed amount and payee, which raw_event does not keep, and their
// cards should reach the member at once rather than on the next tick.
package classify

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/cardstmt"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/found"
	"github.com/kairavsheth/money-agent/backend/medical"
	"github.com/kairavsheth/money-agent/backend/orders"
)

// Batch: messages read per pass (the cursor moves on; the next tick reads the rest).
const Batch = 500

// Event is one stored message as the readers see it.
type Event struct {
	ID        int64
	Member    *int64
	Source    string // sms | notification | email | gmail
	Sender    string // SMS header, notification app, or the email's stored sender
	From      string // the email's From (header, then sender, then envelope); the sender otherwise
	Subject   string
	EmailKind string // email_message.kind: alert | other | statement; "" when not an email
	Text      string // redacted
	Received  time.Time
	Sent      time.Time // the email's Date; Received otherwise
}

// Verdict is everything the readers found in one message. Nil: that reader found nothing.
type Verdict struct {
	Card  *cardstmt.Notice
	Found *found.Notice
	Order *orders.Order
	Claim *medical.Notice // a health-insurance claim update (L1)
}

// NotPayment: the message is a notice (card statement, points, bill or deadline) and states no payment.
func (v Verdict) NotPayment() bool { return v.Card != nil || v.Found != nil }

// Classify runs every reader over one message. Pure: no database.
func Classify(e Event) Verdict {
	var v Verdict
	if e.Source != "gmail" {
		if n, ok := cardstmt.Read(e.Text, e.Sender, e.Received); ok {
			v.Card = &n
		}
	}
	if n, ok := found.Read(e.From, e.Text, e.Sent); ok {
		v.Found = &n
	}
	if n, ok := medical.Read(e.From, e.Subject+"\n"+e.Text, e.Sent); ok {
		v.Claim = &n
	}
	if e.EmailKind == "other" {
		o := orders.Read(e.From, e.Subject, e.Text)
		v.Order = &o
	}
	return v
}

// Result counts one pass.
type Result struct {
	Read   int             `json:"read"`
	Cards  cardstmt.Result `json:"cards"`
	Found  found.Result    `json:"found"`
	Orders orders.Stats    `json:"orders"`
	Claims medical.Result  `json:"claims"`
}

// Run reads the household's new messages once and keeps what each says, then runs the card
// notices' follow-ups (late card links, points warnings). q is the system (owner) role. Idempotent.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	var last int64
	if err := q.QueryRow(ctx, `INSERT INTO raw_event_scan (household_id) VALUES ($1)
		ON CONFLICT (household_id) DO UPDATE SET household_id = EXCLUDED.household_id RETURNING last_raw_event_id`, hh).Scan(&last); err != nil {
		return res, err
	}
	rows, err := q.Query(ctx, `SELECT r.id, r.member_id, r.source, COALESCE(r.sender, ''),
		COALESCE(NULLIF(m.header_from, ''), r.sender, m.envelope_from, ''), COALESCE(m.subject, ''), COALESCE(m.kind, ''),
		r.body_redacted, r.received_at, COALESCE(m.sent_at, r.received_at)
		FROM raw_event r LEFT JOIN email_message m ON m.raw_event_id = r.id
		WHERE r.household_id = $1 AND r.id > $2 AND r.source IN ('sms','notification','email','gmail')
		ORDER BY r.id LIMIT $3`, hh, last, Batch)
	if err != nil {
		return res, err
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		return e, r.Scan(&e.ID, &e.Member, &e.Source, &e.Sender, &e.From, &e.Subject, &e.EmailKind, &e.Text, &e.Received, &e.Sent)
	})
	if err != nil {
		return res, err
	}
	for _, e := range evs {
		last = e.ID
		res.Read++
		if err := keep(ctx, q, hh, e, Classify(e), now, &res); err != nil {
			return res, err
		}
	}
	res.Cards.Read, res.Found.Read = res.Read, res.Read
	if len(evs) > 0 {
		if _, err := q.Exec(ctx, `UPDATE raw_event_scan SET last_raw_event_id = $2, updated_at = now() WHERE household_id = $1`,
			hh, last); err != nil {
			return res, err
		}
	}
	return res, cardstmt.After(ctx, q, hh, now, &res.Cards)
}

func keep(ctx context.Context, q db.Q, hh int64, e Event, v Verdict, now time.Time, res *Result) error {
	if v.Card != nil {
		if err := cardstmt.Keep(ctx, q, hh, e.ID, e.Member, e.Source, e.Received, *v.Card, &res.Cards); err != nil {
			return err
		}
	}
	if v.Found != nil && e.Member != nil {
		if err := found.Keep(ctx, q, hh, e.ID, *e.Member, *v.Found, now, &res.Found); err != nil {
			return err
		}
	}
	if v.Claim != nil {
		raw := e.ID
		res.Claims.Notices++
		if err := medical.File(ctx, q, hh, e.Member, *v.Claim, &raw, now, &res.Claims); err != nil {
			return err
		}
	}
	if v.Order != nil && e.Member != nil {
		if err := orders.Keep(ctx, q, hh, e.ID, *e.Member, e.Sent, *v.Order, &res.Orders); err != nil {
			return err
		}
	}
	return nil
}
