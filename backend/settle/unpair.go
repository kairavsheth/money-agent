package settle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// ErrNoTransfer: no such transfer in the household, or the member is neither side of it.
var ErrNoTransfer = errors.New("transfer not found")

// Counts is a member's answer about money moved between two members' accounts.
const (
	CountsOwed        = "owed"         // a loan, or paying back: the receiver owes the sender
	CountsSupport     = "support"      // given, nobody pays it back
	CountsNotTransfer = "not_transfer" // a purchase paired with an unrelated credit: undo the pair
)

// Answer records what a transfer was: a purpose's key (Purposes), or the older "owed" and
// "support". note keeps the member's own words ("Something else" needs them). member must own (or,
// for the family pool, be the admin of) one of its two accounts. "not_transfer" undoes the pair:
// both sides go back to being asked about.
func Answer(ctx context.Context, q db.Q, hh, member int64, admin bool, transferID int64, answer, note string, now time.Time) error {
	var from, to int64
	var fromFam, toFam bool
	err := q.QueryRow(ctx, `SELECT fr.legal_owner_member_id, fr.is_family_account, tr.legal_owner_member_id, tr.is_family_account
		FROM household_transfer t JOIN account_registry fr ON fr.id = t.from_registry_id JOIN account_registry tr ON tr.id = t.to_registry_id
		WHERE t.id = $1 AND t.household_id = $2`, transferID, hh).Scan(&from, &fromFam, &to, &toFam)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoTransfer
	}
	if err != nil {
		return err
	}
	party := func(owner int64, fam bool) bool { return (!fam && owner == member) || (fam && admin) }
	if !party(from, fromFam) && !party(to, toFam) && !admin {
		return ErrNoTransfer
	}
	if answer == CountsNotTransfer {
		return Unpair(ctx, q, hh, transferID, &member)
	}
	p, ok := PurposeOf(answer)
	if !ok {
		return fmt.Errorf("%w: %q", ErrBadAnswer, answer)
	}
	note = strings.TrimSpace(note)
	if len(note) > 200 {
		note = note[:200]
	}
	_, err = q.Exec(ctx, `UPDATE household_transfer SET counts = $2, purpose = NULLIF($3, ''), counts_note = NULLIF($4, ''),
		counts_by_member_id = $5, counts_at = $6 WHERE id = $1`,
		transferID, p.Counts, p.Key, note, member, now)
	return err
}

// ErrBadAnswer: the answer is none of the purposes.
var ErrBadAnswer = errors.New("not a transfer answer")

// Unpair undoes a transfer pair: each side's money leaves the clearing account for Uncategorized
// (a reclassified statement line has its reclass reversed), a phone proposal goes back to pending
// so its card asks again, and neither entry is offered for pairing again. by is the member who
// said so (nil: the app's own fix).
func Unpair(ctx context.Context, q db.Q, hh, transferID int64, by *int64) error {
	var outE, inE int64
	var outRe, inRe *int64
	err := q.QueryRow(ctx, `DELETE FROM household_transfer WHERE id = $1 AND household_id = $2
		RETURNING out_entry_id, in_entry_id, out_reclass_entry_id, in_reclass_entry_id`, transferID, hh).Scan(&outE, &inE, &outRe, &inRe)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoTransfer
	}
	if err != nil {
		return err
	}
	clearing, err := ledger.SystemAccount(ctx, q, hh, ledger.KeyTransfers)
	if err != nil {
		return err
	}
	createdBy := "system"
	if by != nil {
		createdBy = "user"
	}
	for _, s := range []struct {
		entry   int64
		reclass *int64
	}{{outE, outRe}, {inE, inRe}} {
		if s.reclass != nil {
			if _, err := ledger.Reverse(ctx, q, hh, *s.reclass, "Not a transfer", createdBy); err != nil {
				return err
			}
		} else {
			var inClearing int64
			if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount_paise), 0)::bigint FROM entry_lines($1) WHERE account_id = $2`,
				s.entry, clearing).Scan(&inClearing); err != nil {
				return err
			}
			if inClearing != 0 {
				key := ledger.KeyUncategorizedExpense // money left the account
				if inClearing < 0 {
					key = ledger.KeyUncategorizedIncome
				}
				uncat, err := ledger.SystemAccount(ctx, q, hh, key)
				if err != nil {
					return err
				}
				var day time.Time
				var raw *int64
				var narr string
				if err := q.QueryRow(ctx, `SELECT entry_date, raw_event_id, narration FROM journal_entry WHERE id = $1`, s.entry).
					Scan(&day, &raw, &narr); err != nil {
					return err
				}
				if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: day, RawEventID: raw, CreatedBy: createdBy,
					Narration: "Not a transfer: " + narr,
					Postings:  []ledger.Posting{{AccountID: clearing, Paise: -inClearing}, {AccountID: uncat, Paise: inClearing}}}); err != nil {
					return err
				}
				// Its card asks again; the money now sits in Uncategorized, so filing moves it from there.
				if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'pending', category_account_id = $2, decided_by = NULL, decided_at = NULL
					WHERE entry_id = $1 AND category_account_id = $3`, s.entry, uncat, clearing); err != nil {
					return err
				}
			}
		}
		if _, err := q.Exec(ctx, `INSERT INTO not_transfer (entry_id, household_id, member_id) VALUES ($1, $2, $3)
			ON CONFLICT (entry_id) DO NOTHING`, s.entry, hh, by); err != nil {
			return err
		}
	}
	return nil
}

// unpairCardPurchases undoes pairs the app made where the money left a credit card: a card spend
// is a purchase, not a transfer (prod paired sweets and petrol on a card with unrelated credits of
// the same amount). Pairs a member filed or answered stay.
func unpairCardPurchases(ctx context.Context, q db.Q, hh int64) error {
	rows, err := q.Query(ctx, `SELECT t.id FROM household_transfer t JOIN account_registry fr ON fr.id = t.from_registry_id
		WHERE t.household_id = $1 AND fr.kind = 'card' AND t.method = 'auto' AND t.counts IS NULL
		  AND (t.out_reclass_entry_id IS NOT NULL
		       OR EXISTS (SELECT 1 FROM txn_proposal p WHERE p.entry_id = t.out_entry_id AND p.decided_by = 'transfer'))`, hh)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := Unpair(ctx, q, hh, id, nil); err != nil {
			return err
		}
	}
	return nil
}
