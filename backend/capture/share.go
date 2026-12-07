package capture

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Asking another member about a payment ("Ask Dad"): delegation is per payment, never for a period
// (Kairav, 2026-12-07). The asked member sees the payment as a card on their phone, may file it,
// change it or add a comment, and the asker hears back (sharedAnswered). A share is a nudge of kind
// 'asked' (or 'context', made by migration 119's trigger when a message about the payment reached
// the other member); see that migration.

// AskMember is one member on the "Ask" row.
type AskMember struct {
	ID   int64  `json:"member_id"`
	Name string `json:"name"`
	// Status: "" not asked | pending (asked, not answered) | answered | shared (sees it, nothing asked).
	Status string `json:"status,omitempty"`
	// Why: asked | order (their mailbox had the order email) | repeat (the alert reached them too) | ...
	Why string `json:"why,omitempty"`
}

// Asks lists who may be asked about a payment the caller can see, with who already was.
func Asks(ctx context.Context, q db.Q, c Caller, pid int64) ([]AskMember, error) {
	if _, err := GetProposal(ctx, q, c, pid); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT m.id, m.display_name,
			coalesce(CASE WHEN n.status IN ('pending','digested') THEN 'pending' ELSE n.status END, ''),
			coalesce(CASE WHEN n.kind = 'asked' THEN 'asked' ELSE n.payload->>'why' END, '')
		FROM member m LEFT JOIN nudge n ON n.proposal_id = $3 AND n.member_id = m.id AND n.kind IN ('asked','context')
		WHERE m.household_id = $1 AND m.id <> $2 ORDER BY m.id`, c.HouseholdID, c.MemberID, pid)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[AskMember])
	if out == nil {
		out = []AskMember{}
	}
	return out, err
}

// Ask asks member to about payment pid, with an optional question that is also kept as a comment.
// Anyone who can see the payment may ask anyone else in the household; asking again re-opens it.
func Ask(ctx context.Context, q db.Q, c Caller, pid, to int64, text string, now time.Time) error {
	p, err := GetProposal(ctx, q, c, pid)
	if err != nil {
		return err
	}
	if to == c.MemberID {
		return fmt.Errorf("%w: ask someone else", ErrInvalid)
	}
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, to, c.HouseholdID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no such member", ErrInvalid)
	}
	if p.Status == "rejected" {
		return fmt.Errorf("%w: this one was left out", ErrInvalid)
	}
	text = strings.TrimSpace(text)
	if len([]rune(text)) > 500 {
		return fmt.Errorf("%w: a question is at most 500 characters", ErrInvalid)
	}
	payload := map[string]any{"asked_by": c.MemberID}
	if p.PayerID != nil {
		payload["payer_member_id"] = *p.PayerID
	}
	if text != "" {
		payload["text"] = text
	}
	b, _ := json.Marshal(payload)
	if _, err := q.Exec(ctx, `INSERT INTO nudge (household_id, member_id, kind, proposal_id, payload, status, sent_at)
		VALUES ($1, $2, 'asked', $3, $4, 'pending', $5)
		ON CONFLICT (proposal_id, member_id) WHERE kind IN ('asked','context')
		DO UPDATE SET kind = 'asked', status = 'pending', payload = EXCLUDED.payload, sent_at = EXCLUDED.sent_at,
		  answered_at = NULL, answer = NULL`, c.HouseholdID, to, pid, b, now); err != nil {
		return err
	}
	if text != "" {
		if _, err := q.Exec(ctx, `INSERT INTO txn_comment (household_id, proposal_id, member_id, body, created_at)
			VALUES ($1, $2, $3, $4, $5)`, c.HouseholdID, pid, c.MemberID, text, now); err != nil {
			return err
		}
	}
	return nil
}
