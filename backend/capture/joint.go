package capture

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// suggestJoint asks an account's primary holder about a joint account when its alert reaches a
// member who isn't on it yet (Kairav 2026-12-08: family accounts are often held jointly, so every
// holder's phone and mailbox gets the same alert; one member is the primary holder, under whose
// name it is booked, and another may manage it). The payment itself is already kept once; this
// only asks who holds and who manages the account, once per account and member.
func suggestJoint(ctx context.Context, q db.Q, hh int64, regID *int64, reporter int64) error {
	if regID == nil || reporter == 0 {
		return nil
	}
	var owner int64
	var kind, inst string
	var last4 *string
	var known bool
	err := q.QueryRow(ctx, `SELECT r.legal_owner_member_id, r.kind, r.institution, r.last4,
			r.legal_owner_member_id = $3 OR EXISTS (SELECT 1 FROM account_access x WHERE x.registry_id = r.id AND x.member_id = $3)
		FROM account_registry r WHERE r.id = $1 AND r.household_id = $2 AND r.archived_at IS NULL`, *regID, hh, reporter).
		Scan(&owner, &kind, &inst, &last4, &known)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || known || last4 == nil || (kind != "bank" && kind != "card" && kind != "upi" && kind != "wallet") {
		return err
	}
	var name string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, reporter, hh).Scan(&name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	added, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &owner, Kind: "registry_prompt",
		DedupeKey: fmt.Sprintf("registry:joint:%d:%d", *regID, reporter),
		Title:     fmt.Sprintf("%s's phone or mail also gets alerts for %s ··%s. Is it a joint account?", name, inst, *last4),
		Payload: map[string]any{"registry_id": *regID, "joint": true, "holder_member_id": owner, "other_member_id": reporter,
			"other_name": name, "last4": *last4, "kind": kind, "institution": inst}})
	if err != nil || !added {
		return err
	}
	// The joint question also asks whose it is, so the plain "is this yours?" card goes.
	_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, fmt.Sprintf("registry:auto:%d", *regID))
	return err
}
