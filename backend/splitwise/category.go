package splitwise

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// Filing a Splitwise expense under a category.
//
// When someone else paid, Sync books the member's share against Expenses:Splitwise. The member can
// say what it was (Food, Travel, ...): the share then moves from Expenses:Splitwise to that category
// in an entry from the same raw event (History folds it into the same row), so it counts in that
// category's spending and in any budget it is tagged to. Splitwise expenses never feed tax.
//
// The choice sticks to the expense: when Splitwise sends a new version, Sync undoes the move on the
// old entry and makes it again on the new one (refile).

var (
	ErrNotSplitwise = errors.New("not a Splitwise expense")
	ErrYouPaid      = errors.New("you paid for this one: change the category on your bank or card payment instead")
)

// EntryLink finds the Splitwise expense behind an entry (any entry of its group): its link id.
func EntryLink(ctx context.Context, q db.Q, hh, entryID int64) (int64, error) {
	var link int64
	err := q.QueryRow(ctx, `SELECT l.id FROM journal_entry e JOIN splitwise_link l ON l.raw_event_id = e.raw_event_id
		WHERE e.id = $1 AND e.household_id = $2 AND l.household_id = $2`, entryID, hh).Scan(&link)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotSplitwise
	}
	return link, err
}

// shareSitting is where the member's share of a Splitwise expense sits now: each expense account
// with money in it across the version's entries (the posted entry and any move), and the total.
func shareSitting(ctx context.Context, q db.Q, rawEvent int64) (map[int64]int64, int64, error) {
	rows, err := q.Query(ctx, `SELECT p.account_id, SUM(p.amount_paise)::bigint FROM journal_entry e
		JOIN posting p ON p.entry_id = e.id JOIN account a ON a.id = p.account_id
		WHERE e.raw_event_id = $1 AND a.kind = 'expense' GROUP BY p.account_id HAVING SUM(p.amount_paise) <> 0`, rawEvent)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	var total int64
	for rows.Next() {
		var acc, amt int64
		if err := rows.Scan(&acc, &amt); err != nil {
			return nil, 0, err
		}
		out[acc] = amt
		total += amt
	}
	return out, total, rows.Err()
}

// SetCategory files the member's share of the Splitwise expense behind link under category catID
// (an expense account). It returns the moving entry, or nil when the share already sits there.
// The member must have owed a share someone else paid; when they paid, their bank entry carries the
// category instead.
func SetCategory(ctx context.Context, q db.Q, hh, linkID, catID int64) (*int64, error) {
	var rawEvent, entry *int64
	var desc string
	var paid *int64
	err := q.QueryRow(ctx, `SELECT raw_event_id, entry_id, description, paid_share_paise FROM splitwise_link
		WHERE id = $1 AND household_id = $2 AND NOT remote_deleted FOR UPDATE`, linkID, hh).Scan(&rawEvent, &entry, &desc, &paid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotSplitwise
	}
	if err != nil {
		return nil, err
	}
	if entry == nil || rawEvent == nil {
		return nil, fmt.Errorf("%w: nothing of yours was booked for it", ErrNotSplitwise)
	}
	if paid != nil && *paid > 0 {
		return nil, ErrYouPaid
	}
	if _, err := q.Exec(ctx, `UPDATE splitwise_link SET category_account_id = $2 WHERE id = $1`, linkID, catID); err != nil {
		return nil, err
	}
	return placeShare(ctx, q, hh, *rawEvent, *entry, catID, desc)
}

// undoMoves reverses the category moves made on an old version of an expense (every entry of its
// raw event besides the version's own entry, not yet reversed), keeping them in the old version's
// row, so a new version starts from Expenses:Splitwise.
func undoMoves(ctx context.Context, q db.Q, hh, rawEvent, versionEntry int64, day time.Time) error {
	rows, err := q.Query(ctx, `SELECT e.id FROM journal_entry e WHERE e.raw_event_id = $1 AND e.id <> $2
		AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry r WHERE r.reverses_id = e.id) ORDER BY e.id`,
		rawEvent, versionEntry)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		rows, err := q.Query(ctx, `SELECT account_id, -amount_paise FROM posting WHERE entry_id = $1 ORDER BY id`, id)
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
		rid := id
		if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: day, Narration: "Splitwise changed: undo its category",
			RawEventID: &rawEvent, CreatedBy: "system", ReversesID: &rid, Postings: ps}); err != nil {
			return err
		}
	}
	return nil
}

// refile files a new version's share under the category the member chose for the expense.
func refile(ctx context.Context, q db.Q, hh, linkID int64, desc string) error {
	var cat, rawEvent, entry, paid *int64
	if err := q.QueryRow(ctx, `SELECT category_account_id, raw_event_id, entry_id, paid_share_paise FROM splitwise_link WHERE id = $1`,
		linkID).Scan(&cat, &rawEvent, &entry, &paid); err != nil {
		return err
	}
	if cat == nil || rawEvent == nil || entry == nil || (paid != nil && *paid > 0) {
		return nil
	}
	_, err := placeShare(ctx, q, hh, *rawEvent, *entry, *cat, desc)
	if errors.Is(err, ErrYouPaid) {
		return nil
	}
	return err
}

// placeShare moves whatever share of the version sits in other expense accounts into catID.
func placeShare(ctx context.Context, q db.Q, hh, rawEvent, entry, catID int64, desc string) (*int64, error) {
	sitting, total, err := shareSitting(ctx, q, rawEvent)
	if err != nil {
		return nil, err
	}
	if total <= 0 {
		return nil, ErrYouPaid
	}
	var ps []ledger.Posting
	var move int64
	for _, acc := range sortedKeys(sitting) {
		if amt := sitting[acc]; acc != catID && amt != 0 {
			ps = append(ps, ledger.Posting{AccountID: acc, Paise: -amt})
			move += amt
		}
	}
	if move == 0 {
		return nil, nil
	}
	ps = append(ps, ledger.Posting{AccountID: catID, Paise: move})
	var date time.Time
	if err := q.QueryRow(ctx, `SELECT entry_date FROM journal_entry WHERE id = $1`, entry).Scan(&date); err != nil {
		return nil, err
	}
	id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: date, Narration: "Categorised: Splitwise: " + desc,
		RawEventID: &rawEvent, CreatedBy: "user", Postings: ps})
	if err != nil {
		return nil, err
	}
	return &id, nil
}
