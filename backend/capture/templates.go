package capture

import (
	"context"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Template lifecycle (AGENTS.md, parsers): a candidate goes active after PromoteAfter confirmed parses
// with no failure; any template is retired after RetireAfter failures.
const (
	PromoteAfter = 5
	RetireAfter  = 2
)

// templateOutcome counts the member's answer for or against the template behind the proposal's parse.
// A confirmed or re-categorised proposal means the amount and direction were right; a rejection
// means the template read something that isn't a transaction of theirs.
func templateOutcome(ctx context.Context, q db.Q, proposalID int64, ok bool) error {
	var tid *int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(parser_id, drafted_template_id) FROM txn_proposal WHERE id = $1`, proposalID).Scan(&tid); err != nil || tid == nil {
		return err
	}
	return TemplateOutcome(ctx, q, *tid, ok)
}

// TemplateOutcome records one confirmed or failed parse and applies promotion and retirement.
func TemplateOutcome(ctx context.Context, q db.Q, templateID int64, ok bool) error {
	col := "failures"
	if ok {
		col = "confirmations"
	}
	_, err := q.Exec(ctx, `UPDATE parser_template SET `+col+` = `+col+` + 1,
		status = CASE
		  WHEN status = 'retired' THEN 'retired'
		  WHEN failures + $3 >= $5 THEN 'retired'
		  WHEN status = 'candidate' AND failures = 0 AND confirmations + $2 >= $4 THEN 'active'
		  ELSE status END
		WHERE id = $1`, templateID, b2i(ok), b2i(!ok), PromoteAfter, RetireAfter)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
