package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Account holders who don't use the app (Kairav 2026-12-15): an HUF, a grandparent. The household
// admin keeps their statement details (PAN, date of birth or formation, customer IDs) so their
// statements open like a member's. Sealed like member_secret, in account_holder (owner role only).

// Holder is one such account holder.
type Holder struct {
	ID        int64
	Name      string
	Identity  Identity
	UpdatedAt time.Time
}

var (
	// ErrHolderNotFound: no such holder in the household.
	ErrHolderNotFound = errors.New("account holder not found")
	// ErrHolderExists: the household has a holder of that name already.
	ErrHolderExists = errors.New("there is already an account holder with that name")
)

func holderErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return ErrHolderExists
	}
	return err
}

func holderLabel(household, id int64) string {
	return fmt.Sprintf("account_holder:%d:%d", household, id)
}

// Holders lists the household's account holders by name. q must be the owner role.
func Holders(ctx context.Context, q db.Q, key []byte, householdID int64) ([]Holder, error) {
	rows, err := q.Query(ctx, `SELECT id, name, sealed, updated_at FROM account_holder WHERE household_id = $1 ORDER BY lower(name), id`, householdID)
	if err != nil {
		return nil, err
	}
	type row struct {
		h      Holder
		sealed []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.h.ID, &x.h.Name, &x.sealed, &x.h.UpdatedAt)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]Holder, 0, len(got))
	for _, r := range got {
		plain, err := OpenBytes(key, holderLabel(householdID, r.h.ID), r.sealed)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(plain, &r.h.Identity); err != nil {
			return nil, err
		}
		out = append(out, r.h)
	}
	return out, nil
}

// SaveHolder adds a holder (id 0) or replaces one's name and details, and returns its id.
func SaveHolder(ctx context.Context, q db.Q, key []byte, householdID, byMember int64, h Holder) (int64, error) {
	h.Name = strings.Join(strings.Fields(h.Name), " ")
	if h.Name == "" {
		return 0, errors.New("give the account holder a name")
	}
	id, err := h.Identity.Normalize()
	if err != nil {
		return 0, err
	}
	plain, err := json.Marshal(id)
	if err != nil {
		return 0, err
	}
	if h.ID == 0 {
		if err := q.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('account_holder', 'id'))`).Scan(&h.ID); err != nil {
			return 0, err
		}
		sealed, err := SealBytes(key, holderLabel(householdID, h.ID), plain)
		if err != nil {
			return 0, err
		}
		_, err = q.Exec(ctx, `INSERT INTO account_holder (id, household_id, name, sealed, updated_by_member_id) VALUES ($1, $2, $3, $4, $5)`,
			h.ID, householdID, h.Name, sealed, byMember)
		return h.ID, holderErr(err)
	}
	sealed, err := SealBytes(key, holderLabel(householdID, h.ID), plain)
	if err != nil {
		return 0, err
	}
	tag, err := q.Exec(ctx, `UPDATE account_holder SET name = $3, sealed = $4, updated_by_member_id = $5, updated_at = now()
		WHERE id = $1 AND household_id = $2`, h.ID, householdID, h.Name, sealed, byMember)
	if err != nil {
		return 0, holderErr(err)
	}
	if tag.RowsAffected() == 0 {
		return 0, ErrHolderNotFound
	}
	return h.ID, nil
}

// DeleteHolder removes a holder and their details.
func DeleteHolder(ctx context.Context, q db.Q, householdID, id int64) error {
	tag, err := q.Exec(ctx, `DELETE FROM account_holder WHERE id = $1 AND household_id = $2`, id, householdID)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrHolderNotFound
	}
	return err
}

// Remembered statement passwords (Kairav 2026-12-15): a password a member typed into a locked
// statement's card, kept only when they ticked "Remember" and it opened the file. Kept per member and
// sender address, sealed under SECRETS_KEY, so next month's statement from that sender opens on its
// own. The app lists them (sender and account, never the password) and can forget one.

// SavedPassword describes one remembered password, without the password.
type SavedPassword struct {
	ID      int64     `json:"id"`
	Sender  string    `json:"sender"`
	Account string    `json:"account,omitempty"` // "HDFC Bank bank ··1492" when the statement matched one
	SavedAt time.Time `json:"saved_at"`
}

// SenderKey is the address a statement's From header names, lower case ("" when it names none).
func SenderKey(from string) string {
	if a, err := mail.ParseAddress(from); err == nil {
		return strings.ToLower(a.Address)
	}
	from = strings.ToLower(strings.TrimSpace(from))
	if strings.Contains(from, "@") && !strings.ContainsAny(from, " <>") {
		return from
	}
	return ""
}

func passwordLabel(household, member int64, sender string) string {
	return fmt.Sprintf("statement_password:%d:%d:%s", household, member, sender)
}

// Remember keeps a password for the member's statements from sender (an address, see SenderKey),
// replacing the one kept for the same sender and account. registryID may be nil.
func Remember(ctx context.Context, q db.Q, key []byte, householdID, memberID int64, sender string, registryID *int64, password string) error {
	if sender == "" || password == "" {
		return errors.New("nothing to remember")
	}
	sealed, err := SealBytes(key, passwordLabel(householdID, memberID, sender), []byte(password))
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO statement_password (household_id, member_id, sender, registry_id, sealed)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (member_id, sender, (COALESCE(registry_id, 0))) DO UPDATE SET sealed = EXCLUDED.sealed, created_at = now()`,
		householdID, memberID, sender, registryID, sealed)
	return err
}

// RememberedFor returns the passwords kept for statements from sender: the member's own first, then
// other members'.
func RememberedFor(ctx context.Context, q db.Q, key []byte, householdID, memberID int64, sender string) ([]string, error) {
	if sender == "" {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT member_id, sealed FROM statement_password WHERE household_id = $1 AND sender = $2
		ORDER BY member_id = $3 DESC, created_at DESC`, householdID, sender, memberID)
	if err != nil {
		return nil, err
	}
	type row struct {
		member int64
		sealed []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.member, &x.sealed)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range got {
		pw, err := OpenBytes(key, passwordLabel(householdID, r.member, sender), r.sealed)
		if err != nil {
			return nil, err
		}
		out = append(out, string(pw))
	}
	return out, nil
}

// SavedPasswords lists what a member has remembered, without the passwords.
func SavedPasswords(ctx context.Context, q db.Q, memberID int64) ([]SavedPassword, error) {
	rows, err := q.Query(ctx, `SELECT p.id, p.sender, COALESCE(trim(r.institution || ' ' || r.kind || COALESCE(' ··' || r.last4, '')), ''),
		p.created_at
		FROM statement_password p LEFT JOIN account_registry r ON r.id = p.registry_id
		WHERE p.member_id = $1 ORDER BY p.sender, p.id`, memberID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SavedPassword, error) {
		var s SavedPassword
		err := r.Scan(&s.ID, &s.Sender, &s.Account, &s.SavedAt)
		return s, err
	})
	if out == nil {
		out = []SavedPassword{}
	}
	return out, err
}

// Forget removes one of the member's remembered passwords.
func Forget(ctx context.Context, q db.Q, memberID, id int64) error {
	tag, err := q.Exec(ctx, `DELETE FROM statement_password WHERE id = $1 AND member_id = $2`, id, memberID)
	if err == nil && tag.RowsAffected() == 0 {
		err = errors.New("no such saved password")
	}
	return err
}
