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
func Apply(ctx context.Context, q db.Q, c Caller, a Answer, now time.Time) (AnswerResult, error) {
	res := AnswerResult{ProposalID: a.ProposalID}
	var (
		member                 int64
		status, direction      string
		amount                 int64
		occurredOn             time.Time
		regID, entryID, sugg   *int64
		counterparty, merchant *string
		rawEvent               int64
	)
	err := q.QueryRow(ctx, `SELECT member_id, status, direction, amount_paise, occurred_on, registry_id, entry_id,
		suggested_account_id, counterparty, merchant_key, raw_event_id
		FROM txn_proposal WHERE id = $1 AND household_id = $2 FOR UPDATE`, a.ProposalID, c.HouseholdID).
		Scan(&member, &status, &direction, &amount, &occurredOn, &regID, &entryID, &sugg, &counterparty, &merchant, &rawEvent)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && member != c.MemberID) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}
	if status != "pending" {
		return res, ErrAnswered
	}
	decidedBy := fmt.Sprintf("member:%d", c.MemberID)
	finish := func(newStatus string) error {
		res.Status = newStatus
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = $2, decided_by = $3, decided_at = $4, entry_id = COALESCE($5, entry_id),
			note = NULLIF($6, '') WHERE id = $1`, a.ProposalID, newStatus, decidedBy, now, res.EntryID, a.Note); err != nil {
			return err
		}
		ans, _ := json.Marshal(a)
		_, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
			WHERE proposal_id = $1 AND status IN ('pending','digested')`, a.ProposalID, now, ans)
		return err
	}

	switch a.Action {
	case "reject":
		if entryID != nil {
			return res, fmt.Errorf("%w: a statement already shows this transaction; categorise it instead", ErrInvalid)
		}
		return res, finish("rejected")
	case "confirm", "change":
	default:
		return res, fmt.Errorf("%w: action must be confirm, change or reject", ErrInvalid)
	}
	if regID == nil {
		return res, fmt.Errorf("%w: the account isn't in the registry yet; add it first", ErrInvalid)
	}

	// The category account.
	var catID int64
	newStatus := "confirmed"
	if a.Action == "confirm" {
		if sugg == nil {
			return res, fmt.Errorf("%w: there is no suggestion to confirm; choose a category", ErrInvalid)
		}
		catID = *sugg
	} else {
		cat := strings.TrimSpace(a.Category)
		if !categoryName.MatchString(cat) {
			return res, fmt.Errorf("%w: category must look like Expenses:Food:Dining or Income:Salary", ErrInvalid)
		}
		// A refund (credit) may go back to an expense account; a debit is never income.
		if direction == "debit" && strings.HasPrefix(cat, "Income:") {
			return res, fmt.Errorf("%w: a debit can't be income", ErrInvalid)
		}
		kind := "expense"
		if strings.HasPrefix(cat, "Income:") {
			kind = "income"
		}
		if catID, err = ledger.EnsureAccount(ctx, q, c.HouseholdID, cat, kind, nil); err != nil {
			return res, err
		}
		if sugg != nil && *sugg != catID {
			newStatus = "edited" // overrode the guess
		}
	}

	var accID int64
	if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, *regID).Scan(&accID); err != nil {
		return res, err
	}
	signedAmt := amount
	if direction == "debit" {
		signedAmt = -amount
	}
	narr := "Captured transaction"
	if counterparty != nil && *counterparty != "" {
		narr = *counterparty
	}
	if a.Note != "" {
		narr += " — " + a.Note
	}

	if entryID == nil {
		id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: c.HouseholdID, Date: occurredOn, Narration: narr,
			RawEventID: &rawEvent, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: accID, Paise: signedAmt}, {AccountID: catID, Paise: -signedAmt}}})
		if err != nil {
			return res, err
		}
		res.EntryID = &id
	} else {
		// A statement posted it to Uncategorized: move it to the chosen category.
		var uncat int64
		if err := q.QueryRow(ctx, `SELECT po.account_id FROM posting po WHERE po.entry_id = $1 AND po.account_id <> $2
			ORDER BY po.id LIMIT 1`, *entryID, accID).Scan(&uncat); err != nil {
			return res, err
		}
		if uncat != catID {
			// The uncategorized side holds -signedAmt; move it.
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: c.HouseholdID, Date: occurredOn,
				Narration: "Categorised: " + narr, RawEventID: &rawEvent, CreatedBy: "user", ReversesID: nil,
				Postings: []ledger.Posting{{AccountID: uncat, Paise: signedAmt}, {AccountID: catID, Paise: -signedAmt}}}); err != nil {
				return res, err
			}
		}
		res.EntryID = entryID
	}

	// Merchant memory: a confirmation counts toward auto-posting; a change is an override and starts over.
	if merchant != nil && *merchant != "" {
		if newStatus == "confirmed" {
			_, err = q.Exec(ctx, `INSERT INTO merchant_memory (household_id, merchant_key, account_id, confirmations, last_confirmed_at)
				VALUES ($1, $2, $3, 1, $4)
				ON CONFLICT (household_id, merchant_key) DO UPDATE SET confirmations = merchant_memory.confirmations + 1,
				  account_id = EXCLUDED.account_id, last_confirmed_at = EXCLUDED.last_confirmed_at`, c.HouseholdID, *merchant, catID, now)
		} else {
			_, err = q.Exec(ctx, `INSERT INTO merchant_memory (household_id, merchant_key, account_id, confirmations, overrides, last_confirmed_at)
				VALUES ($1, $2, $3, 1, 0, $4)
				ON CONFLICT (household_id, merchant_key) DO UPDATE SET confirmations = 1,
				  overrides = merchant_memory.overrides + 1, account_id = EXCLUDED.account_id, last_confirmed_at = EXCLUDED.last_confirmed_at`,
				c.HouseholdID, *merchant, catID, now)
		}
		if err != nil {
			return res, err
		}
	}
	return res, finish(newStatus)
}
