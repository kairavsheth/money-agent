// Package cards keeps what each member did with their home cards (card_event, migration 190): the
// data a later ranker learns from, and the snoozes and hides home must respect on every phone.
// Nothing here decides what a card says or whether it exists.
package cards

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/home"
)

// Event is one thing the member did with a card on the phone.
type Event struct {
	ClientID string     `json:"client_id"`
	CardID   string     `json:"card_id"`
	CardKind string     `json:"card_kind"`
	Event    string     `json:"event"` // shown | tap | chip | dismiss | snooze | hide | not_useful | reply
	Detail   string     `json:"detail,omitempty"`
	Until    *time.Time `json:"until,omitempty"`
	MsToAct  *int64     `json:"ms_to_act,omitempty"`
	At       time.Time  `json:"at"`
}

var kinds = map[string]bool{"shown": true, "tap": true, "chip": true, "dismiss": true, "snooze": true, "hide": true, "not_useful": true, "reply": true}

// MaxBatch caps one upload.
const MaxBatch = 500

// Validate says what is wrong with an event, nil when nothing is.
func (e Event) Validate() error {
	switch {
	case strings.TrimSpace(e.ClientID) == "" || len(e.ClientID) > 80:
		return errors.New("client_id is required (at most 80 characters)")
	case strings.TrimSpace(e.CardID) == "" || len(e.CardID) > 120:
		return errors.New("card_id is required (at most 120 characters)")
	case len(e.CardKind) > 60 || len(e.Detail) > 200:
		return errors.New("card_kind or detail is too long")
	case !kinds[e.Event]:
		return fmt.Errorf("event %q is not one of shown, tap, chip, dismiss, snooze, hide, not_useful, reply", e.Event)
	case e.Event == "snooze" && e.Until == nil:
		return errors.New("a snooze needs until")
	case e.At.IsZero():
		return errors.New("at is required")
	case e.MsToAct != nil && *e.MsToAct < 0:
		return errors.New("ms_to_act can't be negative")
	}
	return nil
}

// Record stores events (a resent one is kept once) and applies snoozes and hides. tx runs as the
// member. It returns how many were new.
func Record(ctx context.Context, tx pgx.Tx, hh, me int64, events []Event) (int, error) {
	n := 0
	for _, e := range events {
		var detail *string
		if e.Detail != "" {
			detail = &e.Detail
		}
		tag, err := tx.Exec(ctx, `INSERT INTO card_event (household_id, member_id, card_id, card_kind, event, detail, until_at, ms_to_act, at, client_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (member_id, client_id) DO NOTHING`,
			hh, me, e.CardID, e.CardKind, e.Event, detail, e.Until, e.MsToAct, e.At, e.ClientID)
		if err != nil {
			return n, err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		n++
		switch e.Event {
		case "snooze":
			_, err = tx.Exec(ctx, `INSERT INTO card_state (member_id, household_id, card_id, snoozed_until) VALUES ($1, $2, $3, $4)
				ON CONFLICT (member_id, card_id) DO UPDATE SET snoozed_until = EXCLUDED.snoozed_until, updated_at = now()`, me, hh, e.CardID, e.Until)
		case "not_useful":
			// A low-stakes card goes away for good; a safety or deadline card stays (snooze it instead).
			if Fixed(e.CardKind) {
				break
			}
			fallthrough
		case "hide":
			_, err = tx.Exec(ctx, `INSERT INTO card_state (member_id, household_id, card_id, hidden_at) VALUES ($1, $2, $3, $4)
				ON CONFLICT (member_id, card_id) DO UPDATE SET hidden_at = EXCLUDED.hidden_at, updated_at = now()`, me, hh, e.CardID, e.At)
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// Visible leaves out cards the member snoozed (until the snooze ends) or hid. tx runs as the member.
func Visible(ctx context.Context, tx pgx.Tx, list []home.Card, now time.Time) ([]home.Card, error) {
	rows, err := tx.Query(ctx, `SELECT card_id FROM card_state WHERE hidden_at IS NOT NULL OR snoozed_until > $1`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	off := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		off[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(off) == 0 {
		return list, nil
	}
	out := make([]home.Card, 0, len(list))
	for _, c := range list {
		if !off[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}
