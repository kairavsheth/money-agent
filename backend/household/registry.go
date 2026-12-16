package household

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// Access gives another member a role on an account.
type Access struct {
	MemberID int64  `json:"member_id"`
	Role     string `json:"role"` // manager, user, viewer
}

type Policy struct {
	MemberID int64  `json:"member_id"`
	Mode     string `json:"mode"` // reimburse, allowance, family
}

// Account is one financial account in the registry.
type Account struct {
	ID                 int64    `json:"id"`
	LedgerAccount      string   `json:"ledger_account"`
	Kind               string   `json:"kind"`
	Institution        string   `json:"institution"`
	Last4              *string  `json:"last4,omitempty"`
	VPA                *string  `json:"vpa,omitempty"`
	SenderIDs          []string `json:"sender_ids"`
	LegalOwnerMemberID int64    `json:"legal_owner_member_id"`
	Purpose            string   `json:"purpose"`
	SpendDefault       string   `json:"spend_default"`
	Visibility         string   `json:"visibility"`
	IsFamilyAccount    bool     `json:"is_family_account"`
	Access             []Access `json:"access"`
	Policies           []Policy `json:"settlement_policies"`
	Nickname           *string  `json:"nickname,omitempty"`
	Verified           bool     `json:"verified"`
	// Label is how people see it: the nickname, else "HDFC card ··4250".
	Label string `json:"label"`
	// DrawsFrom: for a debit card, the bank accounts (registry ids) it can take money from.
	DrawsFrom []int64 `json:"draws_from,omitempty"`
}

// ledgerName derives the ledger account from the registry facts, e.g. Assets:Bank:HDFC-2210 or
// Liabilities:Card:ICICI-4417.
func ledgerName(a Account, ownerName string) (name, kind string, err error) {
	tail := ledger.Component(a.Institution)
	if a.Last4 != nil {
		tail += "-" + *a.Last4
	} else if a.VPA != nil {
		tail = ledger.Component(*a.VPA)
	}
	switch a.Kind {
	case "bank":
		return "Assets:Bank:" + tail, "asset", nil
	case "card":
		return "Liabilities:Card:" + tail, "liability", nil
	case "debit_card":
		// A debit card holds no money: its account only holds a payment until we know which linked
		// bank account it came from (see debitcard).
		return "Assets:DebitCard:" + tail, "asset", nil
	case "upi":
		return "Assets:UPI:" + tail, "asset", nil
	case "wallet":
		return "Assets:Wallet:" + tail, "asset", nil
	case "demat":
		return "Assets:Demat:" + tail, "asset", nil
	case "cash":
		return "Assets:Cash:" + ledger.Component(ownerName), "asset", nil
	case "loan":
		return "Liabilities:Loan:" + tail, "liability", nil
	case "other":
		return "Assets:Other:" + tail, "asset", nil
	}
	return "", "", fmt.Errorf("%w: unknown account kind %q", ErrInvalid, a.Kind)
}

// CreateAccount registers an account. q must be a member transaction: row-level security lets a
// member register their own accounts and the admin register anyone's.
func CreateAccount(ctx context.Context, q db.Q, householdID, me int64, a Account) (Account, error) {
	if a.LegalOwnerMemberID == 0 {
		a.LegalOwnerMemberID = me
	}
	if a.Last4 != nil && len(*a.Last4) != 4 {
		return Account{}, fmt.Errorf("%w: last4 must be 4 digits", ErrInvalid)
	}
	if a.Kind != "cash" && strings.TrimSpace(a.Institution) == "" && a.VPA == nil {
		return Account{}, fmt.Errorf("%w: institution is required", ErrInvalid)
	}
	if a.Purpose == "" {
		a.Purpose = "personal"
	}
	if a.SpendDefault == "" {
		a.SpendDefault = "owner"
	}
	if a.Visibility == "" {
		a.Visibility = "private"
	}
	if a.SenderIDs == nil {
		a.SenderIDs = []string{}
	}
	var ownerName string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`,
		a.LegalOwnerMemberID, householdID).Scan(&ownerName); err != nil {
		return Account{}, fmt.Errorf("%w: legal owner %d is not in this household", ErrInvalid, a.LegalOwnerMemberID)
	}
	name, kind, err := ledgerName(a, ownerName)
	if err != nil {
		return Account{}, err
	}
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE household_id = $1 AND name = $2)`,
		householdID, name).Scan(&exists); err != nil {
		return Account{}, err
	}
	if exists {
		return Account{}, fmt.Errorf("%w: ledger account %s already exists", ErrConflict, name)
	}
	accID, err := ledger.EnsureAccount(ctx, q, householdID, name, kind, nil)
	if err != nil {
		return Account{}, err
	}
	id, err := db.NextID(ctx, q, "account_registry")
	if err != nil {
		return Account{}, err
	}
	_, err = q.Exec(ctx, `INSERT INTO account_registry (id, household_id, account_id, kind, institution, last4, vpa, sender_ids,
		legal_owner_member_id, purpose, spend_default, visibility, is_family_account)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		id, householdID, accID, a.Kind, strings.TrimSpace(a.Institution), a.Last4, a.VPA, a.SenderIDs,
		a.LegalOwnerMemberID, a.Purpose, a.SpendDefault, a.Visibility, a.IsFamilyAccount)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "42501" {
			return Account{}, ErrForbidden
		}
		if errors.As(err, &pe) && pe.Code == "23505" {
			return Account{}, fmt.Errorf("%w: %s", ErrConflict, pe.Detail)
		}
		if errors.As(err, &pe) && (pe.Code == "23514" || pe.Code == "22P02") {
			return Account{}, fmt.Errorf("%w: %s", ErrInvalid, pe.Message)
		}
		return Account{}, err
	}
	for _, x := range a.Access {
		if err := SetAccess(ctx, q, id, x); err != nil {
			return Account{}, err
		}
	}
	for _, p := range a.Policies {
		if err := SetPolicy(ctx, q, id, p); err != nil {
			return Account{}, err
		}
	}
	return GetAccount(ctx, q, id)
}

var ErrConflict = errors.New("conflict")

func SetAccess(ctx context.Context, q db.Q, registryID int64, x Access) error {
	if x.Role != "manager" && x.Role != "user" && x.Role != "viewer" {
		return fmt.Errorf("%w: role must be manager, user or viewer", ErrInvalid)
	}
	_, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, registryID, x.MemberID, x.Role)
	return rlsErr(err)
}

func SetPolicy(ctx context.Context, q db.Q, registryID int64, p Policy) error {
	if p.Mode != "reimburse" && p.Mode != "allowance" && p.Mode != "family" {
		return fmt.Errorf("%w: mode must be reimburse, allowance or family", ErrInvalid)
	}
	_, err := q.Exec(ctx, `INSERT INTO settlement_policy (registry_id, member_id, mode) VALUES ($1, $2, $3)
		ON CONFLICT (registry_id, member_id) DO UPDATE SET mode = EXCLUDED.mode, updated_at = now()`,
		registryID, p.MemberID, p.Mode)
	return rlsErr(err)
}

func rlsErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42501" {
		return ErrForbidden
	}
	return err
}

const accountCols = `r.id, a.name, r.kind, r.institution, r.last4, r.vpa, r.sender_ids, r.legal_owner_member_id,
	r.purpose, r.spend_default, r.visibility, r.is_family_account, r.nickname, r.verified_at IS NOT NULL`

func scanAccount(row pgx.Row) (Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.LedgerAccount, &a.Kind, &a.Institution, &a.Last4, &a.VPA, &a.SenderIDs,
		&a.LegalOwnerMemberID, &a.Purpose, &a.SpendDefault, &a.Visibility, &a.IsFamilyAccount, &a.Nickname, &a.Verified)
	a.Label = Label(a.Kind, a.Institution, a.Last4, a.VPA, a.Nickname)
	return a, err
}

// Label names an account for people: its nickname, else "HDFC card ··4250", "SBI a/c ··1492".
func Label(kind, institution string, last4, vpa, nickname *string) string {
	if nickname != nil && strings.TrimSpace(*nickname) != "" {
		return strings.TrimSpace(*nickname)
	}
	inst := strings.TrimSpace(institution)
	noun := map[string]string{"bank": "a/c", "card": "card", "debit_card": "debit card", "upi": "UPI", "wallet": "wallet", "demat": "demat",
		"cash": "cash", "loan": "loan", "other": ""}[kind]
	if strings.HasPrefix(inst, "Unknown ") {
		return "Unknown account"
	}
	out := strings.TrimSpace(inst + " " + noun)
	if last4 != nil && *last4 != "" {
		out += " ··" + *last4
	} else if vpa != nil && *vpa != "" {
		out = *vpa
	}
	if out == "" {
		return "Account"
	}
	return out
}

// GetAccount reads one account with its access list and policies. Under RLS a hidden account is not found.
func GetAccount(ctx context.Context, q db.Q, id int64) (Account, error) {
	a, err := scanAccount(q.QueryRow(ctx, `SELECT `+accountCols+` FROM account_registry r
		JOIN account a ON a.id = r.account_id WHERE r.id = $1`, id))
	if err != nil {
		return Account{}, err
	}
	return withDetails(ctx, q, a)
}

func withDetails(ctx context.Context, q db.Q, a Account) (Account, error) {
	rows, err := q.Query(ctx, `SELECT member_id, role FROM account_access WHERE registry_id = $1 ORDER BY member_id, role`, a.ID)
	if err != nil {
		return a, err
	}
	a.Access, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Access])
	if err != nil {
		return a, err
	}
	rows, err = q.Query(ctx, `SELECT member_id, mode FROM settlement_policy WHERE registry_id = $1 ORDER BY member_id`, a.ID)
	if err != nil {
		return a, err
	}
	a.Policies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Policy])
	if err != nil || a.Kind != "debit_card" {
		return a, err
	}
	rows, err = q.Query(ctx, `SELECT bank_registry_id FROM debit_card_link WHERE card_registry_id = $1 ORDER BY bank_registry_id`, a.ID)
	if err != nil {
		return a, err
	}
	a.DrawsFrom, err = pgx.CollectRows(rows, pgx.RowTo[int64])
	return a, err
}

// ListAccounts returns the accounts the current member may see.
func ListAccounts(ctx context.Context, q db.Q) ([]Account, error) {
	rows, err := q.Query(ctx, `SELECT `+accountCols+` FROM account_registry r JOIN account a ON a.id = r.account_id
		WHERE r.archived_at IS NULL ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Account, error) { return scanAccount(r) })
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i], err = withDetails(ctx, q, list[i]); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// Members lists the household's members (visible to every member).
type Member struct {
	ID          int64  `json:"id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

func ListMembers(ctx context.Context, q db.Q) ([]Member, error) {
	rows, err := q.Query(ctx, `SELECT id, display_name, role FROM member ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Member])
}
