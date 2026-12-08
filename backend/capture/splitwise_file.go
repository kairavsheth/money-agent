package capture

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// A Splitwise settle-up that arrives in the bank as an unanswered payment card ("₹1,000 from
// Rohan, what was it?") is that settle-up: the matcher files the card against the Splitwise
// settlements account, so the money moves between the bank and the person, never as income or
// spending. splitwise can't import capture (capture imports splitwise), so the filing is handed
// over through this hook.
func init() { splitwise.FileProposal = FileForSplitwise }

// FileForSplitwise posts a pending proposal into account catID as the system (decided_by
// "splitwise") and closes its questions. It returns the posted entry.
func FileForSplitwise(ctx context.Context, q db.Q, hh, pid, catID int64, now time.Time) (int64, error) {
	var pr proposalRow
	err := q.QueryRow(ctx, `SELECT status, direction, amount_paise, occurred_on, registry_id, entry_id,
		category_account_id, counterparty, merchant_key, raw_event_id
		FROM txn_proposal WHERE id = $1 AND household_id = $2 FOR UPDATE`, pid, hh).
		Scan(&pr.status, &pr.direction, &pr.amount, &pr.occurredOn, &pr.regID, &pr.entryID,
			&pr.category, &pr.counterparty, &pr.merchant, &pr.rawEvent)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if pr.status != "pending" {
		return 0, fmt.Errorf("%w: that payment is filed already", ErrAnswered)
	}
	pr.id, pr.hh = pid, hh
	if pr.regID == nil {
		if err := ensureProposalRegistry(ctx, q, &pr); err != nil {
			return 0, err
		}
	}
	entry, err := Place(ctx, q, pr, catID, "system", "Splitwise settle-up")
	if err != nil {
		return 0, err
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'confirmed', decided_by = 'splitwise', decided_at = $2,
		entry_id = $3 WHERE id = $1`, pid, now, *entry); err != nil {
		return 0, err
	}
	if _, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = '{"action":"splitwise"}'
		WHERE proposal_id = $1 AND status IN ('pending','digested')`, pid, now); err != nil {
		return 0, err
	}
	return *entry, recordAttribution(ctx, q, pid, false)
}
