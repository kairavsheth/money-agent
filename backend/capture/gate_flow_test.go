package capture_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
)

const (
	dining    = "Expenses:Food:Dining"
	groceries = "Expenses:Food:Groceries"
)

// event builds the n-th distinct payment to the same merchant (hours apart, own reference).
func (e *env) event(n int, mut func(*capture.Parsed)) capture.Event {
	e.seq++
	return e.debit(fmt.Sprintf("g%d", e.seq), time.Duration(n)*3*time.Hour, func(p *capture.Parsed) {
		p.Reference = fmt.Sprintf("5000000%05d", n)
		if mut != nil {
			mut(p)
		}
	})
}

// trust teaches merchant memory: one categorisation and two confirmations.
func (e *env) trust() {
	e.t.Helper()
	r := e.one(e.kairav, e.event(1, nil))
	if r.Status != "new" || r.AutoPosted {
		e.t.Fatalf("first: %+v", r)
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: dining}); err != nil {
		e.t.Fatal(err)
	}
	for i := 2; i <= 3; i++ {
		r := e.one(e.kairav, e.event(i, nil))
		if r.AutoPosted || r.Suggested != dining {
			e.t.Fatalf("event %d should only suggest: %+v", i, r)
		}
		if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "confirm"}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) status(pid int64) (s string) {
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT status FROM txn_proposal WHERE id = $1`, pid).Scan(&s)
	})
	return
}

func TestAutoPostAfterThreeConfirmations(t *testing.T) {
	e := setup(t)
	e.trust()
	if n := e.count(`SELECT confirmations FROM merchant_memory WHERE household_id = $1`, e.hh); n != 3 {
		t.Fatalf("confirmations %d", n)
	}
	r := e.one(e.kairav, e.event(4, nil))
	if !r.AutoPosted || r.Suggested != dining || r.ProposalID == nil {
		t.Fatalf("4th should auto-post: %+v", r)
	}
	if s := e.status(*r.ProposalID); s != "auto_posted" {
		t.Fatalf("status %s", s)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND auto_posted_at IS NOT NULL AND entry_id IS NOT NULL AND decided_by = 'gate'`, *r.ProposalID); n != 1 {
		t.Fatal("auto-post not stamped")
	}
	// 4 payments of 450.00 sit in the category; the nudge is the silent kind.
	if got := e.balances()[dining]; got != 4*45000 {
		t.Fatalf("dining balance %d", got)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE id = $1 AND kind = 'auto_posted'`, *r.NudgeID); n != 1 {
		t.Fatal("expected an auto_posted nudge")
	}
}

func TestChangeAutoPostMovesMoneyAndCountsAsOverride(t *testing.T) {
	e := setup(t)
	e.trust()
	r := e.one(e.kairav, e.event(4, nil))
	if !r.AutoPosted {
		t.Fatalf("%+v", r)
	}
	before := e.balances()[dining]
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: groceries})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "edited" {
		t.Fatalf("status %s", res.Status)
	}
	b := e.balances()
	if b[groceries] != 45000 || b[dining] != before-45000 {
		t.Fatalf("balances: %v (before %d)", b, before)
	}
	if s := e.status(*r.ProposalID); s != "edited" {
		t.Fatalf("status %s", s)
	}
	if n := e.count(`SELECT overrides FROM merchant_memory WHERE household_id = $1`, e.hh); n != 1 {
		t.Fatalf("overrides %d", n)
	}
	// The override restarts the count: the next payment asks again, suggesting the new category.
	r5 := e.one(e.kairav, e.event(5, nil))
	if r5.AutoPosted || r5.Suggested != groceries {
		t.Fatalf("after override: %+v", r5)
	}
	// A filed payment can be changed again, but not turned into "not a payment".
	if res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "confirm", Note: "checked"}); err != nil || res.Status != "edited" {
		t.Fatalf("second answer: %+v %v", res, err)
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "reject"}); !errors.Is(err, capture.ErrAnswered) {
		t.Fatalf("reject after filing: %v", err)
	}
}

func TestConfirmAutoPostCountsAsConfirmation(t *testing.T) {
	e := setup(t)
	e.trust()
	r := e.one(e.kairav, e.event(4, nil))
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "confirm"})
	if err != nil || res.Status != "confirmed" {
		t.Fatalf("%+v %v", res, err)
	}
	if n := e.count(`SELECT confirmations FROM merchant_memory WHERE household_id = $1`, e.hh); n != 4 {
		t.Fatalf("confirmations %d", n)
	}
	if got := e.balances()[dining]; got != 4*45000 {
		t.Fatalf("dining %d", got)
	}
}

func TestAboveCapDoesNotAutoPost(t *testing.T) {
	e := setup(t)
	e.trust()
	r := e.one(e.kairav, e.event(4, func(p *capture.Parsed) { p.AmountPaise = 500_001 }))
	if r.AutoPosted || r.Status != "new" {
		t.Fatalf("above cap: %+v", r)
	}
	if s := e.status(*r.ProposalID); s != "pending" {
		t.Fatalf("status %s", s)
	}
	var reason string
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT gate_reason FROM txn_proposal WHERE id = $1`, *r.ProposalID).Scan(&reason)
	})
	if reason != "above the auto-post cap" {
		t.Fatalf("reason %q", reason)
	}
	// At the cap exactly it posts.
	r2 := e.one(e.kairav, e.event(5, func(p *capture.Parsed) { p.AmountPaise = 500_000 }))
	if !r2.AutoPosted {
		t.Fatalf("at cap: %+v", r2)
	}
}

func TestNewMerchantAndLowConfidenceAskFirst(t *testing.T) {
	e := setup(t)
	e.trust()
	other := e.one(e.kairav, e.event(4, func(p *capture.Parsed) { p.VPA, p.Counterparty = "other.shop@icici", "Other Shop" }))
	if other.AutoPosted {
		t.Fatalf("new merchant: %+v", other)
	}
	// A parse the gate isn't sure of (an LLM parse) is proposed with its own confidence.
	var low capture.Result
	e.sys(func(tx pgx.Tx) (err error) {
		ev := e.event(6, nil)
		var evID int64
		if err = tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', 'lowconf', $3, 'VM-SYNBNK', 'synthetic', 'x') RETURNING id`, e.hh, e.kairav, ev.ReceivedAt).Scan(&evID); err != nil {
			return
		}
		low, err = capture.Propose(e.ctx, tx, e.caller(e.kairav), capture.Source{RawEventID: evID, Sender: ev.Sender, ReceivedAt: ev.ReceivedAt,
			DocKind: "upi"}, *ev.Parsed, 0.9, e.base)
		return
	})
	if low.Status != "new" || low.AutoPosted {
		t.Fatalf("low confidence: %+v", low)
	}
}

func TestRejectPending(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.event(1, nil))
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "reject"})
	if err != nil || res.Status != "rejected" {
		t.Fatalf("%+v %v", res, err)
	}
	if s := e.status(*r.ProposalID); s != "rejected" {
		t.Fatalf("status %s", s)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND status = 'answered'`, *r.ProposalID); n != 1 {
		t.Fatal("nudge not answered")
	}
	if n := e.count(`SELECT count(*) FROM journal_entry WHERE household_id = $1 AND raw_event_id IS NOT NULL AND created_by = 'user'`, e.hh); n != 0 {
		t.Fatalf("a rejected proposal posted %d entries", n)
	}
	// Someone else's proposal is not found.
	r2 := e.one(e.kairav, e.event(2, nil))
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: *r2.ProposalID, Action: "reject"}); !errors.Is(err, capture.ErrNotFound) {
		t.Fatalf("other member: %v", err)
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "reject"}); !errors.Is(err, capture.ErrAnswered) {
		t.Fatalf("twice: %v", err)
	}
}

func TestDigestRollsUpOldNudges(t *testing.T) {
	e := setup(t)
	// Kairav: two old nudges and one fresh; Priya: one old.
	old1 := e.one(e.kairav, e.event(1, nil))
	old2 := e.one(e.kairav, e.event(2, nil))
	fresh := e.one(e.kairav, e.event(3, nil))
	pOld := e.one(e.priya, e.event(4, func(p *capture.Parsed) { p.AmountPaise = 12300 }))
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE nudge SET sent_at = $1 WHERE id = ANY($2)`, e.base,
			[]int64{*old1.NudgeID, *old2.NudgeID, *pOld.NudgeID})
		return err
	})
	now := e.base.Add(13 * time.Hour)
	digest := func() (n int) {
		e.sys(func(tx pgx.Tx) (err error) {
			n, err = capture.Digest(e.ctx, tx, e.hh, now)
			return
		})
		return
	}
	// The fresh nudge was sent at time.Now (after `now`), so it's younger than 12 hours. Priya's
	// report is of Kairav's card, which only Kairav uses, so its question went to Kairav: one digest.
	if n := digest(); n != 1 {
		t.Fatalf("digests: %d", n)
	}
	for _, id := range []int64{*old1.NudgeID, *old2.NudgeID, *pOld.NudgeID} {
		if n := e.count(`SELECT count(*) FROM nudge WHERE id = $1 AND status = 'digested'`, id); n != 1 {
			t.Fatalf("nudge %d not digested", id)
		}
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE id = $1 AND status = 'pending'`, *fresh.NudgeID); n != 1 {
		t.Fatal("fresh nudge should stay pending")
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'digest' AND member_id = $2`, e.hh, e.kairav); n != 1 {
		t.Fatalf("kairav digests: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'digest' AND member_id = $2`, e.hh, e.priya); n != 0 {
		t.Fatalf("priya digests: %d", n)
	}
	// Same day again: nothing left to roll up, nothing duplicated.
	if n := digest(); n != 0 {
		t.Fatalf("second run: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'digest'`); n != 1 {
		t.Fatalf("digest items: %d", n)
	}
	// A new old nudge on the same day joins the existing item rather than opening a second one.
	late := e.one(e.kairav, e.event(5, nil))
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE nudge SET sent_at = $1 WHERE id = $2`, e.base, *late.NudgeID)
		return err
	})
	digest()
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'digest'`); n != 1 {
		t.Fatalf("digest items after late nudge: %d", n)
	}
}
