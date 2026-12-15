package capture

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// DropEmailRepeats finishes migration 360. Payments read from mail were dated when the mail was
// read, so the SMS or notification of the same payment, days or months earlier, was never found as
// the same one and both were kept. The migration moved them to the mail's own time and listed them
// in email_redate; this checks each against the household's SMS and notification payments by the
// rule Propose uses (same amount and direction, and the same reference, or the same account within
// dupWindow) and leaves the repeat out, keeping the mail as a source. Which one stays: the payment a
// member already answered, else the SMS or notification. Each SMS or notification payment absorbs
// at most one mail. It reports how many were left out; the list is emptied as it goes.
func DropEmailRepeats(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT x.proposal_id FROM email_redate x WHERE x.household_id = $1 ORDER BY x.proposal_id`, hh)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	taken := map[int64]bool{}
	dropped := 0
	for _, id := range ids {
		pr, err := loadProposal(ctx, q, hh, id)
		if err != nil {
			return dropped, err
		}
		if pr.status != "rejected" {
			other, err := phoneTwin(ctx, q, hh, id, taken)
			if err != nil {
				return dropped, err
			}
			if other != nil {
				taken[other.id] = true
				keep, drop := other, pr
				// The mail's payment was answered and the SMS's wasn't (and nothing posted it): keep the answer.
				if pr.status != "pending" && other.status == "pending" && other.entryID == nil {
					keep, drop = pr, other
				}
				if err := leaveOut(ctx, q, *drop, keep.id, now, "Same payment told by SMS and mail: left out",
					"Same payment as its SMS or notification"); err != nil {
					return dropped, err
				}
				dropped++
			}
		}
		if _, err := q.Exec(ctx, `DELETE FROM email_redate WHERE proposal_id = $1`, id); err != nil {
			return dropped, err
		}
	}
	return dropped, nil
}

func loadProposal(ctx context.Context, q db.Q, hh, id int64) (*proposalRow, error) {
	var pr proposalRow
	err := q.QueryRow(ctx, `SELECT id, household_id, status, direction, amount_paise, occurred_on, registry_id, entry_id,
		category_account_id, counterparty, merchant_key, raw_event_id FROM txn_proposal WHERE id = $1 AND household_id = $2 FOR UPDATE`, id, hh).
		Scan(&pr.id, &pr.hh, &pr.status, &pr.direction, &pr.amount, &pr.occurredOn, &pr.regID, &pr.entryID,
			&pr.category, &pr.counterparty, &pr.merchant, &pr.rawEvent)
	return &pr, err
}

// phoneTwin is the SMS or notification payment that mail proposal id repeats, if any.
func phoneTwin(ctx context.Context, q db.Q, hh, id int64, taken map[int64]bool) (*proposalRow, error) {
	rows, err := q.Query(ctx, `WITH e AS (
			SELECT p.*, CASE WHEN p.reference ILIKE 'XX%' THEN NULL ELSE p.reference END AS ref
			FROM txn_proposal p WHERE p.id = $1 AND p.household_id = $2)
		SELECT d.id FROM e JOIN txn_proposal d ON d.household_id = e.household_id AND d.id <> e.id
		JOIN raw_event r ON r.id = d.raw_event_id AND r.source <> 'email'
		WHERE d.status <> 'rejected' AND d.amount_paise = e.amount_paise AND d.direction = e.direction
		  AND ((d.reference IS NOT NULL AND d.reference = e.ref)
		       OR (d.registry_id IS NOT DISTINCT FROM e.registry_id
		           AND d.occurred_at BETWEEN e.occurred_at - $3::interval AND e.occurred_at + $3::interval
		           AND (d.reference IS NULL OR e.ref IS NULL)))
		ORDER BY abs(extract(epoch FROM d.occurred_at - e.occurred_at)), d.id`, id, hh, dupWindow)
	if err != nil {
		return nil, err
	}
	cands, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	for _, c := range cands {
		if taken[c] {
			continue
		}
		pr, err := loadProposal(ctx, q, hh, c)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		return pr, err
	}
	return nil, nil
}
