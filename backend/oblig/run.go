package oblig

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// RunResult is one pass of the "obligations" tick job.
type RunResult struct {
	CardBillsOpened     int            `json:"card_bills_opened"`
	SubscriptionsOpened int            `json:"subscriptions_opened"`
	MandateCharges      int            `json:"mandate_charges"`
	Match               MatchResult    `json:"match"`
	Escalate            EscalateResult `json:"escalate"`
	Cleared             int            `json:"cleared"` // reminders and overdue cards taken down: their obligation settled
}

// Run is the household's obligations pass: detect subscriptions from the ledger, match (so a payment
// in a new card statement closes the old bill before the new one supersedes it), open card bills from
// imported statements and card notices (kept by package classify, which the tick runs first), match
// their payments, escalate whatever is still open, then take down the cards of whatever is not.
// Idempotent.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (RunResult, error) {
	var res RunResult
	var err error
	if res.SubscriptionsOpened, err = DetectSubscriptions(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("subscriptions: %w", err)
	}
	if res.Match, err = Match(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("match: %w", err)
	}
	if res.MandateCharges, err = MandatesFromLedger(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("mandates: %w", err)
	}
	if res.CardBillsOpened, err = openCardBills(ctx, q, hh, now); err != nil {
		return res, err
	}
	if res.Escalate, err = Escalate(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("escalate: %w", err)
	}
	if res.Cleared, err = ClearSettled(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("clear: %w", err)
	}
	return res, nil
}

// AfterStatement settles what an import just posted: refunds and reimbursements by their credits, card
// bills by the payments into the card (before a newer bill supersedes them), then opens the bills the
// import states and takes down the reminders and overdue cards of whatever it settled. Call it on the
// system pool once a statement import has committed.
func AfterStatement(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	if _, err := Match(ctx, q, hh, now); err != nil {
		return 0, fmt.Errorf("match: %w", err)
	}
	n, err := openCardBills(ctx, q, hh, now)
	if err != nil {
		return n, err
	}
	if _, err := ClearSettled(ctx, q, hh, now); err != nil {
		return n, fmt.Errorf("clear: %w", err)
	}
	return n, nil
}

// openCardBills opens the bills that imports and card notices state, then matches their payments.
func openCardBills(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	n, err := CardBills(ctx, q, hh, now)
	if err != nil {
		return n, fmt.Errorf("card bills: %w", err)
	}
	if _, err := matchCardBills(ctx, q, hh, now); err != nil {
		return n, fmt.Errorf("card bills: %w", err)
	}
	return n, nil
}

// ErrNotFound: no such obligation (or entry) the caller may act on.
var ErrNotFound = errors.New("not found")

// ErrClosed: the obligation is no longer open, or the entry already settles another obligation.
var ErrClosed = errors.New("already settled")

// Close settles an obligation by hand with a ledger entry (matched_by user): the obligation closes,
// except a subscription, which records the charge and rolls to its next period. The caller has
// checked the member may see both; this checks they belong to the household and are still free.
func Close(ctx context.Context, q db.Q, hh, id, entryID int64, now time.Time) error {
	o, err := scanRow(q.QueryRow(ctx, `SELECT `+rowCols+` FROM obligation WHERE household_id = $1 AND id = $2 FOR UPDATE`, hh, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if o.status != "open" && o.status != "escalated" {
		return ErrClosed
	}
	var e Entry
	err = q.QueryRow(ctx, `SELECT e.id, e.entry_date, COALESCE((SELECT p.amount_paise FROM posting p
		  JOIN account_registry r ON r.account_id = p.account_id WHERE p.entry_id = e.id ORDER BY p.id LIMIT 1), 0)
		FROM journal_entry e WHERE e.household_id = $1 AND e.id = $2`, hh, entryID).Scan(&e.ID, &e.Date, &e.Paise)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	linked, err := recordMatch(ctx, q, id, entryID, nil, "user")
	if err != nil {
		return err
	}
	if !linked {
		return ErrClosed
	}
	if o.kind == Subscription && o.matcher.Recurrence != "" {
		_, err := charged(ctx, q, hh, o, e)
		return err
	}
	return closeOblig(ctx, q, id, now)
}
