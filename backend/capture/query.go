package capture

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

type Proposal struct {
	ID           int64     `json:"id"`
	OccurredAt   time.Time `json:"occurred_at"`
	AmountPaise  int64     `json:"amount_paise"`
	Direction    string    `json:"direction"`
	Counterparty *string   `json:"counterparty"`
	Account      *string   `json:"account"`
	Suggested    *string   `json:"suggested"`
	Status       string    `json:"status"`
	NudgeID      *int64    `json:"nudge_id"`
}

// ListProposals returns the member's proposals in one status, newest first.
func ListProposals(ctx context.Context, q db.Q, c Caller, status string, limit int) ([]Proposal, error) {
	rows, err := q.Query(ctx, `SELECT p.id, COALESCE(p.occurred_at, p.occurred_on::timestamptz), p.amount_paise, p.direction,
		p.counterparty, a.name, s.name, p.status,
		(SELECT n.id FROM nudge n WHERE n.proposal_id = p.id ORDER BY n.id DESC LIMIT 1)
		FROM txn_proposal p
		LEFT JOIN account_registry r ON r.id = p.registry_id LEFT JOIN account a ON a.id = r.account_id
		LEFT JOIN account s ON s.id = p.suggested_account_id
		WHERE p.household_id = $1 AND p.member_id = $2 AND p.status = $3
		ORDER BY p.id DESC LIMIT $4`, c.HouseholdID, c.MemberID, status, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Proposal])
	if out == nil {
		out = []Proposal{}
	}
	return out, err
}

// Categories lists the household's expense and income accounts.
func Categories(ctx context.Context, q db.Q, hh int64) (map[string][]string, error) {
	rows, err := q.Query(ctx, `SELECT kind, name FROM account WHERE household_id = $1 AND kind IN ('expense','income')
		AND closed_on IS NULL ORDER BY name`, hh)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{"expense": {}, "income": {}}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = append(out[k], n)
	}
	return out, rows.Err()
}
