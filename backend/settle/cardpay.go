package settle

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/cardpay"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// CardPayments files every payment into a credit card not yet filed as a transfer: captured ones
// still waiting for an answer or already booked (as income, before this existed), and statement
// lines posted to Income:Uncategorized. Repeat messages of one payment are left out. Each then waits
// in the clearing account for the bank's debit (PairTransfers). It returns how many were filed.
// Idempotent: a filed payment has a card_payment row.
func CardPayments(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	type cand struct {
		pid      int64
		reg      *int64
		cp, text string
	}
	rows, err := q.Query(ctx, `SELECT p.id, p.registry_id, COALESCE(p.counterparty, ''), COALESCE(r.body_redacted, '')
		FROM txn_proposal p
		JOIN account_registry ar ON ar.id = p.registry_id AND ar.kind = 'card'
		LEFT JOIN raw_event r ON r.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.direction = 'credit' AND p.status IN ('pending','confirmed','edited','auto_posted')
		  AND NOT EXISTS (SELECT 1 FROM card_payment c WHERE c.proposal_id = p.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE p.entry_id IN (t.out_entry_id, t.in_entry_id))
		ORDER BY p.id`, hh)
	if err != nil {
		return 0, err
	}
	var cs []cand
	var c cand
	if _, err := pgx.ForEachRow(rows, []any{&c.pid, &c.reg, &c.cp, &c.text}, func() error {
		if cardpay.Looks(c.cp, c.text) {
			cs = append(cs, c)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	n := 0
	for _, c := range cs {
		if _, err := capture.FileCardPayment(ctx, q, hh, c.pid, now); err != nil {
			return n, err
		}
		n++
	}

	// Statement lines into a card booked as income (imported before card payments were told apart).
	type line struct {
		entry, reg, counter, paise int64
		day                        time.Time
		narr                       string
	}
	rows, err = q.Query(ctx, `SELECT e.id, r.id, x.account_id, p.amount_paise, e.entry_date, e.narration
		FROM journal_entry e
		JOIN raw_event re ON re.id = e.raw_event_id AND re.source = 'csv'
		JOIN posting p ON p.entry_id = e.id AND p.amount_paise > 0
		JOIN account_registry r ON r.account_id = p.account_id AND r.kind = 'card'
		JOIN posting x ON x.entry_id = e.id AND x.id <> p.id
		JOIN account a ON a.id = x.account_id AND a.kind = 'income'
		WHERE e.household_id = $1 AND e.reverses_id IS NULL
		  AND (SELECT count(*) FROM posting y WHERE y.entry_id = e.id) = 2
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM card_payment c WHERE c.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE e.id IN (t.out_entry_id, t.in_entry_id))
		ORDER BY e.id`, hh)
	if err != nil {
		return n, err
	}
	var ls []line
	var l line
	if _, err := pgx.ForEachRow(rows, []any{&l.entry, &l.reg, &l.counter, &l.paise, &l.day, &l.narr}, func() error {
		if cardpay.Looks(l.narr) {
			ls = append(ls, l)
		}
		return nil
	}); err != nil {
		return n, err
	}
	if len(ls) == 0 {
		return n, nil
	}
	clearing, err := ledger.SystemAccount(ctx, q, hh, ledger.KeyTransfers)
	if err != nil {
		return n, err
	}
	for _, l := range ls {
		var raw *int64
		if err := q.QueryRow(ctx, `SELECT raw_event_id FROM journal_entry WHERE id = $1`, l.entry).Scan(&raw); err != nil {
			return n, err
		}
		re, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: l.day, CreatedBy: "system", RawEventID: raw,
			Narration: "Card bill payment: a transfer, not income",
			Postings:  []ledger.Posting{{AccountID: l.counter, Paise: l.paise}, {AccountID: clearing, Paise: -l.paise}}})
		if err != nil {
			return n, err
		}
		if _, err := q.Exec(ctx, `INSERT INTO card_payment (household_id, card_registry_id, entry_id, reclass_entry_id, amount_paise, paid_on)
			VALUES ($1, $2, $3, $4, $5, $6)`, hh, l.reg, l.entry, re, l.paise, l.day); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
