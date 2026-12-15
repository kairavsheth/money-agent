// Package settle pairs money moved between household accounts and works out what members and the
// family pool owe each other (spec, Family settlements). Balances are derived from the three facts,
// the settlement policies and the transfers; nothing is posted by hand.
package settle

import (
	"context"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/cardpay"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// pairWindow: a transfer's two sides land within this many days of each other.
const pairWindow = 2 * 24 * time.Hour

// side is one half of a possible transfer: an unanswered phone proposal or a posted entry.
type side struct {
	proposal *int64
	entry    *int64
	reg      int64
	card     bool  // the account is a credit card: its payments can take days to reach it
	amount   int64 // positive
	out      bool  // money left the account
	date     time.Time
	// filed: a member already said it was a transfer, so it sits in the clearing account and
	// only waits for its other side.
	filed bool
	// reclass: the entry that already moved a filed statement line to the clearing account.
	reclass *int64
}

// MarkTransfer files proposal pid as money moved between the household's own accounts: it goes to
// the transfer clearing account (neither spending nor income) and is paired with the other
// account's side now, or whenever that side arrives. It reports whether a pair was booked.
func MarkTransfer(ctx context.Context, q db.Q, hh, pid int64, by, note string, now time.Time) (bool, error) {
	clearing, err := ledger.SystemAccount(ctx, q, hh, ledger.KeyTransfers)
	if err != nil {
		return false, err
	}
	if _, err := capture.PostTransfer(ctx, q, pid, clearing, now); err != nil {
		return false, err
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET decided_by = $2, note = NULLIF($3, '') WHERE id = $1`, pid, by, note); err != nil {
		return false, err
	}
	// The member says it is a transfer after all.
	if _, err := q.Exec(ctx, `DELETE FROM not_transfer WHERE entry_id = (SELECT entry_id FROM txn_proposal WHERE id = $1)`, pid); err != nil {
		return false, err
	}
	if _, err := PairTransfers(ctx, q, hh, now); err != nil {
		return false, err
	}
	var paired bool
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM household_transfer t JOIN txn_proposal p ON p.entry_id IN (t.out_entry_id, t.in_entry_id)
		WHERE p.id = $1)`, pid).Scan(&paired)
	return paired, err
}

// PairTransfers finds debits and credits of the same amount on two different household accounts
// within two days of each other, and books both through the transfer clearing account so they are
// neither spending nor income. Only unambiguous pairs are booked. It returns how many.
func PairTransfers(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	clearing, err := ledger.SystemAccount(ctx, q, hh, ledger.KeyTransfers)
	if err != nil {
		return 0, err
	}
	if err := unpairCardPurchases(ctx, q, hh); err != nil {
		return 0, err
	}
	sides, err := candidates(ctx, q, hh, clearing, now)
	if err != nil {
		return 0, err
	}
	match := func(a, b side) bool {
		d := a.date.Sub(b.date)
		w := pairWindow
		if a.card || b.card {
			w = cardpay.Window
		}
		// Money leaving a card is a purchase: a card is never the paying side of a transfer
		// unless a member filed it as one.
		if (a.out && a.card && !a.filed) || (b.out && b.card && !b.filed) {
			return false
		}
		return a.out != b.out && a.reg != b.reg && a.amount == b.amount && d <= w && d >= -w
	}
	n := 0
	for i, o := range sides {
		if !o.out {
			continue
		}
		var only = -1
		for j, in := range sides {
			if match(o, in) {
				if only >= 0 {
					only = -2
					break
				}
				only = j
			}
		}
		if only < 0 {
			continue
		}
		// The credit must have this debit as its only match too.
		mutual := true
		for k, other := range sides {
			if k != i && match(other, sides[only]) {
				mutual = false
				break
			}
		}
		if !mutual {
			continue
		}
		if err := book(ctx, q, hh, clearing, o, sides[only], now); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func candidates(ctx context.Context, q db.Q, hh, clearing int64, now time.Time) ([]side, error) {
	since := now.AddDate(0, 0, -90)
	var out []side
	// Phone proposals nobody has answered yet (a transfer shouldn't need a question).
	rows, err := q.Query(ctx, `SELECT p.id, p.entry_id, p.registry_id, ar.kind = 'card', p.amount_paise, p.direction = 'debit',
		COALESCE(p.occurred_at, p.occurred_on::timestamptz), p.status <> 'pending'
		FROM txn_proposal p JOIN account_registry ar ON ar.id = p.registry_id
		WHERE p.household_id = $1 AND p.registry_id IS NOT NULL AND p.occurred_on >= $2
		  AND (p.status = 'pending' OR (p.status IN ('confirmed','edited','auto_posted') AND p.category_account_id = $3 AND p.entry_id IS NOT NULL))
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE p.entry_id IN (t.out_entry_id, t.in_entry_id))
		  AND (p.status <> 'pending' OR NOT EXISTS (SELECT 1 FROM not_transfer nt WHERE nt.entry_id = p.entry_id))`, hh, since, clearing)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s side
		var pid int64
		if err := rows.Scan(&pid, &s.entry, &s.reg, &s.card, &s.amount, &s.out, &s.date, &s.filed); err != nil {
			rows.Close()
			return nil, err
		}
		s.proposal = &pid
		out = append(out, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Posted entries (statement lines) of one registry account against one other, non-registry
	// account, that no phone proposal, transfer or Splitwise match explains already. A card payment's
	// line is already filed: posted against the clearing account, or moved there (card_payment).
	rows, err = q.Query(ctx, `SELECT e.id, r.id, r.kind = 'card', abs(p.amount_paise), p.amount_paise < 0, e.entry_date::timestamptz,
		EXISTS (SELECT 1 FROM posting x WHERE x.entry_id = e.id AND x.account_id = $3) OR cp.reclass_entry_id IS NOT NULL,
		cp.reclass_entry_id
		FROM journal_entry e
		LEFT JOIN card_payment cp ON cp.entry_id = e.id
		JOIN posting p ON p.entry_id = e.id
		JOIN account_registry r ON r.account_id = p.account_id
		WHERE e.household_id = $1 AND e.entry_date >= $2 AND e.reverses_id IS NULL
		  AND (SELECT count(*) FROM posting x WHERE x.entry_id = e.id) = 2
		  AND NOT EXISTS (SELECT 1 FROM posting x JOIN account_registry rx ON rx.account_id = x.account_id
		                  WHERE x.entry_id = e.id AND x.id <> p.id)
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE e.id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM not_transfer nt WHERE nt.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.bank_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM raw_event re WHERE re.id = e.raw_event_id AND re.source = 'splitwise')`, hh, since, clearing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s side
		var eid int64
		if err := rows.Scan(&eid, &s.reg, &s.card, &s.amount, &s.out, &s.date, &s.filed, &s.reclass); err != nil {
			return nil, err
		}
		s.entry = &eid
		out = append(out, s)
	}
	return out, rows.Err()
}

// book moves both sides into the clearing account and records the pair.
func book(ctx context.Context, q db.Q, hh, clearing int64, o, in side, now time.Time) error {
	post := func(s side) (entry, reclass *int64, err error) {
		if s.filed {
			return s.entry, s.reclass, nil
		}
		if s.proposal != nil {
			e, err := capture.PostTransfer(ctx, q, *s.proposal, clearing, now)
			return e, nil, err
		}
		// A statement line: move its other posting (Uncategorized, usually) to the clearing account.
		var counter, paise int64
		var day time.Time
		if err := q.QueryRow(ctx, `SELECT p.account_id, p.amount_paise, e.entry_date FROM posting p JOIN journal_entry e ON e.id = p.entry_id
			WHERE p.entry_id = $1 AND NOT EXISTS (SELECT 1 FROM account_registry r WHERE r.account_id = p.account_id)`, *s.entry).
			Scan(&counter, &paise, &day); err != nil {
			return nil, nil, err
		}
		id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: day, CreatedBy: "system",
			Narration: "Transfer between household accounts",
			Postings:  []ledger.Posting{{AccountID: counter, Paise: -paise}, {AccountID: clearing, Paise: paise}}})
		return s.entry, &id, err
	}
	outEntry, outRe, err := post(o)
	if err != nil {
		return err
	}
	inEntry, inRe, err := post(in)
	if err != nil {
		return err
	}
	if outEntry == nil || inEntry == nil {
		return fmt.Errorf("transfer side was not posted")
	}
	_, err = q.Exec(ctx, `INSERT INTO household_transfer (household_id, out_entry_id, in_entry_id, from_registry_id, to_registry_id,
		amount_paise, out_reclass_entry_id, in_reclass_entry_id, method) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'auto')`,
		hh, *outEntry, *inEntry, o.reg, in.reg, o.amount, outRe, inRe)
	return err
}
