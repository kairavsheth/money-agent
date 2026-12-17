package capture

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/people"
)

// cashDepositRe: the words banks use for cash paid in over the counter or at a cash deposit
// machine (HDFC "Cash Deposit", ICICI "CASH DEP", SBI "BY CASH", "CDM").
var cashDepositRe = regexp.MustCompile(`(?i)\b(cash\s*dep(osit(ed)?)?|csh\s*dep|by\s+cash|cdm|cash\s+(paid\s+in|credited)|deposited\s+in\s+cash)\b`)

// IsCashDeposit says whether a bank message reads as cash paid into the account.
func IsCashDeposit(text string) bool { return cashDepositRe.MatchString(text) }

// FileAsCash files proposal pid against member's cash wallet (Assets:Cash:<name>): money that came
// in is cash they deposited, so the wallet goes down by it; money that went out is cash they
// withdrew, so the wallet goes up. Either way it is neither spending nor income (Kairav,
// 2026-12-17: "mark an incoming txn as a cash deposit"). An already filed payment moves to the
// wallet. It returns the proposal's direction.
func FileAsCash(ctx context.Context, q db.Q, c Caller, pid, member int64, note string, now time.Time) (string, error) {
	var pr proposalRow
	var owner int64
	err := q.QueryRow(ctx, `SELECT member_id, id, household_id, status, direction, amount_paise, occurred_on, registry_id, entry_id,
		category_account_id, counterparty, merchant_key, raw_event_id FROM txn_proposal WHERE id = $1 AND household_id = $2 FOR UPDATE`,
		pid, c.HouseholdID).
		Scan(&owner, &pr.id, &pr.hh, &pr.status, &pr.direction, &pr.amount, &pr.occurredOn, &pr.regID, &pr.entryID,
			&pr.category, &pr.counterparty, &pr.merchant, &pr.rawEvent)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if owner != c.MemberID {
		// Whoever was asked about it may answer too (the manager, or the member who spent).
		var asked bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM nudge WHERE proposal_id = $1 AND member_id = $2)`,
			pid, c.MemberID).Scan(&asked); err != nil {
			return "", err
		}
		if !asked {
			return "", ErrNotFound
		}
	}
	if pr.status == "rejected" {
		return "", fmt.Errorf("%w: this payment was left out", ErrInvalid)
	}
	if pr.regID == nil {
		if err := ensureProposalRegistry(ctx, q, &pr); err != nil {
			return "", fmt.Errorf("register account: %w", err)
		}
	}
	var kind string
	if err := q.QueryRow(ctx, `SELECT kind FROM account_registry WHERE id = $1`, *pr.regID).Scan(&kind); err != nil {
		return "", err
	}
	if kind == "cash" {
		return "", fmt.Errorf("%w: this payment is already in cash", ErrInvalid)
	}
	if pr.entryID != nil {
		var paired bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM household_transfer WHERE $1 IN (out_entry_id, in_entry_id))`,
			*pr.entryID).Scan(&paired); err != nil {
			return "", err
		}
		if paired {
			return "", fmt.Errorf("%w: this is already matched with a transfer from another of your accounts", ErrInvalid)
		}
	}
	reg, err := floats.Wallet(ctx, q, c.HouseholdID, member)
	if err != nil {
		return "", err
	}
	var wallet int64
	if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg).Scan(&wallet); err != nil {
		return "", err
	}
	if note == "" {
		note = "Cash deposit"
		if pr.direction == "debit" {
			note = "Cash withdrawal"
		}
	}
	entry, err := Place(ctx, q, pr, wallet, "user", note)
	if err != nil {
		return "", err
	}
	status := "confirmed"
	if pr.status == "edited" || (pr.category != nil && *pr.category != wallet) {
		status = "edited"
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = $2, decided_by = $3, decided_at = $4, entry_id = $5,
		suggested_account_id = COALESCE(suggested_account_id, $6), note = COALESCE(NULLIF($7, ''), note) WHERE id = $1`,
		pid, status, fmt.Sprintf("member:%d", c.MemberID), now, *entry, wallet, note); err != nil {
		return "", err
	}
	ans := fmt.Sprintf(`{"cash_wallet":%d}`, wallet)
	if _, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = $3
		WHERE proposal_id = $1 AND kind <> 'who_made' AND status IN ('pending','digested')`, pid, now, ans); err != nil {
		return "", err
	}
	// Filed somewhere else now: a gift or loan row it had goes.
	return pr.direction, people.Sync(ctx, q, pid)
}
