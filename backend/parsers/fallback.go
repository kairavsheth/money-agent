package parsers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/external"
)

// LLM reads one redacted message. It returns nil when the text is not a transaction. The model
// router provides it (router.SMSParser); the parser never sees a model name or key. The household
// and raw event id key the router's call log, so a member's later confirmation can score the reading.
type LLM interface {
	ParseTxn(ctx context.Context, householdID, rawEventID int64, sender, text string) (*capture.Parsed, float64, error)
}

// Labeler is an LLM that learns from the member's confirmations of its readings (the model router
// scores its models with them).
type Labeler interface {
	Label(ctx context.Context, householdID, rawEventID int64, sender, text string, p capture.Parsed, memberID *int64) error
}

const (
	maxAttempts = 3
	retryAfter  = 15 * time.Minute
	// An LLM parse always asks the member: its template has to earn promotion before anything it
	// reads may auto-post (the gate's minimum is far above this).
	llmConfidenceCap = 0.9
)

// Stats is what one fallback run did.
type Stats struct {
	Templates int `json:"by_template"`
	LLM       int `json:"by_llm"`
	Drafted   int `json:"templates_drafted"`
	NotTxn    int `json:"not_transactions"`
	Failed    int `json:"failed"`
	Waiting   int `json:"waiting"` // no LLM configured
	Asked     int `json:"asked"`   // model calls made (the run's limit)
	// External: old messages of a backfill set aside for the external processor (package external).
	External int `json:"external,omitempty"`
	// Notices: market mail matched to bank payments as context, or asked about (market.go).
	Notices NoticeStats `json:"notices"`
}

// Fallback reads the household's unparsed phone events and bank alert emails: active templates first, then the LLM. Each
// event is handled in its own transaction on the owner pool, so one bad message never holds the rest.
func Fallback(ctx context.Context, pool *pgxpool.Pool, hh int64, llm LLM, now time.Time, limit int) (Stats, error) {
	var st Stats
	var ts []Template
	var lane *external.Lane
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) (err error) {
		if lane, err = external.Open(ctx, tx, hh); err != nil {
			return
		}
		// Bank alert emails (email intake) are read the same way as phone events.
		if _, err = tx.Exec(ctx, `INSERT INTO parse_attempt (raw_event_id, household_id, member_id)
			SELECT m.raw_event_id, m.household_id, m.member_id FROM email_message m
			WHERE m.household_id = $1 AND m.kind = 'alert'
			  AND NOT EXISTS (SELECT 1 FROM parse_attempt pa WHERE pa.raw_event_id = m.raw_event_id)
			ON CONFLICT DO NOTHING`, hh); err != nil {
			return
		}
		if err = EnsureSeeds(ctx, tx); err != nil {
			return
		}
		ts, err = Active(ctx, tx)
		return
	}); err != nil {
		return st, err
	}
	if lb, ok := llm.(Labeler); ok {
		if err := label(ctx, pool, hh, lb, limit); err != nil {
			return st, err
		}
	}
	// limit caps model reads. Templates, notices and items set aside for the backfill processor cost
	// no model call, so they don't count, or a backfill's old mail would hold live SMS back for hours.
	// cheapCap only stops a run from looping forever.
	cheapCap := limit * 40
	for i := 0; st.Asked < limit && i < cheapCap; i++ {
		var done bool
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			var err error
			done, err = one(ctx, tx, hh, ts, llm, lane, now, &st)
			return err
		})
		if err != nil {
			return st, err
		}
		if done {
			break
		}
	}
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		ns, err := MatchNotices(ctx, tx, hh, now)
		st.Notices = ns
		return err
	}); err != nil {
		return st, err
	}
	return st, nil
}

type attempt struct {
	evID, member int64
	device       *int64
	attempts     int
	sender, text string
	channel      string
	receivedAt   time.Time
}

// one handles the oldest pending event; done when none is left.
func one(ctx context.Context, q db.Q, hh int64, ts []Template, llm LLM, lane *external.Lane, now time.Time, st *Stats) (bool, error) {
	var a attempt
	err := q.QueryRow(ctx, `SELECT pa.raw_event_id, pa.member_id, pa.device_id, pa.attempts, COALESCE(r.sender, ''), r.body_redacted, r.received_at, r.source
		FROM parse_attempt pa JOIN raw_event r ON r.id = pa.raw_event_id
		WHERE pa.household_id = $1 AND pa.state = 'pending' AND pa.updated_at <= $2
		ORDER BY r.source = 'email', pa.updated_at, pa.raw_event_id LIMIT 1 FOR UPDATE OF pa SKIP LOCKED`, hh, now).
		Scan(&a.evID, &a.member, &a.device, &a.attempts, &a.sender, &a.text, &a.receivedAt, &a.channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	set := func(state, msg string) error {
		at := now
		if state == "pending" {
			at = now.Add(retryAfter) // a model error: try again on a later run
		}
		if _, err := q.Exec(ctx, `UPDATE parse_attempt SET state = $2, attempts = attempts + 1, last_error = NULLIF($3, ''), updated_at = $4
			WHERE raw_event_id = $1`, a.evID, state, msg, at); err != nil {
			return err
		}
		if state == "parsed" || state == "not_txn" {
			// A "couldn't read" card from an earlier try is settled now.
			_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = $3
				WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`,
				hh, fmt.Sprintf("model_ask:sms_parse:raw_event:%d", a.evID), now)
			return err
		}
		return nil
	}
	c := capture.Caller{HouseholdID: hh, MemberID: a.member}
	if a.device != nil {
		c.DeviceID = *a.device
	}
	src := capture.Source{RawEventID: a.evID, Sender: a.sender, ReceivedAt: a.receivedAt, DeviceID: a.device, Channel: a.channel}

	if t, p, ok := MatchAny(ts, a.sender, a.text); ok && MarketMail(a.channel, a.sender) {
		if err := saveNotice(ctx, q, hh, a.member, a.evID, a.sender, a.text, p, a.receivedAt); err != nil {
			return false, err
		}
		st.NotTxn++
		return false, set("not_txn", "")
	} else if ok {
		src.ParserID, src.DocKind = &t.ID, capture.DocKind(p)
		if _, err := capture.Propose(ctx, q, c, src, p, 1, now); err != nil {
			return false, err
		}
		st.Templates++
		return false, set("parsed", "")
	}
	if Notice(a.text) {
		// Not a payment, but evidence for one (and a refund notice has opened a refund to expect).
		if _, err := LinkNotice(ctx, q, hh, a.evID, a.text, a.receivedAt); err != nil {
			return false, err
		}
		st.NotTxn++
		return false, set("not_txn", "")
	}
	handBack := false // the external processor gave this one back: the models read it
	if lane.Takes(a.receivedAt) {
		it, err := external.BySubject(ctx, q, hh, external.KindSMS, smsSubject(a.evID))
		if err != nil {
			return false, err
		}
		handBack = it != nil && it.State == external.StateReleased
	}
	if lane.Takes(a.receivedAt) && !handBack {
		// An old message of a backfill: the external processor reads it, not a model.
		if err := external.Enqueue(ctx, q, hh, lane, external.KindSMS, smsSubject(a.evID), SMSItem{
			RawEventID: a.evID, Sender: a.sender, Text: a.text, ReceivedAt: a.receivedAt, Channel: a.channel,
		}, ""); err != nil {
			return false, err
		}
		st.External++
		_, err := q.Exec(ctx, `UPDATE parse_attempt SET state = 'external', updated_at = $2 WHERE raw_event_id = $1`, a.evID, now)
		return false, err
	}
	if llm == nil {
		// Leave it pending, but look again only after the others.
		st.Waiting++
		_, err := q.Exec(ctx, `UPDATE parse_attempt SET updated_at = $2 WHERE raw_event_id = $1`, a.evID, now.Add(time.Second))
		return false, err
	}

	st.Asked++
	p, conf, err := llm.ParseTxn(ctx, hh, a.evID, a.sender, a.text)
	if err != nil {
		state := "pending"
		if a.attempts+1 >= maxAttempts {
			state = "failed"
			st.Failed++
		}
		return false, set(state, err.Error())
	}
	if p == nil {
		st.NotTxn++
		return false, set("not_txn", "")
	}
	if msg := validate(a.text, *p); msg != "" {
		st.Failed++
		return false, set("failed", "model output rejected: "+msg)
	}
	if err := file(ctx, q, a, c, src, *p, conf, now, st); err != nil {
		return false, err
	}
	st.LLM++
	return false, set("parsed", "")
}

// file proposes a reading that isn't a template's (a model's or the external processor's): it
// drafts a template from it and never lets it auto-post.
func file(ctx context.Context, q db.Q, a attempt, c capture.Caller, src capture.Source, p capture.Parsed, conf float64, now time.Time, st *Stats) error {
	if MarketMail(a.channel, a.sender) {
		// A broker's or fund house's own mail: context for the bank's payment, never one itself.
		return saveNotice(ctx, q, c.HouseholdID, a.member, a.evID, a.sender, a.text, p, a.receivedAt)
	}
	conf = min(max(conf, 0), llmConfidenceCap)
	p.Template = ""
	src.DocKind = capture.DocKind(p)
	if spec, err := Derive(a.text, p); err == nil {
		id, err := Draft(ctx, q, a.sender, src.DocKind, spec)
		if err != nil {
			return err
		}
		src.DraftedTemplateID = &id
		st.Drafted++
	}
	_, err := capture.Propose(ctx, q, c, src, p, conf, now)
	return err
}

// validate refuses a model reading the text doesn't support: the amount must be printed in it.
func validate(text string, p capture.Parsed) string {
	if p.AmountPaise <= 0 {
		return "no amount"
	}
	if p.Direction != "debit" && p.Direction != "credit" {
		return fmt.Sprintf("direction %q", p.Direction)
	}
	for _, f := range amountForms(p.AmountPaise) {
		if _, ok := findValue(text, f); ok {
			return ""
		}
	}
	return "the amount isn't in the text"
}

// label hands confirmed model readings back to the model router. A confirmation (with or without a
// new category) says the amount, direction and account were read right; a rejection says nothing
// about the reading and is skipped.
func label(ctx context.Context, pool *pgxpool.Pool, hh int64, lb Labeler, limit int) error {
	type item struct {
		ev           int64
		member       *int64
		sender, text string
		p            capture.Parsed
	}
	var items []item
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT pa.raw_event_id, p.member_id, COALESCE(r.sender, ''), r.body_redacted,
			p.amount_paise, p.direction, COALESCE(reg.last4, ''), COALESCE(p.reference, ''), COALESCE(p.counterparty, '')
			FROM parse_attempt pa
			JOIN raw_event r ON r.id = pa.raw_event_id
			JOIN txn_proposal p ON p.raw_event_id = pa.raw_event_id AND p.parser_id IS NULL
			LEFT JOIN account_registry reg ON reg.id = p.registry_id
			WHERE pa.household_id = $1 AND pa.state = 'parsed' AND pa.labelled_at IS NULL
			  AND p.status IN ('confirmed','edited') AND p.decided_by LIKE 'member:%'
			ORDER BY pa.raw_event_id LIMIT $2`, hh, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.ev, &it.member, &it.sender, &it.text, &it.p.AmountPaise, &it.p.Direction,
				&it.p.AccountLast4, &it.p.Reference, &it.p.Counterparty); err != nil {
				return err
			}
			items = append(items, it)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := lb.Label(ctx, hh, it.ev, it.sender, it.text, it.p, it.member); err != nil {
			return err
		}
		if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE parse_attempt SET labelled_at = now() WHERE raw_event_id = $1`, it.ev)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
