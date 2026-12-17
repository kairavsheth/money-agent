package capture_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// mail proposes the 450.00 debit as read from a bank alert mail received at recv (its reference
// masked by redaction, no time printed), as the email fallback does.
func (e *env) mail(tag string, recv time.Time) capture.Result {
	e.t.Helper()
	var res capture.Result
	e.sys(func(tx pgx.Tx) error {
		var ev int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender,
			body_redacted, content_sha256) VALUES ($1, $2, 'email', $3, $4, 'alerts@synthbank.example', 'Rs.450.00 debited', $3)
			RETURNING id`, e.hh, e.kairav, "msgid:"+tag, recv).Scan(&ev); err != nil {
			return err
		}
		p := capture.Parsed{AmountPaise: 45000, Direction: "debit", AccountLast4: "2210", AccountKind: "bank",
			Reference: "XX5678", Counterparty: "Sharma Traders"}
		var err error
		res, err = capture.Propose(e.ctx, tx, e.caller(e.kairav), capture.Source{RawEventID: ev, Sender: "alerts@synthbank.example",
			ReceivedAt: recv, Channel: "email"}, p, 0.9, recv)
		return err
	})
	return res
}

func TestMailMatchesItsSMS(t *testing.T) {
	e := setup(t)
	sms := e.one(e.kairav, e.debit("s1", 0, nil))
	// Mail dated right: the same payment as the SMS (its masked reference doesn't stand in the way).
	if r := e.mail("m1", e.base.Add(3*time.Minute)); r.Status != "duplicate" || *r.ProposalID != *sms.ProposalID {
		t.Fatalf("mail on time: %+v", r)
	}
}

// Mail read by a backfill was dated when it was read; migration 360 moves it back and the settle job
// leaves out the repeat.
func TestDropEmailRepeats(t *testing.T) {
	e := setup(t)
	sms := e.one(e.kairav, e.debit("s1", 0, nil))
	other := e.one(e.kairav, e.debit("s2", 3*time.Hour, func(p *capture.Parsed) { p.Reference = "402999999999" }))
	read := e.base.Add(40 * 24 * time.Hour)
	m1 := e.mail("m1", read)
	m2 := e.mail("m2", read.Add(time.Second))
	m3 := e.mail("m3", read.Add(2*time.Second))
	if m1.Status != "new" || m2.Status != "new" || m3.Status != "new" {
		t.Fatalf("misdated mail: %+v %+v %+v", m1, m2, m3)
	}
	// What the migration does: the mail's real times (m3 is a payment no SMS told), listed.
	for id, at := range map[int64]time.Time{*m1.ProposalID: e.base.Add(2 * time.Minute),
		*m2.ProposalID: e.base.Add(3*time.Hour + time.Minute), *m3.ProposalID: e.base.Add(9 * time.Hour)} {
		e.sys(func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `INSERT INTO email_redate (proposal_id, household_id, old_on)
				SELECT id, household_id, occurred_on FROM txn_proposal WHERE id = $1`, id)
			if err == nil {
				_, err = tx.Exec(e.ctx, `UPDATE txn_proposal SET occurred_at = $2, occurred_on = ($2 AT TIME ZONE 'Asia/Kolkata')::date WHERE id = $1`, id, at)
			}
			return err
		})
	}
	var n int
	e.sys(func(tx pgx.Tx) (err error) {
		n, err = capture.DropEmailRepeats(e.ctx, tx, e.hh, read)
		return
	})
	if n != 2 {
		t.Fatalf("left out %d, want 2", n)
	}
	status := func(id int64) string {
		var s string
		e.sys(func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `SELECT status FROM txn_proposal WHERE id = $1`, id).Scan(&s)
		})
		return s
	}
	if status(*m1.ProposalID) != "rejected" || status(*m2.ProposalID) != "rejected" || status(*m3.ProposalID) != "pending" ||
		status(*sms.ProposalID) != "pending" || status(*other.ProposalID) != "pending" {
		t.Fatal("wrong payments left out")
	}
	for _, c := range [][2]int64{{*m1.ProposalID, *sms.ProposalID}, {*m2.ProposalID, *other.ProposalID}} {
		if k := e.count(fmt.Sprintf(`SELECT count(*) FROM proposal_evidence x JOIN txn_proposal p ON p.raw_event_id = x.raw_event_id
			WHERE p.id = %d AND x.proposal_id = %d`, c[0], c[1])); k != 1 {
			t.Fatalf("mail %d not a source of %d", c[0], c[1])
		}
	}
	if k := e.count(`SELECT count(*) FROM email_redate`); k != 0 {
		t.Fatalf("list not emptied: %d", k)
	}
}

// A late SMS that states only the day (kept as the day's start) and the bank's mail with the time are
// one payment, and the payment takes the stated time (HDFC card, ₹5,539 Swiggy, 2026-12-17).
func TestDayOnlySMSMatchesTimedMail(t *testing.T) {
	e := setup(t)
	y, m, d := e.base.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, capture.IST)
	ev := e.debit("late", 0, func(p *capture.Parsed) { p.Reference = ""; p.OccurredAt = &day })
	ev.ReceivedAt = day.Add(31 * time.Hour) // the next morning
	sms := e.one(e.kairav, ev)
	if sms.Status != "new" {
		t.Fatalf("sms: %+v", sms)
	}
	r := e.mail("timed", e.base)
	if r.Status != "duplicate" || r.ProposalID == nil || *r.ProposalID != *sms.ProposalID {
		t.Fatalf("mail with the time: %+v", r)
	}
	var at time.Time
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT occurred_at FROM txn_proposal WHERE id = $1`, *sms.ProposalID).Scan(&at)
	})
	if !at.Equal(e.base) {
		t.Fatalf("occurred_at %v, want the mail's %v", at, e.base)
	}
	// Another day's mail of the same amount is a payment of its own.
	if r := e.mail("nextday", e.base.Add(24*time.Hour)); r.Status != "new" {
		t.Fatalf("next day: %+v", r)
	}
}

func TestDayOnly(t *testing.T) {
	d := time.Date(2026, 4, 14, 0, 0, 0, 0, capture.IST)
	if !capture.DayOnly(d) || !capture.DayOnly(d.Add(12*time.Hour)) || capture.DayOnly(d.Add(23*time.Hour+47*time.Minute)) {
		t.Fatal("DayOnly")
	}
}
