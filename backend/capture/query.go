package capture

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

type Proposal struct {
	ID           int64     `json:"id"`
	OccurredAt   time.Time `json:"occurred_at"`
	AmountPaise  int64     `json:"amount_paise"`
	Direction    string    `json:"direction"`
	Counterparty *string   `json:"counterparty"`
	Account      *string   `json:"account"`
	Suggested    *string   `json:"suggested"`
	Status       string    `json:"status"`
	NudgeID      *int64    `json:"nudge_id"`
	NudgeKind    *string   `json:"nudge_kind"` // details | auto_posted | who_made: what this member is asked
	SpentBy      *int64    `json:"spent_by_member_id"`
	SpentFor     *string   `json:"spent_for"`
	// What a card shows and edits.
	SpentForMember *int64  `json:"spent_for_member_id"`
	Category       *string `json:"category"` // where it is filed now (auto-posted or answered)
	Note           *string `json:"note"`
	ContextID      *int64  `json:"context_id"`
	AccountKind    *string `json:"account_kind"`
	Institution    *string `json:"institution"`
	Last4          *string `json:"last4"`
	Nickname       *string `json:"account_nickname"`
	Channel        string  `json:"channel"` // sms | notification | email | dictation | csv
	Sender         *string `json:"sender"`
	EntryID        *int64  `json:"entry_id"`
	// SplitWith names who a shared payment was split with (Splitwise matching reads it).
	SplitWith []string `json:"split_with"`
	// SplitGroupID / SplitGroupName: the Splitwise group it goes in, when the member picked one.
	SplitGroupID   *int64  `json:"split_group_id"`
	SplitGroupName *string `json:"split_group_name"`
	// SplitShares: an uneven split (name → paise, the payer's own under "me"); empty when even.
	SplitShares map[string]int64 `json:"split_shares"`
	// PayerID: whose payment it is (the member whose phone or mailbox reported it).
	PayerID *int64 `json:"payer_member_id"`
	// AskedBy / AskText: on a payment another member shared with this one ("Ask Dad"), who asked and
	// what they said; Why is what brought it here otherwise ("order": the order email reached this
	// member's mailbox, "repeat": the same alert reached their phone).
	// HolderID: the account's primary holder, under whose name it is booked (a joint account's alert
	// may have reached another holder's phone first).
	HolderID *int64  `json:"holder_member_id"`
	AskedBy  *int64  `json:"asked_by_member_id"`
	AskText  *string `json:"ask_text"`
	Why      *string `json:"share_why"`
}

const proposalCols = `p.id, COALESCE(p.occurred_at, p.occurred_on::timestamptz), p.amount_paise, p.direction,
		p.counterparty, a.name, s.name, p.status,
		n.id, n.kind, p.spent_by_member_id, p.spent_for,
		p.spent_for_member_id, cat.name, p.note, p.context_id, r.kind, r.institution, COALESCE(r.last4, p.account_last4),
		r.nickname, e.source, e.sender, p.entry_id, COALESCE(p.split_with, '{}'),
		p.split_group_id, p.split_group_name, COALESCE(p.split_shares, '{}'::jsonb), p.member_id, r.legal_owner_member_id,
		(n.payload->>'asked_by')::bigint, n.payload->>'text', n.payload->>'why'`

const proposalFrom = `FROM txn_proposal p
		JOIN raw_event e ON e.id = p.raw_event_id
		LEFT JOIN account_registry r ON r.id = p.registry_id LEFT JOIN account a ON a.id = r.account_id
		LEFT JOIN account s ON s.id = p.suggested_account_id
		LEFT JOIN account cat ON cat.id = p.category_account_id
		LEFT JOIN LATERAL (SELECT n.id, n.kind, n.payload, n.status FROM nudge n WHERE n.proposal_id = p.id AND n.member_id = $2
		                   ORDER BY (n.status IN ('pending','digested')) DESC, n.id DESC LIMIT 1) n ON true`

// asked: the member was asked something about it (a share with nothing asked only lets them see it).
const asked = `(n.id IS NOT NULL AND n.status <> 'shared')`

// delegated: the payment's question went to another member (the account's manager, or whoever
// spent), so the member whose phone reported it doesn't get a card for it as well.
const delegated = `EXISTS (SELECT 1 FROM nudge o WHERE o.proposal_id = p.id AND o.member_id <> $2
		AND o.kind IN ('details','who_made') AND o.status IN ('pending','digested'))`

// ListProposals returns the proposals the member reported or was asked about, in one status, newest first.
func ListProposals(ctx context.Context, q db.Q, c Caller, status string, limit int) ([]Proposal, error) {
	rows, err := q.Query(ctx, `SELECT `+proposalCols+` `+proposalFrom+`
		WHERE p.household_id = $1 AND p.status = $3 AND ((p.member_id = $2 AND NOT `+delegated+`) OR `+asked+`)
		  AND (p.status <> 'pending' OR r.archived_at IS NULL)
		ORDER BY p.id DESC LIMIT $4`, c.HouseholdID, c.MemberID, status, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Proposal])
	if out == nil {
		out = []Proposal{}
	}
	return out, err
}

// ListShared returns the filed payments other members asked this one about, or whose order email
// reached them while unfiled, with the question still open; ListProposals(pending) has the rest.
func ListShared(ctx context.Context, q db.Q, c Caller, limit int) ([]Proposal, error) {
	rows, err := q.Query(ctx, `SELECT `+proposalCols+` `+proposalFrom+`
		WHERE p.household_id = $1 AND p.status IN ('auto_posted','confirmed','edited') AND (p.member_id IS DISTINCT FROM $2 OR n.kind = 'asked')
		  AND n.kind IN ('asked','context') AND n.status IN ('pending','digested')
		ORDER BY p.id DESC LIMIT $3`, c.HouseholdID, c.MemberID, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Proposal])
	if out == nil {
		out = []Proposal{}
	}
	return out, err
}

// onAccount: the member holds, manages or uses the account it was paid from (spec invariant 11:
// accounts they own, manage or use), as its filed entry would show them.
const onAccount = `(r.legal_owner_member_id = $2 OR r.visibility = 'household'
		OR EXISTS (SELECT 1 FROM account_access x WHERE x.registry_id = r.id AND x.member_id = $2))`

// GetProposal reads one proposal the member reported or was asked about (ErrNotFound otherwise).
func GetProposal(ctx context.Context, q db.Q, c Caller, id int64) (Proposal, error) {
	rows, err := q.Query(ctx, `SELECT `+proposalCols+` `+proposalFrom+`
		WHERE p.household_id = $1 AND p.id = $3 AND (p.member_id = $2 OR n.id IS NOT NULL OR `+onAccount+`)`, c.HouseholdID, c.MemberID, id)
	if err != nil {
		return Proposal{}, err
	}
	p, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Proposal])
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// Categories lists the household's categories for the pickers: expense, income and invest (money
// put into investments, Assets:Investing:*). Hidden and merged ones are left out. q must be the
// system role (the standard list is topped up here).
func Categories(ctx context.Context, q db.Q, hh int64) (map[string][]string, error) {
	if err := ledger.EnsureStarterCategories(ctx, q, hh); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT CASE WHEN kind = 'asset' THEN 'invest' ELSE kind END, name FROM account
		WHERE household_id = $1 AND owner_member_id IS NULL AND system_key IS NULL AND closed_on IS NULL
		  AND (kind IN ('expense','income') OR name LIKE 'Assets:Investing:%') ORDER BY name`, hh)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{"expense": {}, "income": {}, "invest": {}}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		if categorize.Pickable(n) {
			out[k] = append(out[k], n)
		}
	}
	return out, rows.Err()
}
