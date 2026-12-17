package household

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/debitcard"
)

// AccountPatch changes an account from the phone. Nil fields stay as they are.
type AccountPatch struct {
	Nickname    *string `json:"nickname,omitempty"` // "" clears it
	Kind        *string `json:"kind,omitempty"`
	Institution *string `json:"institution,omitempty"`
	Last4       *string `json:"last4,omitempty"` // "" clears it
	// LegalOwnerMemberID hands the account to another member ("not mine, it's Dad's").
	LegalOwnerMemberID *int64  `json:"legal_owner_member_id,omitempty"`
	Purpose            *string `json:"purpose,omitempty"`
	SpendDefault       *string `json:"spend_default,omitempty"`
	Visibility         *string `json:"visibility,omitempty"`
	// Users replaces who spends from it (besides the owner): on a joint account, the other holders.
	Users []int64 `json:"users,omitempty"`
	// AddUsers adds holders without touching the others ("Dad is on it too").
	AddUsers []int64 `json:"add_users,omitempty"`
	// Managers replaces who manages it: they get its questions and cards (Kairav holds it, Dad
	// manages it). Empty: the primary holder manages it. Nil: unchanged.
	Managers *[]int64 `json:"managers,omitempty"`
	// Verified: the owner checked an account that was registered from a message.
	Verified *bool `json:"verified,omitempty"`
	// AddDrawsFrom: for a debit card, bank accounts (registry ids) it takes money from.
	AddDrawsFrom []int64 `json:"add_draws_from,omitempty"`
	// RemoveDrawsFrom: bank accounts it no longer takes money from.
	RemoveDrawsFrom []int64 `json:"remove_draws_from,omitempty"`
}

// CanManage says whether member me may change account id (its legal owner, a manager or the admin).
func CanManage(ctx context.Context, q db.Q, hh, me, id int64) error {
	return canManage(ctx, q, hh, me, id)
}

// canManage: the legal owner, a manager, or the household admin may change an account.
func canManage(ctx context.Context, q db.Q, hh, me, id int64) error {
	return manageable(ctx, q, hh, me, id, false)
}

// manageable is canManage for an account that is archived (archived true) or not.
func manageable(ctx context.Context, q db.Q, hh, me, id int64, archived bool) error {
	var ok bool
	err := q.QueryRow(ctx, `SELECT r.legal_owner_member_id = $3
		OR EXISTS (SELECT 1 FROM member m WHERE m.id = $3 AND m.household_id = $2 AND m.role = 'admin')
		OR EXISTS (SELECT 1 FROM account_access x WHERE x.registry_id = r.id AND x.member_id = $3 AND x.role = 'manager')
		FROM account_registry r WHERE r.id = $1 AND r.household_id = $2 AND (r.archived_at IS NOT NULL) = $4`, id, hh, me, archived).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}
	return nil
}

var ErrNotFound = errors.New("account not found")

// UpdateAccount applies p. q must be the owner role, in a transaction: a member may hand their
// account to someone else, which row-level security would refuse.
func UpdateAccount(ctx context.Context, q db.Q, hh, me, id int64, p AccountPatch, now time.Time) error {
	if err := canManage(ctx, q, hh, me, id); err != nil {
		return err
	}
	var cur Account
	var ownerName string
	var accID int64
	if err := q.QueryRow(ctx, `SELECT r.account_id, r.kind, r.institution, r.last4, r.vpa, m.display_name
		FROM account_registry r JOIN member m ON m.id = r.legal_owner_member_id WHERE r.id = $1`, id).
		Scan(&accID, &cur.Kind, &cur.Institution, &cur.Last4, &cur.VPA, &ownerName); err != nil {
		return err
	}
	set := func(col string, v any) error {
		_, err := q.Exec(ctx, `UPDATE account_registry SET `+col+` = $2 WHERE id = $1`, id, v)
		return editErr(err)
	}
	if p.Nickname != nil {
		n := strings.TrimSpace(*p.Nickname)
		if len(n) > 60 {
			return fmt.Errorf("%w: a nickname is at most 60 characters", ErrInvalid)
		}
		var v *string
		if n != "" {
			v = &n
		}
		if err := set("nickname", v); err != nil {
			return err
		}
	}
	if p.Purpose != nil {
		if err := set("purpose", *p.Purpose); err != nil {
			return err
		}
	}
	if p.SpendDefault != nil {
		if err := set("spend_default", *p.SpendDefault); err != nil {
			return err
		}
	}
	if p.Visibility != nil {
		if err := set("visibility", *p.Visibility); err != nil {
			return err
		}
	}
	if p.LegalOwnerMemberID != nil {
		if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`,
			*p.LegalOwnerMemberID, hh).Scan(&ownerName); err != nil {
			return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, *p.LegalOwnerMemberID)
		}
		if err := set("legal_owner_member_id", *p.LegalOwnerMemberID); err != nil {
			return err
		}
		// Whoever handed it over keeps seeing it, as a user, unless they're named below.
		if *p.LegalOwnerMemberID != me && p.Users == nil && !slices.Contains(p.AddUsers, me) {
			if _, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'viewer')
				ON CONFLICT DO NOTHING`, id, me); err != nil {
				return err
			}
		}
	}
	if p.Users != nil {
		if _, err := q.Exec(ctx, `DELETE FROM account_access WHERE registry_id = $1 AND role = 'user'`, id); err != nil {
			return err
		}
		for _, m := range p.Users {
			var ok bool
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, m, hh).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, m)
			}
			if _, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'user')
				ON CONFLICT DO NOTHING`, id, m); err != nil {
				return err
			}
		}
	}
	for _, m := range p.AddUsers {
		if err := inHousehold(ctx, q, hh, m); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'user')
			ON CONFLICT DO NOTHING`, id, m); err != nil {
			return err
		}
	}
	if p.Managers != nil {
		if _, err := q.Exec(ctx, `DELETE FROM account_access WHERE registry_id = $1 AND role = 'manager'`, id); err != nil {
			return err
		}
		for _, m := range *p.Managers {
			if err := inHousehold(ctx, q, hh, m); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role)
				SELECT $1, $2, 'manager' FROM account_registry WHERE id = $1 AND legal_owner_member_id <> $2
				ON CONFLICT DO NOTHING`, id, m); err != nil {
				return err
			}
		}
	}
	// The primary holder needs no other role on their own account.
	if _, err := q.Exec(ctx, `DELETE FROM account_access x USING account_registry r
		WHERE r.id = $1 AND x.registry_id = r.id AND x.member_id = r.legal_owner_member_id`, id); err != nil {
		return err
	}
	// What the ledger account is called follows the kind, bank and digits.
	next := cur
	if p.Kind != nil {
		next.Kind = *p.Kind
	}
	if p.Institution != nil {
		next.Institution = strings.TrimSpace(*p.Institution)
		if next.Institution == "" && next.Kind != "cash" {
			return fmt.Errorf("%w: institution is required", ErrInvalid)
		}
	}
	if p.Last4 != nil {
		l := strings.TrimSpace(*p.Last4)
		if l == "" {
			next.Last4 = nil
		} else {
			if !fourDigits(l) {
				return fmt.Errorf("%w: last4 must be 4 digits", ErrInvalid)
			}
			next.Last4 = &l
		}
	}
	if p.Kind != nil || p.Institution != nil || p.Last4 != nil {
		name, ledgerKind, err := ledgerName(next, ownerName)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE account_registry SET kind = $2, institution = $3, last4 = $4 WHERE id = $1`,
			id, next.Kind, next.Institution, next.Last4); err != nil {
			return editErr(err)
		}
		var taken bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE household_id = $1 AND name = $2 AND id <> $3)`,
			hh, name, accID).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("%w: there is already an account called %s", ErrConflict, name)
		}
		if _, err := q.Exec(ctx, `UPDATE account SET name = $2, kind = $3 WHERE id = $1`, accID, name, ledgerKind); err != nil {
			return editErr(err)
		}
	}
	if p.Verified != nil {
		var v *time.Time
		if *p.Verified {
			v = &now
		}
		if err := set("verified_at", v); err != nil {
			return err
		}
	}
	for _, b := range p.AddDrawsFrom {
		if err := debitcard.Link(ctx, q, hh, id, b); err != nil {
			if errors.Is(err, debitcard.ErrNotBank) {
				return fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			return err
		}
	}
	if len(p.AddDrawsFrom) > 0 {
		// Held payments go to the card's account once it has only one; with several they wait for proof.
		if _, err := debitcard.SettleSingle(ctx, q, hh, id, now); err != nil {
			return err
		}
	}
	for _, b := range p.RemoveDrawsFrom {
		if _, err := q.Exec(ctx, `DELETE FROM debit_card_link WHERE card_registry_id = $1 AND bank_registry_id = $2`, id, b); err != nil {
			return err
		}
	}
	if (p.Verified != nil && *p.Verified) || len(p.AddDrawsFrom) > 0 || p.LegalOwnerMemberID != nil || p.Users != nil || p.AddUsers != nil || p.Managers != nil {
		return closePrompts(ctx, q, hh, id, now)
	}
	return nil
}

// ArchiveAccount: "Not ours". The account leaves the lists, its unanswered payments are dropped
// and new ones are ignored; what's already in the books stays. q must be the owner role.
func ArchiveAccount(ctx context.Context, q db.Q, hh, me, id int64, now time.Time) error {
	if err := canManage(ctx, q, hh, me, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE account_registry SET archived_at = $2 WHERE id = $1`, id, now); err != nil {
		return err
	}
	// Its unanswered payments are kept, only hidden from the home screen, so RestoreAccount (Undo)
	// brings them back. Reminders about them stop.
	if _, err := q.Exec(ctx, `UPDATE nudge SET status = 'answered', answered_at = $2, answer = '{"account_archived":true}'
		WHERE status IN ('pending','digested') AND proposal_id IN (
		  SELECT id FROM txn_proposal WHERE registry_id = $1 AND status = 'pending')`, id, now); err != nil {
		return err
	}
	return closePrompts(ctx, q, hh, id, now)
}

// RestoreAccount undoes ArchiveAccount: the account is tracked again and its unanswered payments
// come back to the home screen. Payments that arrived while it was archived stay ignored.
func RestoreAccount(ctx context.Context, q db.Q, hh, me, id int64) error {
	if err := manageable(ctx, q, hh, me, id, true); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE account_registry SET archived_at = NULL WHERE id = $1`, id)
	return err
}

// closePrompts resolves the "check this account" cards about registry account id.
func closePrompts(ctx context.Context, q db.Q, hh, id int64, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = $3
		WHERE household_id = $1 AND kind = 'registry_prompt' AND status = 'open' AND (payload->>'registry_id')::bigint = $2`,
		hh, id, now)
	return err
}

func inHousehold(ctx context.Context, q db.Q, hh, m int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, m, hh).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, m)
	}
	return nil
}

func fourDigits(s string) bool {
	if len(s) != 4 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func editErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return fmt.Errorf("%w: another account already has those details", ErrConflict)
		case "23514", "22P02":
			return fmt.Errorf("%w: %s", ErrInvalid, pe.Message)
		}
	}
	return err
}
