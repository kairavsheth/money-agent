package splitwise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/match"
)

// Matching pairs each Splitwise item that moved the member's own money with the bank or card entry
// that moved it, then reclassifies that entry so nothing is counted twice:
//
//   - An expense the member paid: the bank debit sits in a category (Food, or Uncategorized) at the
//     full amount, while Sync already booked what others owe against Expenses:Splitwise. The reclass
//     moves paid − own share from the category to Expenses:Splitwise, so the category ends at the
//     member's own share and the Splitwise expense account nets to zero for the item.
//   - A settle-up the member received (or paid): the bank credit (debit) sits in a category, usually
//     Income:Uncategorized; the reclass moves the settled amount to the Splitwise settlements
//     clearing account, which Sync moved the other way.
//
// Anything not linked within the date window becomes a splitwise_unmatched inbox item: every
// Splitwise item ends up matched or explained.

// MatchLookback bounds how old a Splitwise item may be and still be matched on each run.
const MatchLookback = 120 * 24 * time.Hour

type MatchResult struct {
	Checked   int `json:"checked"`
	Linked    int `json:"linked"`
	Waiting   int `json:"waiting"`   // still inside the window, nothing clear yet
	Unmatched int `json:"unmatched"` // past the window: an inbox item is open
}

// pending is a Splitwise item waiting for its bank entry.
type pending struct {
	id, member, expenseID int64
	total, share, paid    int64
	payment               bool
	desc                  string
	date                  time.Time
	rawEvent              *int64
	group                 *int64
}

// direction is the sign of the registry posting expected: -1 money left the member's account, +1 it
// arrived.
func (l pending) direction() int64 {
	if l.paid > 0 {
		return -1
	}
	return 1
}

// amount is what the bank entry should show.
func (l pending) amount() int64 {
	if l.payment {
		return l.total
	}
	return l.paid
}

// moved is how much of the bank entry's category leaves for the Splitwise account, in the
// category's own sign convention (positive = out of an expense account the debit landed in).
func (l pending) moved() int64 {
	if l.payment {
		return l.total
	}
	return l.paid - l.share
}

func (l pending) clearingKey() string {
	if l.payment {
		return ledger.KeySplitwiseClearing
	}
	return ledger.KeySplitwiseExpense
}

const pendingCols = `l.id, l.member_id, l.splitwise_expense_id, l.total_paise, l.my_share_paise, l.paid_share_paise,
	l.is_payment, l.description, l.expense_date, l.raw_event_id, l.group_id`

func scanPending(row pgx.Row) (pending, error) {
	var l pending
	err := row.Scan(&l.id, &l.member, &l.expenseID, &l.total, &l.share, &l.paid, &l.payment, &l.desc, &l.date, &l.rawEvent, &l.group)
	return l, err
}

// candidate is a bank entry that may have paid for a Splitwise item.
type candidate struct {
	EntryID int64 `json:"entry_id,omitempty"`
	// ProposalID: a payment card not answered yet (nothing posted): a settle-up files it.
	ProposalID int64   `json:"proposal_id,omitempty"`
	Date       string  `json:"date"`
	Paise      int64   `json:"amount_paise"`
	Narration  string  `json:"narration"`
	Score      float64 `json:"score"`
	account    int64
	date       time.Time
	text       string
}

// Match links every unmatched Splitwise item of the household it can, and opens an inbox item for
// those still unexplained three days after their date. It runs as the system, in a transaction, and
// is idempotent.
func Match(ctx context.Context, q db.Q, householdID int64, now time.Time) (MatchResult, error) {
	var res MatchResult
	today := now.In(ist)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	rows, err := q.Query(ctx, `SELECT `+pendingCols+` FROM splitwise_link l
		WHERE l.household_id = $1 AND NOT l.remote_deleted AND l.currency = 'INR' AND l.entry_id IS NOT NULL
		  AND l.paid_share_paise IS NOT NULL AND l.expense_date >= $2
		  AND (l.paid_share_paise > 0 OR (l.is_payment AND l.my_share_paise > 0))
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.link_id = l.id)
		ORDER BY l.expense_date, l.id`, householdID, today.Add(-MatchLookback))
	if err != nil {
		return res, err
	}
	links, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pending, error) { return scanPending(r) })
	if err != nil {
		return res, err
	}
	// Expenses added from a split ("Add to Splitwise") go to the payment they were made for.
	created, err := linkCreated(ctx, q, householdID)
	if err != nil {
		return res, err
	}
	for _, l := range links {
		if created[l.id] {
			res.Checked++
			res.Linked++
			continue
		}
		res.Checked++
		cands, err := candidates(ctx, q, householdID, l)
		if err != nil {
			return res, fmt.Errorf("splitwise item %d: %w", l.expenseID, err)
		}
		props, err := proposalCandidates(ctx, q, householdID, l)
		if err != nil {
			return res, fmt.Errorf("splitwise item %d: %w", l.expenseID, err)
		}
		cands = append(cands, props...)
		sortCandidates(cands)
		scores := make([]float64, len(cands))
		for i, c := range cands {
			scores[i] = c.Score
		}
		if i, ok := match.Pick(scores); ok {
			c := cands[i]
			if c.ProposalID != 0 {
				// An unanswered payment card. A settle-up files it (money to or from the person);
				// an expense waits for the member to say what their share was.
				if !l.payment || FileProposal == nil {
					res.Waiting++
					continue
				}
				clearing, err := ledger.SystemAccount(ctx, q, householdID, ledger.KeySplitwiseClearing)
				if err != nil {
					return res, err
				}
				if c.EntryID, err = FileProposal(ctx, q, householdID, c.ProposalID, clearing, now); err != nil {
					return res, fmt.Errorf("splitwise item %d: file card %d: %w", l.expenseID, c.ProposalID, err)
				}
			}
			if err := link(ctx, q, householdID, l, c, "auto"); err != nil {
				return res, fmt.Errorf("splitwise item %d: %w", l.expenseID, err)
			}
			res.Linked++
			continue
		}
		if match.DayDistance(today, l.date) <= match.WindowDays || today.Before(l.date) || (!l.payment && hasProposal(cands)) {
			res.Waiting++
			continue
		}
		if err := openUnmatched(ctx, q, householdID, l, cands); err != nil {
			return res, err
		}
		res.Unmatched++
	}
	return res, nil
}

// candidates are the member's bank/card entries that could be this item, scored, best first. Only
// plain two-posting entries on one registry account the member owns or uses are considered, and
// never one already matched, reversed, or paired as a household transfer.
// splitBonus is added to a payment the member already called split ("split with Rohan").
const splitBonus = 0.1

func candidates(ctx context.Context, q db.Q, hh int64, l pending) ([]candidate, error) {
	want := l.amount()
	tol := match.Tolerance(want)
	from := l.date.AddDate(0, 0, -match.WindowDays)
	to := l.date.AddDate(0, 0, match.WindowDays)
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, e.narration, p.account_id, p.amount_paise,
		  COALESCE((SELECT string_agg(tp.counterparty, ' ') FROM txn_proposal tp WHERE tp.entry_id = e.id), ''),
		  EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id AND (tp.spent_for = 'shared' OR cardinality(tp.split_with) > 0
		          OR tp.split_group_id IS NOT NULL)),
		  EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id AND (tp.split_group_id = $8
		          OR (tp.split_shares->>'me')::bigint = $9)),
		  r.legal_owner_member_id = $2 OR EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.member_id = $2)
		FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE e.household_id = $1 AND r.household_id = $1
		  AND (r.legal_owner_member_id = $2 OR EXISTS (SELECT 1 FROM account_access a
		       WHERE a.registry_id = r.id AND a.member_id = $2 AND a.role IN ('manager','user'))
		       OR EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.member_id = $2))
		  AND ((e.entry_date BETWEEN $3 AND $4 AND abs(p.amount_paise) BETWEEN $6 AND $7)
		       OR (e.entry_date BETWEEN $10 AND $4 AND abs(p.amount_paise) = $11))
		  AND sign(p.amount_paise) = $5
		  AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.bank_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE t.out_entry_id = e.id OR t.in_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		  AND (SELECT count(*) FROM posting p2 WHERE p2.entry_id = e.id) = 2
		  AND (SELECT count(*) FROM posting p3 JOIN account_registry r3 ON r3.account_id = p3.account_id
		       WHERE p3.entry_id = e.id) = 1
		ORDER BY e.entry_date, e.id`,
		hh, l.member, from, to, l.direction(), want-tol, want+tol, l.group, l.share, l.date.AddDate(0, 0, -lateDays), want)
	if err != nil {
		return nil, err
	}
	var out []candidate
	var c candidate
	var cp string
	var saidSplit, sameGroup, own bool
	_, err = pgx.ForEachRow(rows, []any{&c.EntryID, &c.date, &c.Narration, &c.account, &c.Paise, &cp, &saidSplit, &sameGroup, &own}, func() error {
		c.text = strings.TrimSpace(c.Narration + " " + cp)
		c.Date = c.date.Format("2006-01-02")
		c.Score = match.Score(match.Candidate{WantPaise: l.scoreWant(c.Paise), GotPaise: c.Paise, WantDate: l.date, GotDate: c.date,
			WantText: l.desc, GotText: c.text})
		// People often add an expense to Splitwise days after paying. An entry of the exact amount
		// in the weeks before is shown as a choice, never linked on its own.
		if c.Score == 0 && c.date.Before(from) {
			c.Score = lateScore
			if own {
				c.Score += 0.05 // the member's own account before one they only use
			}
		}
		// The member said on its card that this payment was split: it is the likelier one.
		if saidSplit && c.Score > 0 {
			c.Score = min(1, c.Score+splitBonus)
		}
		// ... and named this item's Splitwise group, or gave their own share as this item's.
		if sameGroup && c.Score > 0 {
			c.Score = min(1, c.Score+splitBonus)
		}
		if c.Score > 0 {
			out = append(out, c)
		}
		return nil
	})
	sortCandidates(out)
	return out, err
}

// scoreWant is the amount a candidate is scored against. A settle-up is usually paid rounded to
// the rupee (₹206.66 owed, ₹207 sent by UPI), so for settle-ups a difference under ₹1 counts as
// the exact amount.
func (l pending) scoreWant(got int64) int64 {
	want := l.amount()
	if g := abs64(got); l.payment && abs64(g-want) < 100 {
		return g
	}
	return want
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// lateDays is how far before a Splitwise item an exact-amount payment is still offered as a choice;
// lateScore keeps such a payment under match.AutoThreshold.
const (
	lateDays  = 21
	lateScore = 0.4
)

// sortCandidates orders best first, stable on date and id.
func sortCandidates(out []candidate) {
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Score > out[j-1].Score; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
}

func hasProposal(cs []candidate) bool {
	for _, c := range cs {
		if c.ProposalID != 0 {
			return true
		}
	}
	return false
}

// FileProposal posts an unanswered payment card into an account as the system and returns the
// entry (capture.FileForSplitwise, set by package capture). Nil: cards are never filed.
var FileProposal func(ctx context.Context, q db.Q, hh, proposalID, accountID int64, now time.Time) (int64, error)

// proposalCandidates are the member's payment cards still waiting for an answer (nothing posted
// yet) that could be this item: same direction and amount, inside the date window, on an account
// the member owns or uses.
func proposalCandidates(ctx context.Context, q db.Q, hh int64, l pending) ([]candidate, error) {
	want := l.amount()
	tol := match.Tolerance(want)
	dir := "credit"
	if l.direction() < 0 {
		dir = "debit"
	}
	rows, err := q.Query(ctx, `SELECT tp.id, tp.occurred_on, COALESCE(tp.counterparty, ''), tp.amount_paise
		FROM txn_proposal tp
		LEFT JOIN account_registry r ON r.id = tp.registry_id
		WHERE tp.household_id = $1 AND tp.status = 'pending' AND tp.entry_id IS NULL AND tp.direction = $5
		  AND tp.occurred_on BETWEEN $3 AND $4 AND tp.amount_paise BETWEEN $6 AND $7
		  AND (tp.member_id = $2 OR r.legal_owner_member_id = $2 OR EXISTS (SELECT 1 FROM account_access a
		       WHERE a.registry_id = r.id AND a.member_id = $2 AND a.role IN ('manager','user')))
		ORDER BY tp.occurred_on, tp.id`,
		hh, l.member, l.date.AddDate(0, 0, -match.WindowDays), l.date.AddDate(0, 0, match.WindowDays), dir, want-tol, want+tol)
	if err != nil {
		return nil, err
	}
	var out []candidate
	var c candidate
	var amt int64
	_, err = pgx.ForEachRow(rows, []any{&c.ProposalID, &c.date, &c.Narration, &amt}, func() error {
		c.EntryID = 0
		c.Paise = amt * l.direction()
		c.text = c.Narration
		c.Date = c.date.Format("2006-01-02")
		c.Score = match.Score(match.Candidate{WantPaise: l.scoreWant(amt), GotPaise: amt, WantDate: l.date, GotDate: c.date,
			WantText: l.desc, GotText: c.text})
		if c.Score > 0 {
			out = append(out, c)
		}
		return nil
	})
	return out, err
}

// whereItSits is the account holding the bank entry's money now: the category a captured payment
// was put in, else the entry's other posting (Uncategorized for a statement line).
func whereItSits(ctx context.Context, q db.Q, entryID, registryAccount int64) (int64, error) {
	var cat int64
	err := q.QueryRow(ctx, `SELECT category_account_id FROM txn_proposal
		WHERE entry_id = $1 AND category_account_id IS NOT NULL ORDER BY id DESC LIMIT 1`, entryID).Scan(&cat)
	if err == nil {
		return cat, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	err = q.QueryRow(ctx, `SELECT account_id FROM posting WHERE entry_id = $1 AND account_id <> $2 ORDER BY id LIMIT 1`,
		entryID, registryAccount).Scan(&cat)
	return cat, err
}

// reclass moves the Splitwise part of a bank entry from where it sits to the Splitwise account. It
// returns the reclass entry (nil when nothing needs to move) and the account it moved from.
func reclass(ctx context.Context, q db.Q, hh int64, l pending, entryID int64) (*int64, int64, error) {
	var regAcc, regAmt int64
	var date time.Time
	if err := q.QueryRow(ctx, `SELECT p.account_id, p.amount_paise, e.entry_date FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.entry_id = $1 LIMIT 1`, entryID).Scan(&regAcc, &regAmt, &date); err != nil {
		return nil, 0, err
	}
	from, err := whereItSits(ctx, q, entryID, regAcc)
	if err != nil {
		return nil, 0, err
	}
	to, err := ledger.SystemAccount(ctx, q, hh, l.clearingKey())
	if err != nil {
		return nil, 0, err
	}
	// The category holds -regAmt for this entry. Taking m out of it posts -m in the category's own
	// sign: -m for a debit's expense category, +m for a credit's income category.
	m := l.moved()
	if m == 0 || from == to {
		return nil, from, nil
	}
	s := int64(1)
	if regAmt > 0 {
		s = -1
	}
	narr := fmt.Sprintf("Splitwise: %s (others' share)", l.desc)
	if l.payment {
		narr = fmt.Sprintf("Splitwise settle-up: %s", l.desc)
	}
	postings := []ledger.Posting{{AccountID: from, Paise: -s * m}, {AccountID: to, Paise: s * m}}
	// A settle-up paid rounded to the rupee: the paise between the bank amount and Splitwise's go to
	// Expenses:Splitwise, so neither the category nor the clearing account keeps a remainder.
	if full := abs64(regAmt); l.payment && full != m && abs64(full-m) < 100 {
		sw, err := ledger.SystemAccount(ctx, q, hh, ledger.KeySplitwiseExpense)
		if err != nil {
			return nil, 0, err
		}
		postings = []ledger.Posting{{AccountID: from, Paise: -s * full}, {AccountID: to, Paise: s * m}, {AccountID: sw, Paise: s * (full - m)}}
	}
	id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: date, Narration: narr, RawEventID: l.rawEvent,
		CreatedBy: "system", Postings: postings})
	if err != nil {
		return nil, 0, err
	}
	return &id, from, nil
}

func link(ctx context.Context, q db.Q, hh int64, l pending, c candidate, method string) error {
	rc, from, err := reclass(ctx, q, hh, l, c.EntryID)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO splitwise_match (link_id, household_id, bank_entry_id, reclass_entry_id, score, method, from_account_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, l.id, hh, c.EntryID, rc, c.Score, method, from); err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, unmatchedKey(l.id))
	return err
}

func unmatchedKey(linkID int64) string { return fmt.Sprintf("sw-unmatched:%d", linkID) }

// openUnmatched opens (or refreshes) the item asking the member to explain a Splitwise item no bank
// entry matched. A dismissed item stays dismissed: the member has explained it.
func openUnmatched(ctx context.Context, q db.Q, hh int64, l pending, cands []candidate) error {
	var title string
	switch {
	case !l.payment && len(cands) > 0 && (cands[0].Score > lateScore+0.05 || match.TextScore(l.desc, cands[0].text) > 0):
		title = fmt.Sprintf("%s %s on Splitwise: is it the payment to %s on %s?", Rupees(l.amount()), strings.TrimSpace(l.desc),
			shortText(cands[0].Narration), cands[0].date.Format("2 Jan"))
	case !l.payment && len(cands) > 0:
		title = fmt.Sprintf("%s %s on Splitwise: which payment was it?", Rupees(l.amount()), strings.TrimSpace(l.desc))
	case !l.payment:
		title = fmt.Sprintf("%s %s on Splitwise has no matching payment", Rupees(l.amount()), l.desc)
	case l.paid > 0:
		title = fmt.Sprintf("%s Splitwise settle-up you paid (%s) has no matching bank debit", Rupees(l.amount()), l.desc)
	default:
		title = fmt.Sprintf("%s Splitwise settle-up you received (%s) has no matching bank credit", Rupees(l.amount()), l.desc)
	}
	if len(cands) > 5 {
		cands = cands[:5]
	}
	if cands == nil {
		cands = []candidate{}
	}
	payload, err := json.Marshal(map[string]any{"splitwise_link_id": l.id, "splitwise_expense_id": l.expenseID,
		"amount_paise": l.amount(), "date": l.date.Format("2006-01-02"), "description": l.desc, "payment": l.payment,
		"candidates": cands})
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO inbox_item (household_id, member_id, kind, dedupe_key, title, payload)
		VALUES ($1, $2, 'splitwise_unmatched', $3, $4, $5)
		ON CONFLICT (household_id, dedupe_key) DO UPDATE SET title = EXCLUDED.title, payload = EXCLUDED.payload,
		  status = CASE WHEN inbox_item.status = 'dismissed' THEN 'dismissed' ELSE 'open' END,
		  resolved_at = CASE WHEN inbox_item.status = 'dismissed' THEN inbox_item.resolved_at END`,
		hh, l.member, unmatchedKey(l.id), title, payload)
	return err
}

// unmatch undoes a link's match when its Splitwise item changes: the reclass is reversed (never
// edited) and the match forgotten, so the next Match run pairs the new version. A deleted item
// also closes its unmatched inbox item: there is nothing left to explain.
func unmatch(ctx context.Context, q db.Q, hh, linkID int64, deleted bool) error {
	var rc *int64
	err := q.QueryRow(ctx, `SELECT reclass_entry_id FROM splitwise_match WHERE link_id = $1 FOR UPDATE`, linkID).Scan(&rc)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		if rc != nil {
			if err := reverseReclass(ctx, q, hh, *rc, "Splitwise item changed: undo its match"); err != nil {
				return err
			}
		}
		if _, err := q.Exec(ctx, `DELETE FROM splitwise_match WHERE link_id = $1`, linkID); err != nil {
			return err
		}
	}
	if deleted {
		_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, unmatchedKey(linkID))
		return err
	}
	return nil
}

func reverseReclass(ctx context.Context, q db.Q, hh, entryID int64, narr string) error {
	_, err := ledger.Reverse(ctx, q, hh, entryID, narr, "system")
	return err
}

// Recategorized keeps a matched bank entry's reclass in step after its money moves to another
// category (an answer that changes the category of a captured payment, which moves the full amount).
// The old reclass is reversed and a new one is posted from the new category. Call it after
// capture.Place; it does nothing for an entry no Splitwise item is matched to.
func Recategorized(ctx context.Context, q db.Q, hh, bankEntryID int64) error {
	var linkID int64
	var rc, from *int64
	err := q.QueryRow(ctx, `SELECT link_id, reclass_entry_id, from_account_id FROM splitwise_match
		WHERE household_id = $1 AND bank_entry_id = $2 FOR UPDATE`, hh, bankEntryID).Scan(&linkID, &rc, &from)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	l, err := scanPending(q.QueryRow(ctx, `SELECT `+pendingCols+` FROM splitwise_link l WHERE l.id = $1`, linkID))
	if err != nil {
		return err
	}
	var regAcc int64
	if err := q.QueryRow(ctx, `SELECT p.account_id FROM posting p JOIN account_registry r ON r.account_id = p.account_id
		WHERE p.entry_id = $1 LIMIT 1`, bankEntryID).Scan(&regAcc); err != nil {
		return err
	}
	cur, err := whereItSits(ctx, q, bankEntryID, regAcc)
	if err != nil {
		return err
	}
	if from != nil && *from == cur {
		return nil
	}
	if rc != nil {
		if err := reverseReclass(ctx, q, hh, *rc, "Recategorised: redo the Splitwise reclass"); err != nil {
			return err
		}
	}
	newRC, newFrom, err := reclass(ctx, q, hh, l, bankEntryID)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE splitwise_match SET reclass_entry_id = $2, from_account_id = $3 WHERE link_id = $1`,
		linkID, newRC, newFrom)
	return err
}

// Rupees renders paise for people: ₹3,400 or ₹1,23,456.50 (Indian digit grouping; no paise when whole).
func Rupees(p int64) string {
	sign := ""
	if p < 0 {
		sign, p = "-", -p
	}
	whole := fmt.Sprintf("%d", p/100)
	if len(whole) > 3 {
		head, tail := whole[:len(whole)-3], whole[len(whole)-3:]
		var parts []string
		for len(head) > 2 {
			parts = append([]string{head[len(head)-2:]}, parts...)
			head = head[:len(head)-2]
		}
		parts = append([]string{head}, parts...)
		whole = strings.Join(parts, ",") + "," + tail
	}
	if p%100 != 0 {
		return fmt.Sprintf("%s₹%s.%02d", sign, whole, p%100)
	}
	return sign + "₹" + whole
}

// Candidate is a payment a Splitwise item may be: a posted bank or card entry, or an unanswered
// payment card.
type Candidate = candidate

// ErrNotUnpaired: the entry isn't a Splitwise item the member paid that still waits for its payment.
var ErrNotUnpaired = errors.New("not an unmatched Splitwise item")

// Unpaired is a Splitwise item the member paid (or settled) that no bank or card payment matched
// yet, from its ledger entry: the link id and the payments it may be, best first (at most 5).
func Unpaired(ctx context.Context, q db.Q, hh, member, entryID int64) (int64, []Candidate, error) {
	l, err := scanPending(q.QueryRow(ctx, `SELECT `+pendingCols+` FROM splitwise_link l
		WHERE l.household_id = $1 AND l.member_id = $2 AND NOT l.remote_deleted AND l.currency = 'INR'
		  AND l.raw_event_id = (SELECT raw_event_id FROM journal_entry WHERE id = $3)
		  AND l.paid_share_paise IS NOT NULL AND (l.paid_share_paise > 0 OR (l.is_payment AND l.my_share_paise > 0))
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.link_id = l.id)
		ORDER BY l.id DESC LIMIT 1`, hh, member, entryID))
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, ErrNotUnpaired
	}
	if err != nil {
		return 0, nil, err
	}
	cands, err := candidates(ctx, q, hh, l)
	if err != nil {
		return 0, nil, err
	}
	if l.payment {
		// An unanswered card can be filed as a settle-up; an expense's card is answered first.
		props, err := proposalCandidates(ctx, q, hh, l)
		if err != nil {
			return 0, nil, err
		}
		cands = append(cands, props...)
		sortCandidates(cands)
	}
	if len(cands) > 5 {
		cands = cands[:5]
	}
	return l.id, cands, nil
}

// shortText is a narration cut to a card title's length.
func shortText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 32 {
		return string(r[:32]) + "…"
	}
	return s
}
