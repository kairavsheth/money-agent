package booking

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// RefundDays is how long a refund is given when the cancellation names no timeline.
const RefundDays = 7

// Booking is a stored booking, as the API shows it.
type Booking struct {
	ID           int64   `json:"id"`
	Kind         string  `json:"kind"`
	Provider     *string `json:"provider"`
	PNR          *string `json:"pnr"`
	StartsOn     *string `json:"starts_on"`
	EndsOn       *string `json:"ends_on"`
	Origin       *string `json:"origin"`
	Destination  *string `json:"destination"`
	AmountPaise  *int64  `json:"amount_paise"`
	Terms        *string `json:"cancellation_terms"`
	Status       string  `json:"status"`
	RefundPaise  *int64  `json:"refund_paise"`
	ContextID    *int64  `json:"context_id"`
	ObligationID *int64  `json:"obligation_id"`
	ReadBy       string  `json:"read_by"`
}

// List returns the bookings q may see (under row-level security: the member's own), newest trip first.
func List(ctx context.Context, q db.Q) ([]Booking, error) {
	rows, err := q.Query(ctx, `SELECT id, kind, provider, pnr, to_char(starts_on, 'YYYY-MM-DD'), to_char(ends_on, 'YYYY-MM-DD'),
		origin, destination, amount_paise, cancellation_terms, status, refund_paise, context_id, obligation_id, read_by
		FROM booking ORDER BY starts_on DESC NULLS LAST, id DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Booking])
	if out == nil {
		out = []Booking{}
	}
	return out, err
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Saved is what storing one email's reading did.
type Saved struct {
	BookingID    int64
	New          bool  // a booking that wasn't known
	Cancelled    bool  // the booking was cancelled by this email
	ObligationID int64 // the refund obligation (cancellations)
}

// Save stores one email's reading: a confirmation becomes a booking (once per reference); a
// cancellation marks its booking cancelled and opens a refund obligation for the member. sentAt is
// when the email was sent (the refund clock starts then). q must be the owner role.
func Save(ctx context.Context, q db.Q, hh, member, rawEventID int64, sentAt time.Time, x *Extracted, readBy string) (Saved, error) {
	var s Saved
	if x == nil || x.PNR == "" {
		return s, fmt.Errorf("booking: nothing to save")
	}
	if !x.Cancellation {
		if x.Kind == "" {
			return s, fmt.Errorf("booking: unknown kind")
		}
		err := q.QueryRow(ctx, `INSERT INTO booking (household_id, member_id, raw_event_id, kind, provider, pnr, starts_on, ends_on,
			origin, destination, amount_paise, cancellation_terms, read_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (household_id, kind, lower(pnr)) WHERE pnr IS NOT NULL DO NOTHING RETURNING id`,
			hh, member, rawEventID, x.Kind, strp(x.Provider), x.PNR, x.StartsOn, x.EndsOn, strp(x.Origin),
			strp(x.Destination), x.AmountPaise, strp(x.Terms), readBy).Scan(&s.BookingID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = q.QueryRow(ctx, `SELECT id FROM booking WHERE household_id = $1 AND kind = $2 AND lower(pnr) = lower($3)`,
				hh, x.Kind, x.PNR).Scan(&s.BookingID)
			return s, err
		}
		s.New = err == nil
		return s, err
	}

	// A cancellation: the booking with that reference (the same provider first).
	var (
		status    string
		provider  *string
		amount    *int64
		contextID *int64
		bookingOf *int64
	)
	err := q.QueryRow(ctx, `SELECT id, status, provider, amount_paise, context_id, member_id FROM booking
		WHERE household_id = $1 AND lower(pnr) = lower($2)
		ORDER BY (lower(coalesce(provider, '')) = lower($3)) DESC, id LIMIT 1 FOR UPDATE`, hh, x.PNR, x.Provider).
		Scan(&s.BookingID, &status, &provider, &amount, &contextID, &bookingOf)
	if errors.Is(err, pgx.ErrNoRows) {
		// Cancelled before we saw it booked: keep what the cancellation says.
		kind := x.Kind
		if kind == "" {
			kind = "other"
		}
		err = q.QueryRow(ctx, `INSERT INTO booking (household_id, member_id, raw_event_id, kind, provider, pnr, starts_on, ends_on,
			origin, destination, amount_paise, status, read_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'booked', $12) RETURNING id`,
			hh, member, rawEventID, kind, strp(x.Provider), x.PNR, x.StartsOn, x.EndsOn, strp(x.Origin),
			strp(x.Destination), x.AmountPaise, readBy).Scan(&s.BookingID)
		status, provider, amount, s.New = "booked", strp(x.Provider), x.AmountPaise, true
	}
	if err != nil {
		return s, err
	}
	if bookingOf != nil {
		member = *bookingOf // the refund is the booker's
	}
	if status != "cancelled" {
		s.Cancelled = true
		if _, err := q.Exec(ctx, `UPDATE booking SET status = 'cancelled', cancelled_at = now(), cancel_raw_event_id = $2,
			refund_paise = $3 WHERE id = $1`, s.BookingID, rawEventID, x.RefundPaise); err != nil {
			return s, err
		}
	}

	expected := x.RefundPaise
	if expected == nil {
		expected = amount
	}
	sent := time.Date(sentAt.Year(), sentAt.Month(), sentAt.Day(), 0, 0, 0, 0, time.UTC)
	due := sent.AddDate(0, 0, RefundDays)
	switch {
	case x.RefundBy != nil:
		due = *x.RefundBy
	case x.RefundWithinDays > 0:
		due = sent.AddDate(0, 0, x.RefundWithinDays)
	}
	who := x.Provider
	if provider != nil && *provider != "" {
		who = *provider
	}
	matcher := map[string]any{"direction": "credit", "counterparty_words": Words(who)}
	if expected != nil {
		matcher["amount_paise"] = *expected
	}
	title := fmt.Sprintf("Refund from %s for booking %s", who, x.PNR)
	if expected != nil {
		title = fmt.Sprintf("Refund of %s from %s for booking %s", splitwise.Rupees(*expected), who, x.PNR)
	}
	id, _, err := oblig.Open(ctx, q, oblig.Obligation{HouseholdID: hh, MemberID: &member, Kind: oblig.Refund, Title: title,
		ExpectedPaise: expected, DueFrom: &sent, DueBy: &due, Counterparty: who, ContextID: contextID, Matcher: matcher,
		OpenedBy: "system", SourceRawEvent: &rawEventID, DedupeKey: fmt.Sprintf("refund:booking:%d", s.BookingID)})
	if err != nil {
		return s, err
	}
	s.ObligationID = id
	_, err = q.Exec(ctx, `UPDATE booking SET obligation_id = $2 WHERE id = $1`, s.BookingID, id)
	return s, err
}

// Words are the provider's meaningful words, for matching the refund's narration.
func Words(s string) []string {
	out := []string{}
	for w := range match.Tokens(s) {
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

// Stats is one run of Process.
type Stats struct {
	Checked   int `json:"checked"`
	Bookings  int `json:"bookings"`
	Cancelled int `json:"cancelled"`
	ByModel   int `json:"by_model"`
	Waiting   int `json:"waiting"` // the model failed for a reason that may pass; tried again next tick
}

type pending struct {
	rawEvent, member int64
	kind, sender     string
	text             string
	sent             time.Time
}

// Process reads the household's emails that are not statements and have not been read for
// bookings yet: templates first, then (when llm is set, and the email is 'other' or talks about a
// reservation) the email_extract task. Every email is read once. The model is called outside any
// transaction.
func Process(ctx context.Context, pool *pgxpool.Pool, hh int64, llm LLM, limit int) (Stats, error) {
	var st Stats
	rows, err := pool.Query(ctx, `SELECT m.raw_event_id, m.member_id, m.kind, coalesce(nullif(m.header_from, ''), r.sender, ''),
		r.body_redacted, coalesce(m.sent_at, r.received_at)
		FROM email_message m JOIN raw_event r ON r.id = m.raw_event_id
		WHERE m.household_id = $1 AND m.kind IN ('alert','other')
		  AND NOT EXISTS (SELECT 1 FROM booking_email_check b WHERE b.raw_event_id = m.raw_event_id)
		ORDER BY m.created_at, m.raw_event_id LIMIT $2`, hh, limit)
	if err != nil {
		return st, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pending, error) {
		var p pending
		err := r.Scan(&p.rawEvent, &p.member, &p.kind, &p.sender, &p.text, &p.sent)
		return p, err
	})
	if err != nil {
		return st, err
	}
	for _, p := range list {
		x, readBy, outcome := Extract(p.sender, p.text), "template", "none"
		if x == nil && llm != nil && (p.kind == "other" || LooksLikeBooking(p.text)) {
			x, err = llm.ExtractBooking(ctx, hh, p.rawEvent, p.sender, p.text)
			readBy = "model"
			if err != nil && !errors.Is(err, router.ErrNeedsOwner) {
				st.Waiting++
				continue
			}
			if err != nil {
				outcome = "model_failed"
			}
			if x != nil {
				st.ByModel++
			}
		}
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			var bid *int64
			if x != nil {
				s, err := Save(ctx, tx, hh, p.member, p.rawEvent, p.sent, x, readBy)
				if err != nil {
					return err
				}
				bid, outcome = &s.BookingID, "booking"
				if x.Cancellation {
					outcome = "cancellation"
				}
				if s.New && !x.Cancellation {
					st.Bookings++
				}
				if s.Cancelled {
					st.Cancelled++
				}
			}
			_, err := tx.Exec(ctx, `INSERT INTO booking_email_check (raw_event_id, household_id, outcome, booking_id)
				VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, p.rawEvent, hh, outcome, bid)
			return err
		})
		if err != nil {
			return st, err
		}
		st.Checked++
	}
	return st, nil
}
