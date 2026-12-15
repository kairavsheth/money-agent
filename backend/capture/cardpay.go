package capture

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/cardpay"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// IsCardPayment reports whether a credit on registry account regID, with this counterparty and
// redacted text, is a payment of a credit card's bill (cardpay.Looks).
func IsCardPayment(ctx context.Context, q db.Q, regID *int64, direction, counterparty, text string) (bool, error) {
	if regID == nil || direction != "credit" {
		return false, nil
	}
	var kind string
	if err := q.QueryRow(ctx, `SELECT kind FROM account_registry WHERE id = $1`, *regID).Scan(&kind); err != nil {
		return false, err
	}
	return kind == "card" && cardpay.Looks(counterparty, text), nil
}

// sameCardPayment finds a payment into the card already captured (another SMS or email of the same
// payment: HDFC tells it once when it is made and again when it is processed, a day apart, with no
// reference in either) other than proposal pid. A payment the household rejected doesn't count.
func sameCardPayment(ctx context.Context, q db.Q, hh, regID, amount int64, on time.Time, pid int64) (*int64, error) {
	var id int64
	days := int(cardpay.Window / (24 * time.Hour))
	err := q.QueryRow(ctx, `SELECT p.id FROM txn_proposal p
		WHERE p.household_id = $1 AND p.registry_id = $2 AND p.amount_paise = $3 AND p.direction = 'credit'
		  AND p.id <> $4 AND p.status <> 'rejected'
		  AND p.occurred_on BETWEEN $5::date - $6::int AND $5::date + $6::int
		ORDER BY p.id LIMIT 1`,
		hh, regID, amount, pid, on.Format("2006-01-02"), days).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &id, err
}

// FileCardPayment books proposal pid, a payment into a credit card, as money moved between the
// household's own accounts: the card side goes to the transfer clearing account (neither income nor
// spending, and no question for anyone) and waits there for the bank's debit, from an SMS or a
// statement line, which settle.PairTransfers pairs with it. Only that match says which account paid.
//
// A second message about a payment already filed (the same amount into the same card within
// cardpay.Window) is the same payment: it is kept as a source of the first and left out, and
// anything it had posted is taken back. It reports the proposal the payment is filed under.
func FileCardPayment(ctx context.Context, q db.Q, hh, pid int64, now time.Time) (int64, error) {
	var pr proposalRow
	err := q.QueryRow(ctx, `SELECT id, household_id, status, direction, amount_paise, occurred_on, registry_id, entry_id,
		category_account_id, counterparty, merchant_key, raw_event_id FROM txn_proposal WHERE id = $1 AND household_id = $2 FOR UPDATE`, pid, hh).
		Scan(&pr.id, &pr.hh, &pr.status, &pr.direction, &pr.amount, &pr.occurredOn, &pr.regID, &pr.entryID,
			&pr.category, &pr.counterparty, &pr.merchant, &pr.rawEvent)
	if err != nil {
		return 0, err
	}
	if pr.regID == nil {
		return 0, ErrInvalid
	}
	// Posted by a statement line: that line is the payment itself, whatever else was told about it.
	var fromStatement bool
	if pr.entryID != nil {
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry e JOIN raw_event r ON r.id = e.raw_event_id
			WHERE e.id = $1 AND r.source = 'csv')`, *pr.entryID).Scan(&fromStatement); err != nil {
			return 0, err
		}
	}
	if !fromStatement {
		first, err := sameCardPayment(ctx, q, hh, *pr.regID, pr.amount, pr.occurredOn, pid)
		if err != nil {
			return 0, err
		}
		if first != nil && *first < pid {
			return *first, dropRepeat(ctx, q, pr, *first, now)
		}
	}
	clearing, err := ledger.SystemAccount(ctx, q, hh, ledger.KeyTransfers)
	if err != nil {
		return 0, err
	}
	if _, err := PostTransfer(ctx, q, pid, clearing, now); err != nil {
		return 0, err
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET decided_by = 'card_payment' WHERE id = $1 AND status = 'confirmed' AND decided_by = 'transfer'`, pid); err != nil {
		return 0, err
	}
	_, err = q.Exec(ctx, `INSERT INTO card_payment (household_id, card_registry_id, proposal_id, amount_paise, paid_on)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (proposal_id) DO NOTHING`, hh, *pr.regID, pid, pr.amount, pr.occurredOn)
	return pid, err
}

// dropRepeat leaves out pr, a repeat message of the card payment filed as proposal first: its text
// becomes a source of the first, and money it had posted is taken back.
func dropRepeat(ctx context.Context, q db.Q, pr proposalRow, first int64, now time.Time) error {
	return leaveOut(ctx, q, pr, first, now, "Same card payment told twice: left out", "Same card payment as an earlier message")
}

// leaveOut keeps pr's message as a source of proposal first and takes back anything pr posted
// (narration on the taking-back entry, note on pr unless it has one).
func leaveOut(ctx context.Context, q db.Q, pr proposalRow, first int64, now time.Time, narration, note string) error {
	if err := noteSource(ctx, q, pr.hh, pr.rawEvent, first); err != nil {
		return err
	}
	if pr.entryID != nil && pr.status != "pending" {
		// Everything posted for it (the entry and any category moves) carries its raw event: post the
		// opposite of what is left on each account so the repeat nets to nothing.
		rows, err := q.Query(ctx, `SELECT p.account_id, -sum(p.amount_paise)::bigint FROM posting p
			JOIN journal_entry e ON e.id = p.entry_id
			WHERE e.household_id = $1 AND (e.raw_event_id = $2 OR e.id = $3)
			GROUP BY p.account_id HAVING sum(p.amount_paise) <> 0 ORDER BY p.account_id`, pr.hh, pr.rawEvent, *pr.entryID)
		if err != nil {
			return err
		}
		ps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ledger.Posting, error) {
			var p ledger.Posting
			return p, r.Scan(&p.AccountID, &p.Paise)
		})
		if err != nil {
			return err
		}
		if len(ps) > 0 {
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: pr.hh, Date: pr.occurredOn,
				Narration: narration, RawEventID: &pr.rawEvent, CreatedBy: "system",
				Postings: ps}); err != nil {
				return err
			}
		}
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'rejected', decided_by = 'duplicate', decided_at = $2,
		note = COALESCE(note, $3) WHERE id = $1`, pr.id, now, note); err != nil {
		return err
	}
	ans, _ := json.Marshal(map[string]any{"duplicate_of": first})
	_, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
		WHERE proposal_id = $1 AND status IN ('pending','digested')`, pr.id, now, ans)
	return err
}
