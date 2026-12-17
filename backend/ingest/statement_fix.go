package ingest

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// A statement reading that didn't add up (lines dropped or misplaced by the text layer) is taken
// back by listing its raw events in statement_void: the lines' entries are reversed, so its
// postings net to nothing, and the file can be imported again from a better reading, which reuses
// the same raw events (they are immutable and keyed on the line).

const opening = "Opening balance from statement"

// undoLine reverses what a statement line posted. A capture already answered against the line
// (its category moved off the line's entry) gets its own copy of the line first, so the answer
// keeps its money on the account; a capture still waiting is freed for another line.
func undoLine(ctx context.Context, q db.Q, hh, rawEvent int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT e.id FROM journal_entry e WHERE e.household_id = $1 AND e.raw_event_id = $2
		AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id) ORDER BY e.id`, hh, rawEvent)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		type answered struct{ ID, RawEvent int64 }
		rs, err := q.Query(ctx, `SELECT id, raw_event_id FROM txn_proposal WHERE entry_id = $1 AND status <> 'pending' ORDER BY id`, id)
		if err != nil {
			return 0, err
		}
		keep, err := pgx.CollectRows(rs, pgx.RowToStructByPos[answered])
		if err != nil {
			return 0, err
		}
		for _, p := range keep {
			var date time.Time
			var narr string
			if err := q.QueryRow(ctx, `SELECT entry_date, narration FROM journal_entry WHERE id = $1`, id).Scan(&date, &narr); err != nil {
				return 0, err
			}
			ps, err := q.Query(ctx, `SELECT account_id, amount_paise FROM posting WHERE entry_id = $1 ORDER BY id`, id)
			if err != nil {
				return 0, err
			}
			postings, err := pgx.CollectRows(ps, func(r pgx.CollectableRow) (ledger.Posting, error) {
				var x ledger.Posting
				return x, r.Scan(&x.AccountID, &x.Paise)
			})
			if err != nil {
				return 0, err
			}
			raw := p.RawEvent
			own, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: date, Narration: narr, RawEventID: &raw,
				CreatedBy: "system", Postings: postings})
			if err != nil {
				return 0, err
			}
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = $2 WHERE id = $1`, p.ID, own); err != nil {
				return 0, err
			}
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = NULL WHERE entry_id = $1 AND status = 'pending'`, id); err != nil {
			return 0, err
		}
		if _, err := ledger.Reverse(ctx, q, hh, id, "Statement line taken back: the reading didn't add up", "system"); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// reuseVoided takes a voided raw event back for a new reading of its statement: what it posted is
// undone, and the new reading posts again on it. It returns 0 when sourceRef names no voided event.
func reuseVoided(ctx context.Context, q db.Q, hh int64, sourceRef string) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `DELETE FROM statement_void v USING raw_event r
		WHERE v.raw_event_id = r.id AND r.household_id = $1 AND r.source = 'csv' AND r.source_ref = $2 RETURNING r.id`,
		hh, sourceRef).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	_, err = undoLine(ctx, q, hh, id)
	return id, err
}

// ReverseVoided undoes every statement line still standing on a voided raw event, and frees
// captures still waiting on a statement line that was taken back. It runs as the system.
func ReverseVoided(ctx context.Context, q db.Q, hh int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT e.raw_event_id FROM journal_entry e JOIN statement_void v ON v.raw_event_id = e.raw_event_id
		WHERE e.household_id = $1 AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id)
		ORDER BY 1`, hh)
	if err != nil {
		return 0, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range raws {
		k, err := undoLine(ctx, q, hh, r)
		if err != nil {
			return n, err
		}
		n += k
	}
	_, err = q.Exec(ctx, `UPDATE txn_proposal p SET entry_id = NULL WHERE p.household_id = $1 AND p.status = 'pending'
		AND EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = p.entry_id)`, hh)
	return n, err
}

// SyncOpenings keeps each account's opening balance in step with its earliest statement balance.
// Whatever the books lack at that first balance came before any statement, so it is the opening
// balance, never a missing payment. Statements arrive in any order (a backfill reads the newest
// first) and phone alerts may already have posted older payments, so the opening is checked on
// every run: an opening dated after the earliest balance is reversed, and the difference left at
// the earliest balance is posted as the opening. It runs as the system.
func SyncOpenings(ctx context.Context, q db.Q, hh int64) (int, error) {
	type first struct {
		AccountID, RawEvent int64
		AsOf                time.Time
		Balance             int64
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (b.account_id) b.account_id, b.raw_event_id, b.as_of, b.balance_paise
		FROM balance_assertion b WHERE b.household_id = $1 AND b.raw_event_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM balance_assertion o WHERE o.account_id = b.account_id AND o.as_of = b.as_of
		      AND o.balance_paise <> b.balance_paise)
		  -- A statement's opening balance dated inside an older statement's period: the older one's
		  -- own lines and balances decide that day (a line valued across the edge counts on both).
		  AND NOT EXISTS (SELECT 1 FROM statement_import si JOIN statement_import o ON o.registry_id = si.registry_id AND o.id <> si.id
		      WHERE si.raw_event_id = b.raw_event_id AND b.as_of = si.period_from - 1
		        AND b.as_of BETWEEN o.period_from AND o.period_to)
		ORDER BY b.account_id, b.as_of, b.id`, hh)
	if err != nil {
		return 0, err
	}
	firsts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[first])
	if err != nil {
		return 0, err
	}
	var equity int64
	n := 0
	for _, f := range firsts {
		rs, err := q.Query(ctx, `SELECT e.id FROM journal_entry e JOIN posting p ON p.entry_id = e.id AND p.account_id = $2
			WHERE e.household_id = $1 AND e.narration = $3 AND e.entry_date > $4 AND e.reverses_id IS NULL
			  AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id) ORDER BY e.id`,
			hh, f.AccountID, opening, f.AsOf)
		if err != nil {
			return n, err
		}
		late, err := pgx.CollectRows(rs, pgx.RowTo[int64])
		if err != nil {
			return n, err
		}
		for _, id := range late {
			if _, err := ledger.Reverse(ctx, q, hh, id, "Opening balance moved to an earlier statement", "system"); err != nil {
				return n, err
			}
			n++
		}
		have, err := ledger.Balance(ctx, q, f.AccountID, f.AsOf)
		if err != nil {
			return n, err
		}
		d := f.Balance - have
		if d == 0 {
			continue
		}
		if equity == 0 {
			if equity, err = ledger.SystemAccount(ctx, q, hh, ledger.KeyOpeningBalances); err != nil {
				return n, err
			}
		}
		raw := f.RawEvent
		if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: f.AsOf, Narration: opening, RawEventID: &raw,
			CreatedBy: "system", Postings: []ledger.Posting{{AccountID: f.AccountID, Paise: d}, {AccountID: equity, Paise: -d}}}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
