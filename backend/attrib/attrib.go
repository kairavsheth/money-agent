// Package attrib fills the three facts of a transaction (spec, Household): paid from (the
// registry account), spent by (which member made the payment) and spent for (a member, the family,
// or shared). No model is involved: phone signals and past answers, else the account's manager is
// asked "Who made this?".
package attrib

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Signal names stored in the inferred map.
const (
	SoleUser     = "sole_user"    // the account has one user
	Notification = "notification" // the payment app's notification arrived on this member's phone
	Dictation    = "dictation"    // the member said they paid
	Pattern      = "pattern"      // past answers for this account and merchant
	AccountDflt  = "account_default"
	Default      = "default"
	Asked        = "asked"
)

// Pattern thresholds: at least patternMin answered transactions, patternShare of them agreeing.
const (
	patternMin   = 3
	patternShare = 0.8
)

// Facts are spent by and spent for, with where each came from. Firm facts need no question.
type Facts struct {
	SpentBy        *int64            `json:"spent_by_member_id"`
	SpentFor       string            `json:"spent_for,omitempty"` // member | family | shared
	SpentForMember *int64            `json:"spent_for_member_id,omitempty"`
	Inferred       map[string]string `json:"inferred"`
}

// ForFirm: the spent-for fact needs no question (a pattern, the account's default, or an answer).
func (f Facts) ForFirm() bool {
	s := f.Inferred["spent_for"]
	return f.SpentFor != "" && (s == Pattern || s == AccountDflt || s == Asked)
}

// Account is what inference needs to know about a registry account.
type Account struct {
	ID, Owner  int64
	Users      []int64 // owner, managers and users
	Managers   []int64 // who gets "Who made this?" (the owner when nobody is named)
	FamilyDflt bool    // spends default to the family pool
	FamilyAcct bool    // backs the family pool
}

// LoadAccount reads a registry account's people.
func LoadAccount(ctx context.Context, q db.Q, regID int64) (Account, error) {
	a := Account{ID: regID}
	var spendDefault string
	if err := q.QueryRow(ctx, `SELECT legal_owner_member_id, spend_default, is_family_account FROM account_registry WHERE id = $1`, regID).
		Scan(&a.Owner, &spendDefault, &a.FamilyAcct); err != nil {
		return a, err
	}
	a.FamilyDflt = spendDefault == "family" || a.FamilyAcct
	a.Users = []int64{a.Owner}
	rows, err := q.Query(ctx, `SELECT member_id, role FROM account_access WHERE registry_id = $1 ORDER BY member_id`, regID)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var m int64
		var role string
		if err := rows.Scan(&m, &role); err != nil {
			return a, err
		}
		if role == "viewer" {
			continue
		}
		if !slices.Contains(a.Users, m) {
			a.Users = append(a.Users, m)
		}
		if role == "manager" && !slices.Contains(a.Managers, m) {
			a.Managers = append(a.Managers, m)
		}
	}
	if len(a.Managers) == 0 {
		a.Managers = []int64{a.Owner}
	}
	return a, rows.Err()
}

// Signals is what was seen when the transaction arrived.
type Signals struct {
	PhoneMember int64  // the member whose phone reported it (0: none, e.g. a statement)
	Channel     string // sms | notification | email | statement
	MerchantKey string
}

// Infer fills spent by and spent for from the account and the signals. SpentBy stays nil when no
// signal is decisive.
func Infer(ctx context.Context, q db.Q, hh int64, a Account, s Signals) (Facts, error) {
	f := Facts{Inferred: map[string]string{}}
	set := func(m int64, how string) {
		f.SpentBy = &m
		f.Inferred["spent_by"] = how
	}
	switch {
	case len(a.Users) == 1:
		set(a.Users[0], SoleUser)
	case s.Channel == "notification" && slices.Contains(a.Users, s.PhoneMember):
		// A payment app notifies the phone it was used on; a bank SMS goes to the registered number.
		set(s.PhoneMember, Notification)
	case s.Channel == "dictation" && slices.Contains(a.Users, s.PhoneMember):
		set(s.PhoneMember, Dictation)
	case s.MerchantKey != "":
		m, ok, err := majority(ctx, q, `SELECT a.spent_by_member_id::text FROM txn_attribution a JOIN txn_proposal p ON p.entry_id = a.entry_id
			WHERE a.household_id = $1 AND a.paid_from_registry_id = $2 AND p.merchant_key = $3
			  AND a.inferred->>'spent_by' = 'asked' AND a.spent_by_member_id IS NOT NULL`, hh, a.ID, s.MerchantKey)
		if err != nil {
			return f, err
		}
		if id, err := strconv.ParseInt(m, 10, 64); ok && err == nil {
			set(id, Pattern)
		}
	}
	if f.SpentBy == nil {
		return f, nil
	}
	return f, InferFor(ctx, q, hh, a, s.MerchantKey, &f)
}

// InferFor fills spent for once the spender is known.
func InferFor(ctx context.Context, q db.Q, hh int64, a Account, merchant string, f *Facts) error {
	if merchant != "" {
		v, ok, err := majority(ctx, q, `SELECT a.spent_for || ':' || COALESCE(a.spent_for_member_id::text, '')
			FROM txn_attribution a JOIN txn_proposal p ON p.entry_id = a.entry_id
			WHERE a.household_id = $1 AND p.merchant_key = $2 AND a.spent_by_member_id = $3
			  AND a.inferred->>'spent_for' = 'asked' AND a.spent_for IS NOT NULL`, hh, merchant, *f.SpentBy)
		if err != nil {
			return err
		}
		if ok {
			kind, member, _ := strings.Cut(v, ":")
			f.SpentFor, f.SpentForMember = kind, nil
			if id, err := strconv.ParseInt(member, 10, 64); err == nil {
				f.SpentForMember = &id
			}
			f.Inferred["spent_for"] = Pattern
			return nil
		}
	}
	if a.FamilyDflt {
		f.SpentFor, f.SpentForMember = "family", nil
		f.Inferred["spent_for"] = AccountDflt
		return nil
	}
	f.SpentFor, f.SpentForMember = "member", f.SpentBy
	f.Inferred["spent_for"] = Default
	return nil
}

// majority returns the value at least patternShare of at least patternMin rows agree on.
func majority(ctx context.Context, q db.Q, sql string, args ...any) (string, bool, error) {
	rows, err := q.Query(ctx, `SELECT v, count(*) OVER (PARTITION BY v), count(*) OVER () FROM (`+sql+`) AS t(v)
		ORDER BY 2 DESC LIMIT 1`, args...)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", false, rows.Err()
	}
	var v string
	var n, total int
	if err := rows.Scan(&v, &n, &total); err != nil {
		return "", false, err
	}
	return v, n >= patternMin && float64(n) >= patternShare*float64(total), rows.Err()
}

// Record writes (or updates) the facts of a posted debit. answered marks a human answer.
func Record(ctx context.Context, q db.Q, hh, entryID, regID int64, f Facts, asked *int64, answered bool) error {
	var spentFor *string
	if f.SpentFor != "" {
		spentFor = &f.SpentFor
	}
	inf := f.Inferred
	if inf == nil {
		inf = map[string]string{}
	}
	_, err := q.Exec(ctx, `INSERT INTO txn_attribution (entry_id, household_id, paid_from_registry_id, spent_by_member_id,
		spent_for, spent_for_member_id, inferred, asked_member_id, asked_at, answered_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $8::bigint IS NULL THEN NULL ELSE now() END,
		        CASE WHEN $9 THEN now() END)
		ON CONFLICT (entry_id) DO UPDATE SET spent_by_member_id = EXCLUDED.spent_by_member_id,
		  spent_for = EXCLUDED.spent_for, spent_for_member_id = EXCLUDED.spent_for_member_id, inferred = EXCLUDED.inferred,
		  asked_member_id = COALESCE(EXCLUDED.asked_member_id, txn_attribution.asked_member_id),
		  asked_at = COALESCE(txn_attribution.asked_at, EXCLUDED.asked_at),
		  answered_at = COALESCE(EXCLUDED.answered_at, txn_attribution.answered_at)`,
		entryID, hh, regID, f.SpentBy, spentFor, f.SpentForMember, inf, asked, answered)
	return err
}

// ErrNotMember: the member named isn't in the household.
var ErrNotMember = errors.New("not a member of this household")

// CheckMember verifies a member id belongs to the household.
func CheckMember(ctx context.Context, q db.Q, hh, member int64) error {
	var ok bool
	err := q.QueryRow(ctx, `SELECT true FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotMember
	}
	return err
}

// Members lists the household's members for a "Who made this?" question.
func Members(ctx context.Context, q db.Q, hh int64) ([]map[string]any, error) {
	rows, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"member_id": id, "name": name})
	}
	return out, rows.Err()
}

// Backfill records the facts of debits that reached the ledger without a phone proposal (statement
// lines), from what the account alone says. Unknown facts stay empty and show as unattributed.
func Backfill(ctx context.Context, q db.Q, hh int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT e.id, r.id FROM journal_entry e
		JOIN posting p ON p.entry_id = e.id AND p.amount_paise < 0
		JOIN account_registry r ON r.account_id = p.account_id
		WHERE e.household_id = $1 AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_attribution a WHERE a.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE e.id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM posting x JOIN account_registry rx ON rx.account_id = x.account_id
		                  WHERE x.entry_id = e.id AND x.id <> p.id)
		  AND NOT EXISTS (SELECT 1 FROM raw_event re WHERE re.id = e.raw_event_id AND re.source IN ('splitwise'))
		ORDER BY e.id LIMIT 500`, hh)
	if err != nil {
		return 0, err
	}
	type pair struct{ entry, reg int64 }
	var todo []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.entry, &p.reg); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	accts := map[int64]Account{}
	for _, p := range todo {
		a, ok := accts[p.reg]
		if !ok {
			if a, err = LoadAccount(ctx, q, p.reg); err != nil {
				return 0, err
			}
			accts[p.reg] = a
		}
		f, err := Infer(ctx, q, hh, a, Signals{Channel: "statement"})
		if err != nil {
			return 0, err
		}
		if err := Record(ctx, q, hh, p.entry, p.reg, f, nil, false); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}
