package capture_test

import (
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
)

// Kairav (2026-12-08): a joint account's alerts reach every holder. The payment is kept once,
// booked under the primary holder, and its questions go to whoever manages it.
func TestJointAccount(t *testing.T) {
	e := setup(t)
	noRef := func(p *capture.Parsed) { p.Reference = "" }

	// The same SMS lands on Priya's phone first, then on Kairav's (he holds the account).
	a := e.one(e.priya, e.debit("p1", 0, noRef))
	b := e.one(e.kairav, e.debit("k1", time.Minute, noRef))
	if a.Status != "new" || b.Status != "duplicate" || *a.ProposalID != *b.ProposalID {
		t.Fatalf("%+v %+v", a, b)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 1 {
		t.Fatalf("proposals: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM proposal_evidence WHERE proposal_id = $1 AND kind = 'repeat'`, *a.ProposalID); n != 1 {
		t.Fatalf("repeat evidence: %d", n)
	}
	// Priya isn't on the account yet: its holder is asked whether it's joint, once.
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'registry_prompt' AND member_id = $1
		AND payload->>'joint' = 'true' AND (payload->>'other_member_id')::bigint = $2`, e.kairav, e.priya); n != 1 {
		t.Fatalf("joint prompts: %d", n)
	}
	e.one(e.priya, e.debit("p2", time.Hour, nil))
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE payload->>'joint' = 'true'`); n != 1 {
		t.Fatalf("joint prompts after another alert: %d", n)
	}

	// "Mine, Priya manages it."
	e.sys(func(tx pgx.Tx) error {
		mgr := []int64{e.priya}
		return household.UpdateAccount(e.ctx, tx, e.hh, e.kairav, e.bank.ID,
			household.AccountPatch{AddUsers: []int64{e.priya}, Managers: &mgr}, time.Now())
	})
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE payload->>'joint' = 'true' AND status = 'open'`); n != 0 {
		t.Fatalf("joint prompt still open: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM account_access WHERE registry_id = $1 AND member_id = $2`, e.bank.ID, e.priya); n != 2 {
		t.Fatalf("priya's roles: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM account_registry WHERE id = $1 AND legal_owner_member_id = $2`, e.bank.ID, e.kairav); n != 1 {
		t.Fatal("kairav must stay the primary holder")
	}

	// A credit reported by Kairav's phone: Priya manages the account, so the card is hers alone.
	cr := e.one(e.kairav, e.debit("k3", 3*time.Hour, func(p *capture.Parsed) {
		p.Direction, p.Reference, p.AmountPaise = "credit", "502912345678", 99000
	}))
	if cr.Status != "new" {
		t.Fatalf("%+v", cr)
	}
	if s, n := e.nudgeStatus(*cr.ProposalID, e.priya, "details"); n != 1 || s != "pending" {
		t.Fatalf("priya's details nudge: %d %q", n, s)
	}
	if _, n := e.nudgeStatus(*cr.ProposalID, e.kairav, "details"); n != 0 {
		t.Fatal("kairav should not be asked")
	}
	for _, p := range e.list(e.kairav, "pending") {
		if p.ID == *cr.ProposalID {
			t.Fatal("the reporting holder still gets a card for a delegated payment")
		}
	}
	var mine *capture.Proposal
	for _, p := range e.list(e.priya, "pending") {
		if p.ID == *cr.ProposalID {
			mine = &p
		}
	}
	if mine == nil || mine.HolderID == nil || *mine.HolderID != e.kairav {
		t.Fatalf("priya's card: %+v", mine)
	}
	// Kairav can still open it: it's his account.
	e.sys(func(tx pgx.Tx) error {
		_, err := capture.GetProposal(e.ctx, tx, e.caller(e.kairav), *cr.ProposalID)
		return err
	})
	// And under row-level security, the account's people see its pending payments.
	var seen int
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.priya, func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT count(*) FROM txn_proposal`).Scan(&seen)
	}))
	if seen != 3 {
		t.Fatalf("priya sees %d proposals on the joint account", seen)
	}
}

// Both holders' phones sync the same alert at the same moment: still one payment.
func TestJointAlertsAtOnce(t *testing.T) {
	e := setup(t)
	noRef := func(p *capture.Parsed) { p.Reference = "" }
	for round := 0; round < 5; round++ {
		off := time.Duration(round) * time.Hour
		var wg sync.WaitGroup
		for _, m := range []int64{e.kairav, e.priya} {
			wg.Add(1)
			go func(m int64, id string) {
				defer wg.Done()
				err := db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
					_, err := capture.Ingest(e.ctx, tx, e.caller(m), []capture.Event{e.debit(id, off+time.Duration(m%3)*time.Second, noRef)})
					return err
				})
				if err != nil {
					t.Error(err)
				}
			}(m, string(rune('a'+round))+string(rune('0'+m%10)))
		}
		wg.Wait()
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 5 {
		t.Fatalf("proposals: %d, want one per alert", n)
	}
}
