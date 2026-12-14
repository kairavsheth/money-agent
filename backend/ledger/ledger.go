// Package ledger writes balanced, append-only journal entries in integer paise.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// System account keys, created on first use for each household.
const (
	KeyUncategorizedExpense = "uncategorized:expense"
	KeyUncategorizedIncome  = "uncategorized:income"
	KeyOpeningBalances      = "opening_balances"
	KeyFamilyPool           = "family_pool"
	KeySplitwiseExpense     = "splitwise:expense"
	KeySplitwiseClearing    = "splitwise:settlements"
	KeyTransfers            = "transfers:household"
)

var systemAccounts = map[string]struct{ name, kind string }{
	KeyUncategorizedExpense: {"Expenses:Uncategorized", "expense"},
	KeyUncategorizedIncome:  {"Income:Uncategorized", "income"},
	KeyOpeningBalances:      {"Equity:Opening-Balances", "equity"},
	KeyFamilyPool:           {"Equity:Household:Family-Pool", "equity"},
	KeySplitwiseExpense:     {"Expenses:Splitwise:Uncategorized", "expense"},
	KeySplitwiseClearing:    {"Assets:Clearing:Splitwise-Settlements", "asset"},
	// Money moving between two household accounts passes through here: neither spending nor income.
	KeyTransfers: {"Assets:Clearing:Household-Transfers", "asset"},
}

var nonComponent = regexp.MustCompile(`[^A-Za-z0-9]+`)

// Component turns free text ("HDFC Bank", "Priya S.") into one Beancount account component ("HDFC-Bank", "Priya-S").
func Component(s string) string {
	c := strings.Trim(nonComponent.ReplaceAllString(s, "-"), "-")
	if c == "" {
		return "X"
	}
	if c[0] >= 'a' && c[0] <= 'z' {
		c = strings.ToUpper(c[:1]) + c[1:]
	}
	return c
}

// EnsureAccount returns the id of the named account, creating it if needed.
func EnsureAccount(ctx context.Context, q db.Q, householdID int64, name, kind string, owner *int64) (int64, error) {
	if _, err := q.Exec(ctx, `INSERT INTO account (household_id, name, kind, owner_member_id)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, householdID, name, kind, owner); err != nil {
		return 0, fmt.Errorf("account %s: %w", name, err)
	}
	var id int64
	var gotKind string
	if err := q.QueryRow(ctx, `SELECT id, kind FROM account WHERE household_id = $1 AND name = $2`,
		householdID, name).Scan(&id, &gotKind); err != nil {
		return 0, fmt.Errorf("account %s: %w", name, err)
	}
	if gotKind != kind {
		return 0, fmt.Errorf("account %s exists with kind %s, not %s", name, gotKind, kind)
	}
	return id, nil
}

// SystemAccount returns one of the household's fixed accounts (see the Key* constants).
func SystemAccount(ctx context.Context, q db.Q, householdID int64, key string) (int64, error) {
	a, ok := systemAccounts[key]
	if !ok {
		return 0, fmt.Errorf("unknown system account %q", key)
	}
	if _, err := q.Exec(ctx, `INSERT INTO account (household_id, name, kind, system_key)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, householdID, a.name, a.kind, key); err != nil {
		return 0, err
	}
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM account WHERE household_id = $1 AND system_key = $2`, householdID, key).Scan(&id)
	return id, err
}

type Posting struct {
	AccountID int64
	Paise     int64
	Memo      string
}

type Entry struct {
	HouseholdID int64
	Date        time.Time
	Narration   string
	RawEventID  *int64
	CreatedBy   string // system, user, agent
	ReversesID  *int64
	Postings    []Posting
}

var ErrUnbalanced = errors.New("entry does not balance")

// Post writes one entry and its postings. The database re-checks the balance at commit.
func Post(ctx context.Context, q db.Q, e Entry) (int64, error) {
	if len(e.Postings) < 2 {
		return 0, fmt.Errorf("entry needs at least two postings")
	}
	var sum int64
	for _, p := range e.Postings {
		if p.Paise == 0 {
			return 0, fmt.Errorf("zero posting to account %d", p.AccountID)
		}
		sum += p.Paise
	}
	if sum != 0 {
		return 0, fmt.Errorf("%w by %d paise", ErrUnbalanced, sum)
	}
	id, err := db.NextID(ctx, q, "journal_entry")
	if err != nil {
		return 0, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO journal_entry (id, household_id, entry_date, narration, raw_event_id, created_by, reverses_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, e.HouseholdID, e.Date, e.Narration, e.RawEventID, e.CreatedBy, e.ReversesID); err != nil {
		return 0, err
	}
	for _, p := range e.Postings {
		var memo *string
		if p.Memo != "" {
			memo = &p.Memo
		}
		if _, err := q.Exec(ctx, `INSERT INTO posting (entry_id, account_id, amount_paise, memo) VALUES ($1, $2, $3, $4)`,
			id, p.AccountID, p.Paise, memo); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// Reverse posts the mirror image of an entry. History is never edited. The reversal takes the
// original's date and raw event, so it lands in the same month and the same transaction: month
// totals change where the money was, and the pair nets to nothing in History and on the payment page.
func Reverse(ctx context.Context, q db.Q, householdID, entryID int64, narration, createdBy string) (int64, error) {
	var date time.Time
	var raw *int64
	if err := q.QueryRow(ctx, `SELECT entry_date, raw_event_id FROM journal_entry WHERE id = $1`, entryID).Scan(&date, &raw); err != nil {
		return 0, fmt.Errorf("entry %d: %w", entryID, err)
	}
	rows, err := q.Query(ctx, `SELECT account_id, amount_paise FROM posting WHERE entry_id = $1 ORDER BY id`, entryID)
	if err != nil {
		return 0, err
	}
	ps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Posting, error) {
		var p Posting
		err := r.Scan(&p.AccountID, &p.Paise)
		p.Paise = -p.Paise
		return p, err
	})
	if err != nil {
		return 0, err
	}
	if len(ps) == 0 {
		return 0, fmt.Errorf("entry %d not found or has no postings", entryID)
	}
	return Post(ctx, q, Entry{HouseholdID: householdID, Date: date, Narration: narration, RawEventID: raw,
		CreatedBy: createdBy, ReversesID: &entryID, Postings: ps})
}

// Balance is the sum of an account's postings up to and including a date (or all time if zero).
func Balance(ctx context.Context, q db.Q, accountID int64, through time.Time) (int64, error) {
	var b int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0) FROM posting p
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.account_id = $1 AND ($2::date IS NULL OR e.entry_date <= $2::date)`,
		accountID, nullDate(through)).Scan(&b)
	return b, err
}

// Balances returns every account's all-time balance by name.
func Balances(ctx context.Context, q db.Q, householdID int64) (map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT a.name, COALESCE(SUM(p.amount_paise), 0)
		FROM account a JOIN posting p ON p.account_id = a.id
		WHERE a.household_id = $1 GROUP BY a.name`, householdID)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	var name string
	var b int64
	_, err = pgx.ForEachRow(rows, []any{&name, &b}, func() error { out[name] = b; return nil })
	return out, err
}

func nullDate(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// StarterCategories give a new household a useful category picker on day one; members add more by
// answering with a new name.
var StarterCategories = []struct{ Name, Kind string }{
	{"Expenses:Food:Groceries", "expense"}, {"Expenses:Food:Dining", "expense"}, {"Expenses:Food:Delivery", "expense"},
	{"Expenses:Transport:Fuel", "expense"}, {"Expenses:Transport:Cabs", "expense"}, {"Expenses:Transport:Public", "expense"},
	{"Expenses:Home:Rent", "expense"}, {"Expenses:Home:Maintenance", "expense"}, {"Expenses:Home:Staff", "expense"},
	{"Expenses:Utilities:Electricity", "expense"}, {"Expenses:Utilities:Gas", "expense"}, {"Expenses:Utilities:Water", "expense"},
	{"Expenses:Utilities:Mobile-Internet", "expense"}, {"Expenses:Shopping:Clothes", "expense"},
	{"Expenses:Shopping:Electronics", "expense"}, {"Expenses:Shopping:Household", "expense"},
	{"Expenses:Health:Medical", "expense"}, {"Expenses:Health:Insurance", "expense"}, {"Expenses:Health:Fitness", "expense"},
	{"Expenses:Education:Fees", "expense"}, {"Expenses:Education:Books", "expense"},
	{"Expenses:Entertainment:Subscriptions", "expense"}, {"Expenses:Entertainment:Outings", "expense"},
	{"Expenses:Travel:Stay", "expense"}, {"Expenses:Travel:Tickets", "expense"},
	{"Expenses:Personal:Care", "expense"}, {"Expenses:Gifts", "expense"}, {"Expenses:Donations", "expense"},
	{"Expenses:Fees:Bank", "expense"}, {"Expenses:Taxes", "expense"},
	{"Income:Salary", "income"}, {"Income:Interest", "income"}, {"Income:Dividends", "income"},
	{"Income:Refunds", "income"}, {"Income:Gifts", "income"}, {"Income:Other", "income"},
}

// EnsureStarterCategories creates the starter categories when the household has no category yet.
func EnsureStarterCategories(ctx context.Context, q db.Q, householdID int64) error {
	var any bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE household_id = $1 AND kind IN ('expense','income')
		AND system_key IS NULL)`, householdID).Scan(&any); err != nil || any {
		return err
	}
	for _, c := range StarterCategories {
		if _, err := EnsureAccount(ctx, q, householdID, c.Name, c.Kind, nil); err != nil {
			return err
		}
	}
	return nil
}
