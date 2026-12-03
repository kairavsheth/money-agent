package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/money"
)

// The autonomy ladder (AGENTS.md): start conservative; widen a scope after 30 days with under 1% of
// auto-posts edited; switch it off and tell the owner when edits pass 2% over 14 days.
const (
	disableWindow  = 14 * 24 * time.Hour
	disableRate    = 0.02
	widenWindow    = 30 * 24 * time.Hour
	widenRate      = 0.01
	minSample      = 20        // too few auto-posts say nothing about the rate
	widenMinSample = 50        // widening needs more evidence than pulling back
	maxCapPaise    = 25_000_00 // the ladder never widens the cap beyond ₹25,000 on its own
	widenFactor    = 2         // each step doubles the cap
)

type Stats struct {
	AutoPosted int     `json:"auto_posted"`
	Edited     int     `json:"edited"`
	Rate       float64 `json:"edit_rate"`
	Since      string  `json:"since"`
}

func stats(ctx context.Context, q db.Q, hh int64, since time.Time) (Stats, error) {
	s := Stats{Since: since.Format(time.RFC3339)}
	err := q.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'edited') FROM txn_proposal
		WHERE household_id = $1 AND auto_posted_at >= $2`, hh, since).Scan(&s.AutoPosted, &s.Edited)
	if s.AutoPosted > 0 {
		s.Rate = float64(s.Edited) / float64(s.AutoPosted)
	}
	return s, err
}

// Review applies the ladder to the global policy for one household. It returns what it did ("" for
// nothing). q must be the owner role.
func Review(ctx context.Context, q db.Q, hh int64, now time.Time) (string, error) {
	p, err := PolicyFor(ctx, q, "", "")
	if err != nil || p.ID == 0 {
		return "", err
	}
	var last *time.Time // NULL: the policy has never been changed
	if err := q.QueryRow(ctx, `SELECT max(created_at) FROM gate_policy_event
		WHERE policy_id = $1 AND action IN ('disabled','enabled','widened')`, p.ID).Scan(&last); err != nil {
		return "", err
	}
	var lastChange time.Time
	if last != nil {
		lastChange = *last
	}
	log := func(action, reason string, st Stats) error {
		b, _ := json.Marshal(st)
		_, err := q.Exec(ctx, `INSERT INTO gate_policy_event (policy_id, action, reason, stats) VALUES ($1, $2, $3, $4)`,
			p.ID, action, reason, b)
		return err
	}
	if !p.Enabled {
		return "", nil // only the owner switches it back on
	}

	recent, err := stats(ctx, q, hh, now.Add(-disableWindow))
	if err != nil {
		return "", err
	}
	if recent.AutoPosted >= minSample && recent.Rate > disableRate {
		if _, err := q.Exec(ctx, `UPDATE gate_policy SET enabled = false WHERE id = $1`, p.ID); err != nil {
			return "", err
		}
		reason := fmt.Sprintf("%d of %d auto-posts in 14 days were edited (%.1f%%, limit 2%%)", recent.Edited, recent.AutoPosted, 100*recent.Rate)
		if err := log("disabled", reason, recent); err != nil {
			return "", err
		}
		_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, Kind: "gate_disabled",
			DedupeKey: fmt.Sprintf("gate-disabled:%d:%s", p.ID, now.Format("2006-01-02")),
			Title:     "Auto-posting is switched off: " + reason + ". Every transaction will ask you until you switch it back on.",
			Payload:   recent})
		return "disabled", err
	}

	if now.Sub(lastChange) < widenWindow || p.MaxAmountPaise >= maxCapPaise {
		return "", nil
	}
	month, err := stats(ctx, q, hh, now.Add(-widenWindow))
	if err != nil {
		return "", err
	}
	if month.AutoPosted < widenMinSample || month.Rate >= widenRate {
		return "", nil
	}
	newCap := min(p.MaxAmountPaise*widenFactor, maxCapPaise)
	if _, err := q.Exec(ctx, `UPDATE gate_policy SET max_amount_paise = $2 WHERE id = $1`, p.ID, newCap); err != nil {
		return "", err
	}
	reason := fmt.Sprintf("%d auto-posts in 30 days, %d edited (%.1f%%): cap raised from %s to %s",
		month.AutoPosted, month.Edited, 100*month.Rate, money.Format(p.MaxAmountPaise), money.Format(newCap))
	if err := log("widened", reason, month); err != nil {
		return "", err
	}
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, Kind: "gate_widened",
		DedupeKey: fmt.Sprintf("gate-widened:%d:%s", p.ID, now.Format("2006-01-02")),
		Title:     "Auto-posting widened: " + reason, Payload: month})
	return "widened", err
}
