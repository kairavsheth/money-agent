package capture

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/match"
)

// StatementResult counts what ReconcileStatements did.
type StatementResult struct {
	Linked  int `json:"linked"`  // waiting captures given their statement line
	Merged  int `json:"merged"`  // statement lines that repeated a capture already in the books
	Repeats int `json:"repeats"` // second alerts of one payment, left out
}

// lineDays is how far a statement line's date may be from the alert's (posting vs value dates,
// alerts that arrive the next morning).
const lineDays = 3

type stmtLine struct {
	entry, raw, reg int64
	date            time.Time
	paise           int64
	text            string
}

type stmtCapture struct {
	id, raw, reg int64
	date         time.Time
	paise        int64 // signed, as on the account
	entry        *int64
	ref, text    string
}

// ReconcileStatements matches statement lines with the household's captured payments (SMS,
// notifications, mail) on the same account, whichever came first and whoever captured them. The
// import does this only for its own member's captures, since a member can't change another
// member's (a joint account's alerts reach every holder's phone), so it runs here as the system:
//
//   - a capture still waiting for its answer gets the line's entry, and its answer categorises it;
//   - a capture already posted makes the line a repeat: the line's entry is reversed and the line
//     recorded as confirming the capture's entry;
//   - a capture left over where the statement has no line for it, while a line of the same amount
//     nearby is already another capture's, is the same payment told twice (HDFC's "UPDATE: debited"
//     and its "PAYMENT ALERT" for one mandate debit, hours apart): it is left out as a repeat.
//
// Pairs go by reference, then the nearest date, then the closest wording.
func ReconcileStatements(ctx context.Context, q db.Q, hh int64, now time.Time) (StatementResult, error) {
	var res StatementResult
	// A line already found to confirm a capture's entry that comes back on its raw event (its
	// statement was taken back and read again) is that capture's repeat again.
	ar, err := q.Query(ctx, `SELECT e.id FROM journal_entry e
		JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv' AND r.source_ref LIKE 'stmt:%'
		WHERE e.household_id = $1 AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal p WHERE p.entry_id = e.id)
		  AND EXISTS (SELECT 1 FROM raw_event_entry k JOIN journal_entry c ON c.id = k.entry_id
		      WHERE k.raw_event_id = e.raw_event_id AND k.kind = 'statement_line' AND c.id <> e.id AND c.reverses_id IS NULL
		        AND NOT EXISTS (SELECT 1 FROM journal_entry y WHERE y.reverses_id = c.id))
		ORDER BY e.id`, hh)
	if err != nil {
		return res, err
	}
	again, err := pgx.CollectRows(ar, pgx.RowTo[int64])
	if err != nil {
		return res, err
	}
	for _, id := range again {
		if _, err := ledger.Reverse(ctx, q, hh, id, "Statement line of a payment already in the books", "system"); err != nil {
			return res, err
		}
		res.Merged++
	}
	lr, err := q.Query(ctx, `SELECT e.id, r.id, reg.id, e.entry_date, po.amount_paise, COALESCE(r.body_redacted, '')
		FROM journal_entry e
		JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv' AND r.source_ref LIKE 'stmt:%'
		JOIN account_registry reg ON reg.household_id = e.household_id AND r.source_ref LIKE 'stmt:' || reg.id || ':%'
		JOIN posting po ON po.entry_id = e.id AND po.account_id = reg.account_id
		WHERE e.household_id = $1 AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal p WHERE p.entry_id = e.id)
		ORDER BY e.entry_date, e.id`, hh)
	if err != nil {
		return res, err
	}
	lines, err := pgx.CollectRows(lr, func(r pgx.CollectableRow) (stmtLine, error) {
		var l stmtLine
		return l, r.Scan(&l.entry, &l.raw, &l.reg, &l.date, &l.paise, &l.text)
	})
	if err != nil {
		return res, err
	}
	// Captures on accounts with statement lines: waiting (nothing posted), or posted on their own
	// entry that no statement line confirms yet. A line of a reading taken back (statement_void)
	// confirms nothing: the new reading's line (a new raw event when its wording differs) takes over.
	cr, err := q.Query(ctx, `SELECT p.id, p.raw_event_id, p.registry_id, p.occurred_on,
		  CASE p.direction WHEN 'debit' THEN -p.amount_paise ELSE p.amount_paise END, p.entry_id,
		  COALESCE(p.reference, ''), COALESCE(p.counterparty, '')
		FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id AND r.source <> 'csv'
		JOIN account_registry reg ON reg.id = p.registry_id
		WHERE p.household_id = $1 AND p.status <> 'rejected'
		  AND EXISTS (SELECT 1 FROM statement_import i WHERE i.registry_id = p.registry_id)
		  AND (p.entry_id IS NULL AND p.status = 'pending'
		    OR EXISTS (SELECT 1 FROM journal_entry e JOIN posting po ON po.entry_id = e.id AND po.account_id = reg.account_id
		        WHERE e.id = p.entry_id AND e.raw_event_id = p.raw_event_id AND e.reverses_id IS NULL
		          AND po.amount_paise = CASE p.direction WHEN 'debit' THEN -p.amount_paise ELSE p.amount_paise END
		          AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id)
		          AND NOT EXISTS (SELECT 1 FROM raw_event_entry k WHERE k.entry_id = e.id AND k.kind = 'statement_line'
		              AND NOT EXISTS (SELECT 1 FROM statement_void v WHERE v.raw_event_id = k.raw_event_id))))
		ORDER BY p.occurred_on, p.id`, hh)
	if err != nil {
		return res, err
	}
	caps, err := pgx.CollectRows(cr, func(r pgx.CollectableRow) (stmtCapture, error) {
		var c stmtCapture
		return c, r.Scan(&c.id, &c.raw, &c.reg, &c.date, &c.paise, &c.entry, &c.ref, &c.text)
	})
	if err != nil {
		return res, err
	}

	type pair struct {
		l, c   int
		refHit bool
		days   int
		text   float64
	}
	byKey := map[[2]int64][]int{}
	for i, l := range lines {
		k := [2]int64{l.reg, l.paise}
		byKey[k] = append(byKey[k], i)
	}
	var pairs []pair
	for ci, c := range caps {
		for _, li := range byKey[[2]int64{c.reg, c.paise}] {
			l := lines[li]
			d := match.DayDistance(l.date, c.date)
			if d > lineDays {
				continue
			}
			squashed := strings.ToUpper(strings.Join(strings.Fields(l.text), ""))
			ref := len(c.ref) >= 6 && !strings.HasPrefix(strings.ToUpper(c.ref), "XX") && strings.Contains(squashed, strings.ToUpper(c.ref))
			pairs = append(pairs, pair{li, ci, ref, d, match.TextScore(l.text, c.text)})
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		a, b := pairs[i], pairs[j]
		if a.refHit != b.refHit {
			return a.refHit
		}
		if a.days != b.days {
			return a.days < b.days
		}
		if a.text != b.text {
			return a.text > b.text
		}
		if lines[a.l].entry != lines[b.l].entry {
			return lines[a.l].entry < lines[b.l].entry
		}
		return caps[a.c].id < caps[b.c].id
	})
	lineUsed, capUsed := map[int]bool{}, map[int]bool{}
	for _, p := range pairs {
		if lineUsed[p.l] || capUsed[p.c] {
			continue
		}
		lineUsed[p.l], capUsed[p.c] = true, true
		l, c := lines[p.l], caps[p.c]
		if c.entry == nil {
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = $2 WHERE id = $1 AND entry_id IS NULL`, c.id, l.entry); err != nil {
				return res, err
			}
			res.Linked++
			continue
		}
		if _, err := ledger.Reverse(ctx, q, hh, l.entry, "Statement line of a payment already in the books", "system"); err != nil {
			return res, err
		}
		if _, err := q.Exec(ctx, `INSERT INTO raw_event_entry (raw_event_id, entry_id, household_id, kind)
			VALUES ($1, $2, $3, 'statement_line') ON CONFLICT DO NOTHING`, l.raw, *c.entry, hh); err != nil {
			return res, err
		}
		res.Merged++
	}

	// Left over inside a statement's period, with the nearby line of that amount already another
	// capture's: a second alert of one payment.
	for ci, c := range caps {
		if capUsed[ci] {
			continue
		}
		var first *int64
		err := q.QueryRow(ctx, `SELECT o.id FROM txn_proposal o
			WHERE o.household_id = $1 AND o.registry_id = $2 AND o.id <> $3 AND o.raw_event_id <> $4 AND o.status <> 'rejected'
			  AND CASE o.direction WHEN 'debit' THEN -o.amount_paise ELSE o.amount_paise END = $5
			  AND o.occurred_on BETWEEN $6::date - $7::int AND $6::date + $7::int AND o.entry_id IS NOT NULL
			  AND EXISTS (SELECT 1 FROM statement_import i WHERE i.registry_id = $2 AND $6::date BETWEEN i.period_from AND i.period_to)
			  AND (EXISTS (SELECT 1 FROM journal_entry e JOIN raw_event r ON r.id = e.raw_event_id
			               WHERE e.id = o.entry_id AND r.source = 'csv' AND r.source_ref LIKE 'stmt:%'
			                 AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id))
			       OR EXISTS (SELECT 1 FROM raw_event_entry k WHERE k.entry_id = o.entry_id AND k.kind = 'statement_line'))
			ORDER BY abs(o.occurred_on - $6::date), o.id LIMIT 1`,
			hh, c.reg, c.id, c.raw, c.paise, c.date, lineDays).Scan(&first)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return res, err
		}
		keep, drop := *first, c.id
		other, err := loadProposal(ctx, q, hh, *first)
		if err != nil {
			return res, err
		}
		if c.entry != nil && other.status == "pending" {
			// This one is in the books already and the other is still waiting on the statement's
			// line: the line goes to this one, the waiting one is the repeat.
			var line, raw int64
			err := q.QueryRow(ctx, `SELECT e.id, e.raw_event_id FROM journal_entry e JOIN raw_event r ON r.id = e.raw_event_id
				WHERE e.id = $1 AND r.source = 'csv' AND r.source_ref LIKE 'stmt:%'`, *other.entryID).Scan(&line, &raw)
			if err == nil {
				if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = NULL WHERE id = $1`, other.id); err != nil {
					return res, err
				}
				other.entryID = nil
				if _, err := ledger.Reverse(ctx, q, hh, line, "Statement line of a payment already in the books", "system"); err != nil {
					return res, err
				}
				if _, err := q.Exec(ctx, `INSERT INTO raw_event_entry (raw_event_id, entry_id, household_id, kind)
					VALUES ($1, $2, $3, 'statement_line') ON CONFLICT DO NOTHING`, raw, *c.entry, hh); err != nil {
					return res, err
				}
				keep, drop = c.id, other.id
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return res, err
			}
		}
		pr := other
		if drop == c.id {
			if pr, err = loadProposal(ctx, q, hh, c.id); err != nil {
				return res, err
			}
		}
		if err := leaveOut(ctx, q, *pr, keep, now, "Same payment told twice: left out",
			"Same payment as another alert; the statement has it once"); err != nil {
			return res, err
		}
		res.Repeats++
	}
	return res, nil
}
