package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

type Answer struct {
	ProposalID int64  `json:"proposal_id"`
	Action     string `json:"action"` // confirm | change | reject
	Category   string `json:"category,omitempty"`
	Note       string `json:"note,omitempty"`
}

type AnswerResult struct {
	ProposalID int64  `json:"proposal_id"`
	Status     string `json:"status"` // confirmed | edited | rejected
	EntryID    *int64 `json:"entry_id,omitempty"`
}

var (
	ErrNotFound = errors.New("proposal not found")
	ErrAnswered = errors.New("proposal already answered")
	ErrInvalid  = errors.New("invalid answer")
)

var categoryName = regexp.MustCompile(`^(Expenses|Income)(:[A-Z0-9][A-Za-z0-9-]*)+$`)

// Apply records the member's answer to their proposal and posts it. q must be the owner role, in a
// transaction; c is the authenticated caller, who must own the proposal.
//
// A pending proposal is posted (or, when a statement already posted it, moved out of
// Uncategorized). An auto-posted one may be confirmed (it counts as a confirmation) or changed (the
// money moves to the new category and the change counts against the gate).
func Apply(ctx context.Context, q db.Q, c Caller, a Answer, now time.Time) (AnswerResult, error) {
	res := AnswerResult{ProposalID: a.ProposalID}
	var (
		pr     proposalRow
		member int64
		sugg   *int64
	)
	err := q.QueryRow(ctx, `SELECT member_id, status, direction, amount_paise, occurred_on, registry_id, entry_id,
		suggested_account_id, category_account_id, counterparty, merchant_key, raw_event_id
		FROM txn_proposal WHERE id = $1 AND household_id = $2 FOR UPDATE`, a.ProposalID, c.HouseholdID).
		Scan(&member, &pr.status, &pr.direction, &pr.amount, &pr.occurredOn, &pr.regID, &pr.entryID, &sugg,
			&pr.category, &pr.counterparty, &pr.merchant, &pr.rawEvent)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && member != c.MemberID) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}
	pr.id, pr.hh = a.ProposalID, c.HouseholdID
	wasAuto := pr.status == "auto_posted"
	if pr.status != "pending" && !wasAuto {
		return res, ErrAnswered
	}
	decidedBy := fmt.Sprintf("member:%d", c.MemberID)
	finish := func(newStatus string) error {
		res.Status = newStatus
		if err := templateOutcome(ctx, q, a.ProposalID, newStatus != "rejected"); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = $2, decided_by = $3, decided_at = $4, entry_id = COALESCE($5, entry_id),
			note = COALESCE(NULLIF($6, ''), note) WHERE id = $1`, a.ProposalID, newStatus, decidedBy, now, res.EntryID, a.Note); err != nil {
			return err
		}
		ans, _ := json.Marshal(a)
		_, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
			WHERE proposal_id = $1 AND status IN ('pending','digested')`, a.ProposalID, now, ans)
		return err
	}

	switch a.Action {
	case "reject":
		if pr.entryID != nil {
			return res, fmt.Errorf("%w: this transaction is already in the books; change its category instead", ErrInvalid)
		}
		return res, finish("rejected")
	case "confirm", "change":
	default:
		return res, fmt.Errorf("%w: action must be confirm, change or reject", ErrInvalid)
	}
	if pr.regID == nil {
		return res, fmt.Errorf("%w: the account isn't in the registry yet; add it first", ErrInvalid)
	}

	// The category account.
	var catID int64
	newStatus := "confirmed"
	if a.Action == "confirm" {
		switch {
		case wasAuto:
			catID = *pr.category
		case sugg != nil:
			catID = *sugg
		default:
			return res, fmt.Errorf("%w: there is no suggestion to confirm; choose a category", ErrInvalid)
		}
	} else {
		cat := strings.TrimSpace(a.Category)
		if !categoryName.MatchString(cat) {
			return res, fmt.Errorf("%w: category must look like Expenses:Food:Dining or Income:Salary", ErrInvalid)
		}
		// A refund (credit) may go back to an expense account; a debit is never income.
		if pr.direction == "debit" && strings.HasPrefix(cat, "Income:") {
			return res, fmt.Errorf("%w: a debit can't be income", ErrInvalid)
		}
		kind := "expense"
		if strings.HasPrefix(cat, "Income:") {
			kind = "income"
		}
		if catID, err = ledger.EnsureAccount(ctx, q, c.HouseholdID, cat, kind, nil); err != nil {
			return res, err
		}
		guess := sugg
		if wasAuto {
			guess = pr.category
		}
		if guess != nil && *guess != catID {
			newStatus = "edited" // overrode the guess (or the auto-post)
		}
	}
	if res.EntryID, err = Place(ctx, q, pr, catID, "user", a.Note); err != nil {
		return res, err
	}
	if err := Remember(ctx, q, c.HouseholdID, pr.merchant, catID, newStatus == "confirmed", now); err != nil {
		return res, err
	}
	return res, finish(newStatus)
}

// proposalRow is what posting a proposal needs.
type proposalRow struct {
	id, hh, amount, rawEvent int64
	status, direction        string
	occurredOn               time.Time
	regID, entryID, category *int64
	counterparty, merchant   *string
}

// Place puts the proposal's money in category catID: a new entry (account against category) when
// nothing is posted yet, else a move from wherever it sits now (Uncategorized after a statement, or
// the auto-posted category). It records the category on the proposal and returns the entry.
func Place(ctx context.Context, q db.Q, pr proposalRow, catID int64, createdBy, note string) (*int64, error) {
	var accID int64
	if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, *pr.regID).Scan(&accID); err != nil {
		return nil, err
	}
	signedAmt := pr.amount
	if pr.direction == "debit" {
		signedAmt = -pr.amount
	}
	narr := "Captured transaction"
	if pr.counterparty != nil && *pr.counterparty != "" {
		narr = *pr.counterparty
	}
	if note != "" {
		narr += " — " + note
	}
	entryID := pr.entryID
	if entryID == nil {
		id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: pr.hh, Date: pr.occurredOn, Narration: narr,
			RawEventID: &pr.rawEvent, CreatedBy: createdBy,
			Postings: []ledger.Posting{{AccountID: accID, Paise: signedAmt}, {AccountID: catID, Paise: -signedAmt}}})
		if err != nil {
			return nil, err
		}
		entryID = &id
	} else {
		from := pr.category
		if from == nil {
			// Posted by a statement: the other side of its entry is Uncategorized.
			var uncat int64
			if err := q.QueryRow(ctx, `SELECT account_id FROM posting WHERE entry_id = $1 AND account_id <> $2
				ORDER BY id LIMIT 1`, *entryID, accID).Scan(&uncat); err != nil {
				return nil, err
			}
			from = &uncat
		}
		if *from != catID {
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: pr.hh, Date: pr.occurredOn,
				Narration: "Categorised: " + narr, RawEventID: &pr.rawEvent, CreatedBy: createdBy,
				Postings: []ledger.Posting{{AccountID: *from, Paise: signedAmt}, {AccountID: catID, Paise: -signedAmt}}}); err != nil {
				return nil, err
			}
		}
	}
	_, err := q.Exec(ctx, `UPDATE txn_proposal SET category_account_id = $2, entry_id = $3 WHERE id = $1`, pr.id, catID, *entryID)
	return entryID, err
}

// Remember updates merchant memory: a confirmation counts toward auto-posting; a change is an
// override and starts the count again.
func Remember(ctx context.Context, q db.Q, hh int64, merchant *string, catID int64, confirmed bool, now time.Time) error {
	if merchant == nil || *merchant == "" {
		return nil
	}
	var err error
	if confirmed {
		_, err = q.Exec(ctx, `INSERT INTO merchant_memory (household_id, merchant_key, account_id, confirmations, last_confirmed_at)
			VALUES ($1, $2, $3, 1, $4)
			ON CONFLICT (household_id, merchant_key) DO UPDATE SET confirmations = merchant_memory.confirmations + 1,
			  account_id = EXCLUDED.account_id, last_confirmed_at = EXCLUDED.last_confirmed_at`, hh, *merchant, catID, now)
	} else {
		_, err = q.Exec(ctx, `INSERT INTO merchant_memory (household_id, merchant_key, account_id, confirmations, overrides, last_confirmed_at)
			VALUES ($1, $2, $3, 1, 0, $4)
			ON CONFLICT (household_id, merchant_key) DO UPDATE SET confirmations = 1,
			  overrides = merchant_memory.overrides + 1, account_id = EXCLUDED.account_id, last_confirmed_at = EXCLUDED.last_confirmed_at`,
			hh, *merchant, catID, now)
	}
	return err
}
