package parsers_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/parsers"
)

const njSender = "NJ Alerts <alerts@notify.njindiaonline.in>"

// smsAt ingests an unparsed bank SMS received at a given time.
func (e *env) smsAt(text string, at time.Time) {
	e.t.Helper()
	e.n++
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := capture.Ingest(e.ctx, tx, e.caller(), []capture.Event{{ClientID: fmt.Sprintf("m%d", e.n), Source: "sms",
			Sender: sender, TextRedacted: text, ReceivedAt: at}})
		return err
	}))
}

// marketMail stores a market sender's alert mail waiting to be read.
func (e *env) marketMail(ref, text string, at time.Time) int64 {
	e.t.Helper()
	var id int64
	e.q(`INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'email', $3, $4, $5, $6, $3) RETURNING id`, []any{e.hh, e.me, ref, at, njSender, text}, &id)
	_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
		subject, sent_at, object_key, size_bytes, kind) SELECT id, household_id, member_id, sender, 'k@example.com', sender, 'SIP', received_at,
		'mail/raw/' || source_ref, 100, 'alert' FROM raw_event WHERE id = $1`, id)
	e.must(err)
	_, err = e.d.Sys.Exec(e.ctx, `INSERT INTO parse_attempt (raw_event_id, household_id, member_id, updated_at)
		SELECT id, household_id, member_id, received_at FROM raw_event WHERE id = $1`, id)
	e.must(err)
	return id
}

// A broker's own mail about money (an SIP debit intimation) never becomes a payment: it is matched to
// the bank's payment of its amount as context, and asked about when no bank line comes.
func TestMarketMailIsContextNotAPayment(t *testing.T) {
	e := setup(t)
	now := time.Now()
	llm := &fakeLLM{fn: func(s, text string) (*capture.Parsed, float64, error) {
		if s == njSender {
			var rupees int64
			fmt.Sscanf(text[len("SIP Debit Intimation: Rs."):], "%d", &rupees)
			return &capture.Parsed{AmountPaise: rupees * 100, Direction: "debit", AccountLast4: "1454", AccountKind: "bank",
				Counterparty: "Synthetic Silver FoF - Gr"}, 0.9, nil
		}
		return upiModel(s, text)
	}}
	run := func(at time.Time) parsers.Stats {
		t.Helper()
		st, err := parsers.Fallback(e.ctx, e.d.Sys, e.hh, llm, at, 10)
		e.must(err)
		return st
	}

	// The bank's debit and NJ's mail about it, a day apart.
	e.smsAt(upiText(1000, "njindia.sip@hdfcbank", 430000000001), now.Add(-20*24*time.Hour))
	sip := e.marketMail("nj-1", "SIP Debit Intimation: Rs.1000 for Synthetic Silver FoF, UCC XX1454", now.Add(-19*24*time.Hour))
	// A mail whose money never shows at the bank.
	lone := e.marketMail("nj-2", "SIP Debit Intimation: Rs.2500 for Synthetic Gold FoF, UCC XX1454", now.Add(-12*24*time.Hour))
	st := run(now.Add(time.Minute))

	var props, fromMail int
	e.q(`SELECT count(*), count(*) FILTER (WHERE raw_event_id IN ($1, $2)) FROM txn_proposal`, []any{sip, lone}, &props, &fromMail)
	if props != 1 || fromMail != 0 {
		t.Fatalf("payments %d, from broker mail %d (stats %+v)", props, fromMail, st)
	}
	var status string
	var linked *int64
	e.q(`SELECT status, proposal_id FROM money_notice WHERE raw_event_id = $1`, []any{sip}, &status, &linked)
	var bank int64
	e.q(`SELECT id FROM txn_proposal`, nil, &bank)
	if status != "linked" || linked == nil || *linked != bank {
		t.Fatalf("notice %s on %v, want linked to %d", status, linked, bank)
	}
	var ev string
	e.q(`SELECT kind FROM proposal_evidence WHERE proposal_id = $1 AND raw_event_id = $2`, []any{bank, sip}, &ev)
	if ev != "broker_mail" {
		t.Fatalf("evidence %q", ev)
	}

	// The ₹2,500 notice is 12 days old with no bank line: asked about once.
	var title string
	e.q(`SELECT status FROM money_notice WHERE raw_event_id = $1`, []any{lone}, &status)
	e.q(`SELECT title FROM inbox_item WHERE kind = 'notice_unmatched' AND status = 'open'`, nil, &title)
	if status != "unmatched" || title == "" {
		t.Fatalf("lone notice %s, card %q", status, title)
	}
	if st.Notices.Linked != 1 || st.Notices.Asked != 1 {
		t.Fatalf("stats %+v", st.Notices)
	}

	// The bank line turns up late (a statement read later): linked, and the card settles.
	e.smsAt(upiText(2500, "njindia.sip@hdfcbank", 430000000002), now.Add(-11*24*time.Hour))
	run(now.Add(2 * time.Minute))
	e.q(`SELECT status FROM money_notice WHERE raw_event_id = $1`, []any{lone}, &status)
	var open int
	e.q(`SELECT count(*) FROM inbox_item WHERE kind = 'notice_unmatched' AND status = 'open'`, nil, &open)
	if status != "linked" || open != 0 {
		t.Fatalf("late bank line: notice %s, open cards %d", status, open)
	}
}
