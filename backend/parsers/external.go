package parsers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
)

// SMSItem is what the external processor sees of a message no template read: the redacted text
// the model would have seen, nothing more.
type SMSItem struct {
	RawEventID int64     `json:"raw_event_id"`
	Sender     string    `json:"sender"`
	Text       string    `json:"text"`
	ReceivedAt time.Time `json:"received_at"`
	Channel    string    `json:"channel"`
}

func smsSubject(rawEventID int64) string { return fmt.Sprintf("raw_event:%d", rawEventID) }

// ErrNotWaiting: the message isn't waiting for an external reading (read already, or released).
var ErrNotWaiting = errors.New("parsers: this message isn't waiting for an external reading")

// ExternalReading is an external answer checked and turned into a reading by the model router's
// rules (router.ExternalSMS): nil Parsed means not a transaction.
type ExternalReading struct {
	Parsed     *capture.Parsed
	Confidence float64
}

// FileExternal files an external reading of a message set aside by the fallback: through the
// same path as a model's reading (amount checked against the text, a template drafted, proposed,
// never auto-posted). GiveUp hands the message back to the model fallback instead.
func FileExternal(ctx context.Context, q db.Q, hh, rawEventID int64, r *ExternalReading, giveUp bool, now time.Time) (Stats, error) {
	var st Stats
	var a attempt
	var state string
	err := q.QueryRow(ctx, `SELECT pa.raw_event_id, pa.member_id, pa.device_id, pa.attempts, pa.state, COALESCE(r.sender, ''), r.body_redacted,
			r.received_at, r.source
		FROM parse_attempt pa JOIN raw_event r ON r.id = pa.raw_event_id
		WHERE pa.household_id = $1 AND pa.raw_event_id = $2 FOR UPDATE OF pa`, hh, rawEventID).
		Scan(&a.evID, &a.member, &a.device, &a.attempts, &state, &a.sender, &a.text, &a.receivedAt, &a.channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrNotWaiting
	}
	if err != nil {
		return st, err
	}
	if state != "external" {
		return st, ErrNotWaiting
	}
	set := func(state, msg string) error {
		_, err := q.Exec(ctx, `UPDATE parse_attempt SET state = $2, attempts = attempts + 1, last_error = NULLIF($3, ''), updated_at = $4
			WHERE raw_event_id = $1`, a.evID, state, msg, now)
		return err
	}
	if giveUp {
		// Back to the fallback, which will try the models (the lane no longer takes it once released;
		// until then it is retried as pending only after the rest).
		_, err := q.Exec(ctx, `UPDATE parse_attempt SET state = 'pending', last_error = 'the backfill processor gave it back', updated_at = $2
			WHERE raw_event_id = $1`, a.evID, now)
		return st, err
	}
	if r == nil || r.Parsed == nil {
		st.NotTxn++
		if Notice(a.text) {
			if _, err := LinkNotice(ctx, q, hh, a.evID, a.text, a.receivedAt); err != nil {
				return st, err
			}
		}
		return st, set("not_txn", "")
	}
	if msg := validate(a.text, *r.Parsed); msg != "" {
		return st, fmt.Errorf("%w: %s", ErrRejected, msg)
	}
	c := capture.Caller{HouseholdID: hh, MemberID: a.member}
	if a.device != nil {
		c.DeviceID = *a.device
	}
	src := capture.Source{RawEventID: a.evID, Sender: a.sender, ReceivedAt: a.receivedAt, DeviceID: a.device, Channel: a.channel}
	if err := file(ctx, q, a, c, src, *r.Parsed, r.Confidence, now, &st); err != nil {
		return st, err
	}
	st.LLM++
	return st, set("parsed", "")
}

// ErrRejected: an external reading the text doesn't support.
var ErrRejected = errors.New("parsers: reading rejected")
