package gate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/gate"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

var now = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

type ladderEnv struct {
	t   *testing.T
	ctx context.Context
	tx  pgx.Tx
	hh  int64
	mem int64
	n   int
}

// withLadder runs f inside a transaction on a fresh database with one household and member.
func withLadder(t *testing.T, f func(e *ladderEnv)) {
	d := testdb.New(t)
	ctx := context.Background()
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		f(&ladderEnv{t: t, ctx: ctx, tx: tx, hh: hh, mem: dad})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (e *ladderEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.tx.Exec(e.ctx, q, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ladderEnv) count(q string, args ...any) (n int) {
	e.t.Helper()
	if err := e.tx.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return
}

// autoPosts seeds total auto-posted proposals (edited of them edited), each posted at `at`.
func (e *ladderEnv) autoPosts(total, edited int, at time.Time) {
	e.t.Helper()
	for i := 0; i < total; i++ {
		e.n++
		var ev int64
		if err := e.tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', $3, $4, 'VM-SYNBNK', 'synthetic', 'x') RETURNING id`,
			e.hh, e.mem, fmt.Sprintf("seed:%d", e.n), at).Scan(&ev); err != nil {
			e.t.Fatal(err)
		}
		status := "auto_posted"
		if i < edited {
			status = "edited"
		}
		e.exec(`INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise, direction, confidence, status, auto_posted_at)
			VALUES ($1, $2, $3, $4, $5, 10000, 'debit', 1, $6, $7)`,
			e.hh, e.mem, ev, fmt.Sprintf("seed|%d", e.n), at, status, at)
	}
}

func (e *ladderEnv) review(at time.Time) string {
	e.t.Helper()
	act, err := gate.Review(e.ctx, e.tx, e.hh, at)
	if err != nil {
		e.t.Fatal(err)
	}
	return act
}

func (e *ladderEnv) policy() (cap int64, enabled bool) {
	e.t.Helper()
	if err := e.tx.QueryRow(e.ctx, `SELECT max_amount_paise, enabled FROM gate_policy WHERE scope = 'global'`).Scan(&cap, &enabled); err != nil {
		e.t.Fatal(err)
	}
	return
}

func TestReviewDisablesOnEdits(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		// 3 of 100 edited (3%) in the last 14 days.
		e.autoPosts(100, 3, now.Add(-5*24*time.Hour))
		if act := e.review(now); act != "disabled" {
			t.Fatalf("action %q", act)
		}
		if _, on := e.policy(); on {
			t.Fatal("policy should be disabled")
		}
		if n := e.count(`SELECT count(*) FROM gate_policy_event WHERE action = 'disabled'`); n != 1 {
			t.Fatalf("events: %d", n)
		}
		if n := e.count(`SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'gate_disabled' AND status = 'open'`, e.hh); n != 1 {
			t.Fatalf("inbox items: %d", n)
		}
		// Already off: only the owner switches it back on.
		if act := e.review(now.Add(time.Hour)); act != "" {
			t.Fatalf("second review: %q", act)
		}
	})
}

func TestReviewEditRateAtLimitDoesNotDisable(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		e.autoPosts(100, 2, now.Add(-3*24*time.Hour)) // exactly 2%: not over
		if act := e.review(now); act != "" {
			t.Fatalf("action %q", act)
		}
		if _, on := e.policy(); !on {
			t.Fatal("should stay enabled")
		}
	})
}

func TestReviewIgnoresSmallSamples(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		e.autoPosts(19, 10, now.Add(-2*24*time.Hour)) // wildly edited but under minSample
		if act := e.review(now); act != "" {
			t.Fatalf("action %q", act)
		}
		if _, on := e.policy(); !on {
			t.Fatal("should stay enabled")
		}
		if n := e.count(`SELECT count(*) FROM gate_policy_event`); n != 0 {
			t.Fatalf("events: %d", n)
		}
	})
}

func TestReviewIgnoresOldEdits(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		e.autoPosts(30, 10, now.Add(-20*24*time.Hour)) // outside the 14-day window
		e.autoPosts(30, 0, now.Add(-2*24*time.Hour))
		if act := e.review(now); act == "disabled" {
			t.Fatal("edits outside the window must not disable")
		}
	})
}

func TestReviewWidens(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		// A fresh policy has no change logged, so 30 days of clean history is enough.
		e.autoPosts(60, 0, now.Add(-10*24*time.Hour))
		if act := e.review(now); act != "widened" {
			t.Fatalf("action %q", act)
		}
		if c, on := e.policy(); c != 10_000_00 || !on {
			t.Fatalf("cap %d enabled %v", c, on)
		}
		if n := e.count(`SELECT count(*) FROM gate_policy_event WHERE action = 'widened'`); n != 1 {
			t.Fatalf("events: %d", n)
		}
		if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'gate_widened'`); n != 1 {
			t.Fatalf("inbox: %d", n)
		}
		// Not again within 30 days of the change.
		if act := e.review(now.Add(10 * 24 * time.Hour)); act != "" {
			t.Fatalf("second review: %q", act)
		}
		if c, _ := e.policy(); c != 10_000_00 {
			t.Fatalf("cap moved to %d", c)
		}
	})
}

func TestReviewWidenNeedsEvidence(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		e.autoPosts(49, 0, now.Add(-10*24*time.Hour)) // under widenMinSample
		if act := e.review(now); act != "" {
			t.Fatalf("too few: %q", act)
		}
	})
	withLadder(t, func(e *ladderEnv) {
		// 1 in 50 edited = 2% over the month but outside the 14-day window: no disable, and >= 1%: no widen.
		e.autoPosts(50, 1, now.Add(-25*24*time.Hour))
		if act := e.review(now); act != "" {
			t.Fatalf("1%% edited: %q", act)
		}
		if c, _ := e.policy(); c != 5_000_00 {
			t.Fatalf("cap %d", c)
		}
	})
}

func TestReviewWidenCapsAtCeiling(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		e.exec(`UPDATE gate_policy SET max_amount_paise = 15_000_00 WHERE scope = 'global'`)
		e.autoPosts(60, 0, now.Add(-10*24*time.Hour))
		if act := e.review(now); act != "widened" {
			t.Fatalf("action %q", act)
		}
		if c, _ := e.policy(); c != 25_000_00 {
			t.Fatalf("cap %d, want ceiling 2500000", c)
		}
		// At the ceiling nothing more happens, however much time passes.
		if act := e.review(now.Add(90 * 24 * time.Hour)); act != "" {
			t.Fatalf("at ceiling: %q", act)
		}
	})
}

func TestReviewWidensAgainAfter30Days(t *testing.T) {
	withLadder(t, func(e *ladderEnv) {
		e.autoPosts(60, 0, now.Add(-10*24*time.Hour))
		if act := e.review(now); act != "widened" {
			t.Fatal(act)
		}
		// Make the logged change look 31 days old, and keep history inside the new window.
		e.exec(`UPDATE gate_policy_event SET created_at = $1`, now.Add(-31*24*time.Hour))
		if act := e.review(now); act != "widened" {
			t.Fatalf("after 31 days: %q", act)
		}
		if c, _ := e.policy(); c != 20_000_00 {
			t.Fatalf("cap %d", c)
		}
	})
}
