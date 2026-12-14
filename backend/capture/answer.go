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

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/contacts"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

type Answer struct {
	ProposalID int64  `json:"proposal_id"`
	Action     string `json:"action"` // confirm | change | reject | who
	Category   string `json:"category,omitempty"`
	Note       string `json:"note,omitempty"`
	// SpentBy answers "Who made this?" (action who). SpentFor (member | family | shared, with
	// SpentForMember for member) may come with confirm or change.
	SpentBy        *int64 `json:"spent_by_member_id,omitempty"`
	SpentFor       string `json:"spent_for,omitempty"`
	SpentForMember *int64 `json:"spent_for_member_id,omitempty"`
	// ContextID puts the transaction in an active context (a trip, an event); 0 takes it out.
	ContextID *int64 `json:"context_id,omitempty"`
	// SplitWith names who it was split with, stored on the proposal for Splitwise matching.
	SplitWith []string `json:"split_with,omitempty"`
	// SplitGroupID names the Splitwise group it goes in (one of the member's groups); 0 clears it.
	SplitGroupID *int64 `json:"split_group_id,omitempty"`
	// SplitShares: an uneven split, name → paise for each person, the member's own share under "me";
	// they add up to the amount. Empty: split evenly (an earlier uneven split is kept).
	SplitShares map[string]int64 `json:"split_shares,omitempty"`
}

type AnswerResult struct {
	ProposalID int64  `json:"proposal_id"`
	Status     string `json:"status"` // confirmed | edited | rejected | attributed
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
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}
	if member != c.MemberID {
		// Whoever was asked about it may answer too (the manager, or the member who spent).
		var asked bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM nudge WHERE proposal_id = $1 AND member_id = $2)`,
			a.ProposalID, c.MemberID).Scan(&asked); err != nil {
			return res, err
		}
		if !asked {
			return res, ErrNotFound
		}
	}
	pr.id, pr.hh = a.ProposalID, c.HouseholdID
	if a.Action == "who" {
		return who(ctx, q, c, a, pr, now)
	}
	if err := applyFor(ctx, q, c, a, pr); err != nil {
		return res, err
	}
	wasAuto := pr.status == "auto_posted"
	// A transaction filed already can still be changed: its money moves to the new category.
	refile := (pr.status == "confirmed" || pr.status == "edited") && pr.category != nil && (a.Action == "change" || a.Action == "confirm")
	if pr.status != "pending" && !wasAuto && !refile {
		return res, ErrAnswered
	}
	if len(a.SplitWith) > 0 {
		var names []string
		for _, n := range a.SplitWith {
			if n = strings.TrimSpace(n); n != "" && len(n) <= 60 {
				names = append(names, n)
			}
		}
		if len(names) > 10 {
			return res, fmt.Errorf("%w: split with at most 10 people", ErrInvalid)
		}
		if len(names) > 0 {
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET split_with = $2 WHERE id = $1`, a.ProposalID, names); err != nil {
				return res, err
			}
		}
	}
	if len(a.SplitShares) > 0 {
		if len(a.SplitShares) > 11 {
			return res, fmt.Errorf("%w: split with at most 10 people", ErrInvalid)
		}
		var sum int64
		for name, v := range a.SplitShares {
			if strings.TrimSpace(name) == "" || len(name) > 60 || v < 0 {
				return res, fmt.Errorf("%w: each share needs a name and an amount of at least 0", ErrInvalid)
			}
			sum += v
		}
		if sum != pr.amount {
			return res, fmt.Errorf("%w: the shares add up to %d paise, not the payment's %d", ErrInvalid, sum, pr.amount)
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET split_shares = $2 WHERE id = $1`, a.ProposalID, a.SplitShares); err != nil {
			return res, err
		}
	}
	if a.SplitGroupID != nil {
		if err := setSplitGroup(ctx, q, c, a.ProposalID, *a.SplitGroupID); err != nil {
			return res, err
		}
	}
	if len(a.Note) > 500 {
		return res, fmt.Errorf("%w: a note is at most 500 characters", ErrInvalid)
	}
	if a.ContextID != nil {
		if err := setContext(ctx, q, c, pr, *a.ContextID); err != nil {
			return res, err
		}
	}
	decidedBy := fmt.Sprintf("member:%d", c.MemberID)
	finish := func(newStatus string) error {
		res.Status = newStatus
		if refile {
			if pr.status == "edited" && newStatus == "confirmed" {
				newStatus, res.Status = "edited", "edited"
			}
			_, err := q.Exec(ctx, `UPDATE txn_proposal SET status = $2, decided_by = $3, decided_at = $4,
				note = COALESCE(NULLIF($5, ''), note) WHERE id = $1`, a.ProposalID, newStatus, decidedBy, now, a.Note)
			if err != nil {
				return err
			}
			if err := sharedAnswered(ctx, q, c, a, member, res.Status, now); err != nil {
				return err
			}
			return recordAttribution(ctx, q, a.ProposalID, true)
		}
		if err := templateOutcome(ctx, q, a.ProposalID, newStatus != "rejected"); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = $2, decided_by = $3, decided_at = $4, entry_id = COALESCE($5, entry_id),
			note = COALESCE(NULLIF($6, ''), note) WHERE id = $1`, a.ProposalID, newStatus, decidedBy, now, res.EntryID, a.Note); err != nil {
			return err
		}
		// The caller's own share question first, so the member who asked hears back.
		if err := sharedAnswered(ctx, q, c, a, member, newStatus, now); err != nil {
			return err
		}
		ans, _ := json.Marshal(a)
		if _, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
			WHERE proposal_id = $1 AND kind <> 'who_made' AND status IN ('pending','digested')`, a.ProposalID, now, ans); err != nil {
			return err
		}
		if newStatus == "rejected" {
			return nil
		}
		if err := recordAttribution(ctx, q, a.ProposalID, true); err != nil {
			return err
		}
		// A confirmed UPI payment to someone named like one of the member's contacts teaches that
		// contact's UPI ID (unconfirmed until the phone sends it back).
		_, err := contacts.Learn(ctx, q, a.ProposalID)
		return err
	}

	switch a.Action {
	case "reject":
		if pr.entryID != nil {
			return res, fmt.Errorf("%w: this transaction is already in the books; change its category instead", ErrInvalid)
		}
		if err := finish("rejected"); err != nil {
			return res, err
		}
		return res, people.Sync(ctx, q, a.ProposalID)
	case "confirm", "change":
	default:
		return res, fmt.Errorf("%w: action must be confirm, change, reject or who", ErrInvalid)
	}
	if pr.regID == nil {
		// Captured before its account was known: register it now rather than refuse the answer.
		if err := ensureProposalRegistry(ctx, q, &pr); err != nil {
			return res, fmt.Errorf("register account: %w", err)
		}
	}

	// The category account.
	var catID int64
	newStatus := "confirmed"
	if a.Action == "confirm" {
		switch {
		case wasAuto, refile:
			catID = *pr.category
		case sugg != nil:
			catID = *sugg
		default:
			return res, fmt.Errorf("%w: there is no suggestion to confirm; choose a category", ErrInvalid)
		}
	} else {
		cat := strings.TrimSpace(a.Category)
		loan := people.IsLoan(cat)
		invest := categorize.IsInvesting(cat) && categoryName.MatchString("Expenses"+strings.TrimPrefix(cat, "Assets:Investing"))
		if !categoryName.MatchString(cat) && !loan && !invest {
			return res, fmt.Errorf("%w: category must look like Expenses:Food:Dining or Income:Salary", ErrInvalid)
		}
		// A refund (credit) may go back to an expense account; a debit is never income.
		if pr.direction == "debit" && strings.HasPrefix(cat, "Income:") {
			return res, fmt.Errorf("%w: a debit can't be income", ErrInvalid)
		}
		kind := "expense"
		switch {
		case strings.HasPrefix(cat, "Income:"):
			kind = "income"
		case invest:
			// Money put into (or taken out of) an investment: still the family's, so an asset, not
			// spending. The broker and fund-house matchers move it on to the holding later.
			kind = "asset"
		}
		if loan {
			// Money lent to or borrowed from a person: the payer's own loan account for them.
			if catID, err = people.AccountForCategory(ctx, q, c.HouseholdID, member, cat, deref(pr.counterparty)); err != nil {
				return res, fmt.Errorf("%w: %v", ErrInvalid, err)
			}
		} else if catID, err = ledger.EnsureAccount(ctx, q, c.HouseholdID, cat, kind, nil); err != nil {
			return res, err
		}
		guess := sugg
		if wasAuto || refile {
			guess = pr.category
		}
		if guess != nil && *guess != catID {
			newStatus = "edited" // overrode the guess (or the auto-post)
		}
	}
	if res.EntryID, err = Place(ctx, q, pr, catID, "user", a.Note); err != nil {
		return res, err
	}
	// A Splitwise item matched to this entry took part of its money out of the old category.
	if err := splitwise.Recategorized(ctx, q, c.HouseholdID, *res.EntryID); err != nil {
		return res, err
	}
	// A loan is never learned as the payee's usual category (it would be auto-posted next time); the
	// card offers it from the open loan instead.
	var catName string
	if err := q.QueryRow(ctx, `SELECT name FROM account WHERE id = $1`, catID).Scan(&catName); err != nil {
		return res, err
	}
	if !people.IsLoan(catName) {
		if err := Remember(ctx, q, c.HouseholdID, pr.merchant, catID, newStatus == "confirmed", now); err != nil {
			return res, err
		}
	}
	if err := finish(newStatus); err != nil {
		return res, err
	}
	// Filed to a loan account or a gift category: the people ledger records it (any other filing
	// drops a row it had).
	return res, people.Sync(ctx, q, a.ProposalID)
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
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET category_account_id = $2, entry_id = $3 WHERE id = $1`, pr.id, catID, *entryID); err != nil {
		return nil, err
	}
	// The phone named the active context (trip) it was in: the posted entry belongs to it.
	return entryID, contexts.TagFromProposal(ctx, q, pr.id, *entryID)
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

// who records the answer to "Who made this?" and sends the details question to that member.
func who(ctx context.Context, q db.Q, c Caller, a Answer, pr proposalRow, now time.Time) (AnswerResult, error) {
	res := AnswerResult{ProposalID: a.ProposalID, Status: "attributed"}
	if a.SpentBy == nil {
		return res, fmt.Errorf("%w: spent_by_member_id is required", ErrInvalid)
	}
	if pr.status == "rejected" {
		return res, ErrAnswered
	}
	if err := attrib.CheckMember(ctx, q, c.HouseholdID, *a.SpentBy); err != nil {
		return res, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if pr.regID == nil {
		// Captured before its account was known: register it now rather than refuse the answer.
		if err := ensureProposalRegistry(ctx, q, &pr); err != nil {
			return res, fmt.Errorf("register account: %w", err)
		}
	}
	f, err := loadFacts(ctx, q, pr.id)
	if err != nil {
		return res, err
	}
	acct, err := attrib.LoadAccount(ctx, q, *pr.regID)
	if err != nil {
		return res, err
	}
	f.SpentBy = a.SpentBy
	f.Inferred["spent_by"] = attrib.Asked
	merchant := ""
	if pr.merchant != nil {
		merchant = *pr.merchant
	}
	if err := attrib.InferFor(ctx, q, c.HouseholdID, acct, merchant, &f); err != nil {
		return res, err
	}
	if err := saveFacts(ctx, q, pr.id, f); err != nil {
		return res, err
	}
	ans, _ := json.Marshal(a)
	if _, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
		WHERE proposal_id = $1 AND kind = 'who_made' AND status IN ('pending','digested')`, pr.id, now, ans); err != nil {
		return res, err
	}
	// The spender now gets the details question, unless the transaction is settled already.
	if pr.status == "pending" || pr.status == "auto_posted" {
		var open bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM nudge WHERE proposal_id = $1 AND member_id = $2
			AND kind IN ('details','auto_posted') AND status IN ('pending','digested'))`, pr.id, *a.SpentBy).Scan(&open); err != nil {
			return res, err
		}
		if !open {
			kind := "details"
			if pr.status == "auto_posted" {
				kind = "auto_posted"
			}
			cp := ""
			if pr.counterparty != nil {
				cp = *pr.counterparty
			}
			if _, err := openNudge(ctx, q, c.HouseholdID, *a.SpentBy, kind, pr.id, map[string]any{
				"amount_paise": pr.amount, "direction": pr.direction, "counterparty": cp,
				"spent_by_member_id": *a.SpentBy, "spent_for": f.SpentFor, "auto_posted": pr.status == "auto_posted"}); err != nil {
				return res, err
			}
		}
	}
	res.EntryID = pr.entryID
	return res, recordAttribution(ctx, q, pr.id, true)
}

// applyFor takes the spent-for answer that may come with confirm or change. Confirming without one
// accepts what was proposed.
func applyFor(ctx context.Context, q db.Q, c Caller, a Answer, pr proposalRow) error {
	if a.Action != "confirm" && a.Action != "change" {
		return nil
	}
	f, err := loadFacts(ctx, q, pr.id)
	if err != nil {
		return err
	}
	switch a.SpentFor {
	case "":
		if f.SpentFor == "" || f.SpentBy == nil || *f.SpentBy != c.MemberID {
			return nil // only the spender's confirmation settles what was proposed
		}
	case "member":
		m := c.MemberID
		if a.SpentForMember != nil {
			m = *a.SpentForMember
		}
		if err := attrib.CheckMember(ctx, q, c.HouseholdID, m); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		f.SpentFor, f.SpentForMember = "member", &m
	case "family", "shared":
		f.SpentFor, f.SpentForMember = a.SpentFor, nil
	default:
		return fmt.Errorf("%w: spent_for must be member, family or shared", ErrInvalid)
	}
	f.Inferred["spent_for"] = attrib.Asked
	if f.SpentBy == nil && pr.regID != nil {
		// Answered by the person who spent, though nobody had said so yet.
		acct, err := attrib.LoadAccount(ctx, q, *pr.regID)
		if err != nil {
			return err
		}
		for _, u := range acct.Users {
			if u == c.MemberID {
				m := c.MemberID
				f.SpentBy = &m
				f.Inferred["spent_by"] = attrib.Asked
			}
		}
	}
	return saveFacts(ctx, q, pr.id, f)
}

// PostTransfer books an unanswered proposal as one side of a transfer between household accounts:
// its money goes to the transfer clearing account, it counts as answered, and its questions close.
func PostTransfer(ctx context.Context, q db.Q, pid, clearingID int64, now time.Time) (*int64, error) {
	var pr proposalRow
	err := q.QueryRow(ctx, `SELECT id, household_id, status, direction, amount_paise, occurred_on, registry_id, entry_id,
		category_account_id, counterparty, merchant_key, raw_event_id FROM txn_proposal WHERE id = $1 FOR UPDATE`, pid).
		Scan(&pr.id, &pr.hh, &pr.status, &pr.direction, &pr.amount, &pr.occurredOn, &pr.regID, &pr.entryID,
			&pr.category, &pr.counterparty, &pr.merchant, &pr.rawEvent)
	if err != nil {
		return nil, err
	}
	if pr.regID == nil {
		return nil, fmt.Errorf("%w: proposal %d has no registry account", ErrInvalid, pid)
	}
	entry, err := Place(ctx, q, pr, clearingID, "system", "")
	if err != nil {
		return nil, err
	}
	if pr.status == "pending" {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'confirmed', decided_by = 'transfer', decided_at = $2 WHERE id = $1`,
			pid, now); err != nil {
			return nil, err
		}
	}
	ans, _ := json.Marshal(map[string]any{"household_transfer": true})
	_, err = q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
		WHERE proposal_id = $1 AND status IN ('pending','digested')`, pid, now, ans)
	return entry, err
}

// setContext puts the proposal (and its entry, once posted) in context id, or takes it out of every
// context when id is 0. Only an active context of the household can be chosen.
func setContext(ctx context.Context, q db.Q, c Caller, pr proposalRow, id int64) error {
	if id == 0 {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET context_id = NULL WHERE id = $1`, pr.id); err != nil {
			return err
		}
		if pr.entryID != nil {
			_, err := q.Exec(ctx, `DELETE FROM txn_context WHERE entry_id = $1`, *pr.entryID)
			return err
		}
		return nil
	}
	ok, err := contexts.ActiveForCapture(ctx, q, c.HouseholdID, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: that plan isn't running", ErrInvalid)
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET context_id = $2 WHERE id = $1`, pr.id, id); err != nil {
		return err
	}
	if pr.entryID != nil {
		if _, err := q.Exec(ctx, `DELETE FROM txn_context WHERE entry_id = $1 AND context_id <> $2`, *pr.entryID, id); err != nil {
			return err
		}
		return contexts.TagFromProposal(ctx, q, pr.id, *pr.entryID)
	}
	return nil
}

// setSplitGroup records the Splitwise group a shared payment goes in: one of the answering member's
// groups, or none (0). Its other members become split_with when no names were given.
func setSplitGroup(ctx context.Context, q db.Q, c Caller, pid, group int64) error {
	if group == 0 {
		_, err := q.Exec(ctx, `UPDATE txn_proposal SET split_group_id = NULL, split_group_name = NULL WHERE id = $1`, pid)
		return err
	}
	var name string
	var people []string
	err := q.QueryRow(ctx, `SELECT name, people FROM splitwise_contact WHERE member_id = $1 AND kind = 'group' AND splitwise_id = $2`,
		c.MemberID, group).Scan(&name, &people)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: that isn't one of your Splitwise groups", ErrInvalid)
	}
	if err != nil {
		return err
	}
	if len(people) > 10 {
		people = people[:10]
	}
	_, err = q.Exec(ctx, `UPDATE txn_proposal SET split_group_id = $2, split_group_name = $3,
		split_with = CASE WHEN COALESCE(cardinality(split_with), 0) = 0 AND cardinality($4::text[]) > 0 THEN $4 ELSE split_with END
		WHERE id = $1`, pid, group, name, people)
	return err
}

// sharedAnswered closes the caller's share question on a payment someone else made, and tells the
// member who asked (or the payer) what they said.
func sharedAnswered(ctx context.Context, q db.Q, c Caller, a Answer, payer int64, status string, now time.Time) error {
	ans, _ := json.Marshal(a)
	var askedBy *int64
	err := q.QueryRow(ctx, `UPDATE nudge SET status = 'answered', answered_at = $3, answer = $4
		WHERE proposal_id = $1 AND member_id = $2 AND kind IN ('asked','context') AND status IN ('pending','digested')
		RETURNING (payload->>'asked_by')::bigint`, a.ProposalID, c.MemberID, now, ans).Scan(&askedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return err
	}
	to := payer
	if askedBy != nil {
		to = *askedBy
	}
	if to == c.MemberID || to == 0 {
		return nil
	}
	var who, cp, cat string
	var amt int64
	if err := q.QueryRow(ctx, `SELECT m.display_name, p.amount_paise, coalesce(nullif(btrim(p.counterparty), ''), 'an unknown payee'), coalesce(a.name, '')
		FROM txn_proposal p JOIN member m ON m.id = $2 LEFT JOIN account a ON a.id = p.category_account_id
		WHERE p.id = $1`, a.ProposalID, c.MemberID).Scan(&who, &amt, &cp, &cat); err != nil {
		return err
	}
	title := fmt.Sprintf("%s answered about %s at %s", who, splitwise.Rupees(amt), cp)
	switch {
	case status == "rejected":
		title = fmt.Sprintf("%s says %s at %s wasn't a payment", who, splitwise.Rupees(amt), cp)
	case cat != "":
		parts := strings.Split(cat, ":")
		if len(parts) > 1 {
			parts = parts[1:]
		}
		title = fmt.Sprintf("%s filed %s at %s as %s", who, splitwise.Rupees(amt), cp, strings.Join(parts, " · "))
	}
	payload := map[string]any{"proposal_id": a.ProposalID, "by_member_id": c.MemberID, "status": status}
	if n := strings.TrimSpace(a.Note); n != "" {
		payload["note"] = n
	}
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &to, Kind: "shared_answer",
		DedupeKey: fmt.Sprintf("shared_answer:%d:%d:%d", a.ProposalID, c.MemberID, now.Unix()), Title: title, Payload: payload})
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
