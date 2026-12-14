// Package categories is the family's one category list and how it is managed (Kairav, 2026-12-14:
// "if a category is added, that should be applied to the entire family").
//
// Categories are the household-level expense and income accounts plus Assets:Investing:* (money put
// into investments). Every member's picker, card chips, System 1, the agent and the reports read the
// same accounts, so adding, renaming, hiding or merging one here changes it for everybody at once.
//
// Payments never lose their category: postings point at an account id, so a rename (an UPDATE of the
// account's name) carries every filed payment with it, and the old name stays as an alias
// (category_alias) so code and replies that still say it land on the renamed account. A merge moves
// each payment's money with a move entry on the payment's own date and raw event (it folds into the
// payment's History row like any re-filing), points proposals, merchant memory, budgets and
// Splitwise links at the other category, and closes the merged account. Migration 320.
package categories

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/spending"
)

var (
	// ErrInvalid: a name, parent or kind that can't be used. Its text says why, for the member.
	ErrInvalid = errors.New("invalid")
	// ErrNotFound: no such category in the household.
	ErrNotFound = errors.New("not found")
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Kinds as the phone sees them.
const (
	KindSpend  = "spend"  // Expenses:*
	KindIncome = "income" // Income:*
	KindInvest = "invest" // Assets:Investing:*
)

var roots = map[string]struct{ prefix, kind string }{
	KindSpend:  {"Expenses", "expense"},
	KindIncome: {"Income", "income"},
	KindInvest: {"Assets:Investing", "asset"},
}

// Protected categories are booked into by name somewhere in the app; renaming or merging one away
// would quietly break that feature, so only hiding is allowed. The value says why, for the member.
var Protected = map[string]string{
	"Expenses:Health:Medical":   "medical claims look for hospital and pharmacy payments here",
	"Expenses:Health:Insurance": "health cover is found from premiums filed here",
	"Expenses:Home:Staff":       "staff pay is filed here",
	"Expenses:Gifts":            "gifts to people are filed here",
	"Expenses:Investments":      "investment charges (brokerage, STT) are booked here",
	"Income:Dividends":          "dividends are booked here",
	"Income:Capital-Gains":      "capital gains are booked here",
}

// protectedWhy says why a category (or one under it) can't be renamed or merged away; "" when it can.
func protectedWhy(name string) string {
	if why, ok := Protected[name]; ok {
		return why
	}
	for p, why := range Protected {
		if strings.HasPrefix(p, name+":") || strings.HasPrefix(name, p+":") {
			return why
		}
	}
	return ""
}

// Category is one category with what the manager screen shows.
type Category struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`  // the account: "Expenses:Food:Delivery"
	Label    string `json:"label"` // "Food · Delivery"
	Leaf     string `json:"leaf"`  // "Delivery"
	Kind     string `json:"kind"`  // spend | income | invest
	Parent   string `json:"parent,omitempty"`
	Depth    int    `json:"depth"`
	Hidden   bool   `json:"hidden"`
	Payments int    `json:"payments"` // filed in the last 12 months, across the family
	// Class: for spends, whether analytics counts it as a spend or an obligation (spending.Classes),
	// and whether the family chose that (else it is the default).
	Class       string `json:"class,omitempty"`
	ClassChosen bool   `json:"class_chosen,omitempty"`
	// Locked: why it can't be renamed or merged away ("" when it can).
	Locked string `json:"locked,omitempty"`
}

// KindOf is the phone's kind for an account name ("" for a name that is no category).
func KindOf(name string) string {
	switch {
	case categorize.IsInvesting(name):
		return KindInvest
	case strings.HasPrefix(name, "Expenses:"):
		return KindSpend
	case strings.HasPrefix(name, "Income:"):
		return KindIncome
	}
	return ""
}

// listable: a household-level account that is a category a member could file under.
const listable = `household_id = $1 AND owner_member_id IS NULL AND system_key IS NULL AND merged_into_id IS NULL
	AND (kind IN ('expense','income') OR name LIKE 'Assets:Investing:%')`

// List is every category of the household, hidden ones included, sorted by kind then name. q must
// see every account (the system role).
func List(ctx context.Context, q db.Q, hh int64, now time.Time) ([]Category, error) {
	if err := ledger.EnsureStarterCategories(ctx, q, hh); err != nil {
		return nil, err
	}
	classes, err := spending.LoadClasses(ctx, q, hh)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT a.id, a.name, a.closed_on IS NOT NULL,
			(SELECT count(DISTINCT COALESCE('r' || e.raw_event_id, 'e' || e.id)) FROM posting p JOIN journal_entry e ON e.id = p.entry_id
			  WHERE p.account_id = a.id AND e.entry_date > $2::date - 365 AND p.amount_paise <> 0)
		FROM account a WHERE `+strings.ReplaceAll(listable, "household_id", "a.household_id"), hh, now.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Category
	for rows.Next() {
		var c Category
		var n int64
		if err := rows.Scan(&c.ID, &c.Name, &c.Hidden, &n); err != nil {
			return nil, err
		}
		if !categorize.Pickable(c.Name) {
			continue
		}
		c.Payments = int(n)
		fill(&c, classes)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	order := map[string]int{KindSpend: 0, KindInvest: 1, KindIncome: 2}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return order[out[i].Kind] < order[out[j].Kind]
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func fill(c *Category, classes spending.Classes) {
	c.Kind = KindOf(c.Name)
	c.Label = categorize.Label(c.Name)
	base := roots[c.Kind].prefix
	rest := strings.TrimPrefix(c.Name, base+":")
	parts := strings.Split(rest, ":")
	c.Leaf = categorize.Words(parts[len(parts)-1])
	c.Depth = len(parts) - 1
	if len(parts) > 1 {
		c.Parent = base + ":" + strings.Join(parts[:len(parts)-1], ":")
	}
	if c.Kind == KindSpend {
		cl, chosen := classes.Of(c.Name)
		c.Class, c.ClassChosen = string(cl), chosen
	}
	c.Locked = protectedWhy(c.Name)
}

var component = regexp.MustCompile(`^[A-Z0-9][A-Za-z0-9-]*$`)

// fullName builds the account name for a category called text under parent (a category's name,
// or "" for a top-level one of kind).
func fullName(ctx context.Context, q db.Q, hh int64, kind, parent, text string) (string, error) {
	r, ok := roots[kind]
	if !ok {
		return "", invalid("kind must be spend, income or invest")
	}
	leaf := categorize.Component(text)
	if leaf == "" || !component.MatchString(leaf) || len(leaf) > 40 {
		return "", invalid("give the category a name of letters and numbers (up to 40)")
	}
	if parent == "" {
		return r.prefix + ":" + leaf, nil
	}
	if !strings.HasPrefix(parent, r.prefix+":") {
		return "", invalid("%s is not a %s category", categorize.Label(parent), kind)
	}
	// A parent is a category or a group of them ("Expenses:Home" exists only as the start of
	// Expenses:Home:Rent and the rest).
	var ok2 bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE `+listable+` AND (name = $2 OR name LIKE $2 || ':%'))`,
		hh, parent).Scan(&ok2); err != nil {
		return "", err
	}
	if !ok2 {
		return "", invalid("there is no category %s to put it under", categorize.Label(parent))
	}
	if strings.Count(parent, ":") >= 3 {
		return "", invalid("categories go at most three deep")
	}
	return parent + ":" + leaf, nil
}

func get(ctx context.Context, q db.Q, hh, id int64) (Category, error) {
	var c Category
	err := q.QueryRow(ctx, `SELECT id, name, closed_on IS NOT NULL FROM account WHERE `+listable+` AND id = $2`, hh, id).
		Scan(&c.ID, &c.Name, &c.Hidden)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !categorize.Pickable(c.Name)) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	fill(&c, nil)
	return c, nil
}

func reload(ctx context.Context, q db.Q, hh, id int64) (Category, error) {
	c, err := get(ctx, q, hh, id)
	if err != nil {
		return c, err
	}
	classes, err := spending.LoadClasses(ctx, q, hh)
	if err != nil {
		return c, err
	}
	fill(&c, classes)
	return c, nil
}

// Add makes a new category for the whole family (or shows a hidden one again when it already
// exists). class, for a spend, sets whether analytics counts it as a spend or an obligation ("" is
// the default for its name). q must be the system role.
func Add(ctx context.Context, q db.Q, hh, member int64, kind, parent, text, class string) (Category, error) {
	name, err := fullName(ctx, q, hh, kind, parent, text)
	if err != nil {
		return Category{}, err
	}
	// A name the family renamed or merged away before is free again once someone asks for it.
	if _, err := q.Exec(ctx, `DELETE FROM category_alias WHERE household_id = $1 AND old_name = $2`, hh, name); err != nil {
		return Category{}, err
	}
	var exists, merged bool
	if err := q.QueryRow(ctx, `SELECT true, merged_into_id IS NOT NULL FROM account WHERE household_id = $1 AND name = $2`, hh, name).
		Scan(&exists, &merged); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Category{}, err
	}
	if merged {
		return Category{}, invalid("%s was merged into another category; pick that one or choose a new name", categorize.Label(name))
	}
	id, err := ledger.EnsureAccount(ctx, q, hh, name, roots[kind].kind, nil)
	if err != nil {
		return Category{}, err
	}
	if _, err := q.Exec(ctx, `UPDATE account SET closed_on = NULL WHERE id = $1`, id); err != nil {
		return Category{}, err
	}
	if kind == KindSpend && class != "" {
		if err := spending.SetClass(ctx, q, hh, member, name, spending.Class(class)); err != nil {
			return Category{}, invalid("class must be spend or obligation")
		}
	}
	return reload(ctx, q, hh, id)
}

// subtree: the household's accounts at name or under it (any owner), id → name.
func subtree(ctx context.Context, q db.Q, hh int64, name string) (map[int64]string, error) {
	rows, err := q.Query(ctx, `SELECT id, name FROM account WHERE household_id = $1 AND (name = $2 OR name LIKE $2 || ':%')`, hh, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// Rename gives a category a new name and/or parent ("" parent: top level), its sub-categories with
// it. Every payment filed under them follows; the old names stay as aliases. Classes chosen for
// the old names move to the new ones, and a category whose default class would change by the new
// name keeps the class it had. q must be the system role.
func Rename(ctx context.Context, q db.Q, hh, member, id int64, parent, text string) (Category, error) {
	c, err := get(ctx, q, hh, id)
	if err != nil {
		return c, err
	}
	if err := renameTree(ctx, q, hh, member, c, parent, text); err != nil {
		return c, err
	}
	return reload(ctx, q, hh, id)
}

// Group is a group of categories that is no category itself ("Expenses:Food" over Groceries,
// Dining and Delivery), as the manager screen shows it.
type Group struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Leaf   string `json:"leaf"`
	Kind   string `json:"kind"`
	Parent string `json:"parent,omitempty"`
	Hidden bool   `json:"hidden"` // every category in it is hidden
	Locked string `json:"locked,omitempty"`
}

// Groups are the household's groups (prefixes of its categories that are not categories).
func Groups(list []Category) []Group {
	is := map[string]bool{}
	for _, c := range list {
		is[c.Name] = true
	}
	seen := map[string]*Group{}
	var names []string
	for _, c := range list {
		base := roots[c.Kind].prefix
		for p := c.Parent; p != "" && p != base && strings.HasPrefix(p, base+":"); {
			if !is[p] {
				g, ok := seen[p]
				if !ok {
					x := Category{Name: p}
					fill(&x, nil)
					g = &Group{Name: p, Label: x.Label, Leaf: x.Leaf, Kind: c.Kind, Parent: x.Parent, Hidden: true, Locked: x.Locked}
					seen[p] = g
					names = append(names, p)
				}
				g.Hidden = g.Hidden && c.Hidden
			}
			i := strings.LastIndex(p, ":")
			p = p[:i]
		}
	}
	sort.Strings(names)
	out := []Group{}
	for _, n := range names {
		out = append(out, *seen[n])
	}
	return out
}

func getGroup(ctx context.Context, q db.Q, hh int64, name string) (Category, error) {
	c := Category{Name: name}
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM account WHERE `+listable+` AND name LIKE $2 || ':%'`, hh, name).Scan(&n); err != nil {
		return c, err
	}
	if n == 0 || KindOf(name) == "" || strings.Count(name, ":") < 1 || (KindOf(name) == KindInvest && strings.Count(name, ":") < 2) {
		return c, ErrNotFound
	}
	fill(&c, nil)
	return c, nil
}

// RenameGroup renames a group ("Food" to "Eating") or moves it under another parent, every
// category in it with it, as Rename does for one.
func RenameGroup(ctx context.Context, q db.Q, hh, member int64, group, parent, text string) (Group, error) {
	c, err := getGroup(ctx, q, hh, group)
	if err != nil {
		return Group{}, err
	}
	name, err := fullName(ctx, q, hh, c.Kind, parent, text)
	if err != nil {
		return Group{}, err
	}
	if err := renameTree(ctx, q, hh, member, c, parent, text); err != nil {
		return Group{}, err
	}
	x := Category{Name: name}
	fill(&x, nil)
	return Group{Name: name, Label: x.Label, Leaf: x.Leaf, Kind: x.Kind, Parent: x.Parent}, nil
}

// SetGroupHidden hides or shows every category in a group.
func SetGroupHidden(ctx context.Context, q db.Q, hh int64, group string, hidden bool, now time.Time) error {
	c, err := getGroup(ctx, q, hh, group)
	if err != nil {
		return err
	}
	return hideTree(ctx, q, hh, c.Name, hidden, now)
}

func renameTree(ctx context.Context, q db.Q, hh, member int64, c Category, parent, text string) error {
	if c.Locked != "" {
		return invalid("%s can't be renamed or moved: %s. You can hide it", c.Label, c.Locked)
	}
	name, err := fullName(ctx, q, hh, c.Kind, parent, text)
	if err != nil {
		return err
	}
	if name == c.Name {
		return nil
	}
	if strings.HasPrefix(name, c.Name+":") {
		return invalid("a category can't go under itself")
	}
	if protectedWhy(name) != "" {
		return invalid("%s is a name the app uses for something else; choose another", categorize.Label(name))
	}
	tree, err := subtree(ctx, q, hh, c.Name)
	if err != nil {
		return err
	}
	classes, err := spending.LoadClasses(ctx, q, hh)
	if err != nil {
		return err
	}
	for aid, old := range tree {
		to := name + strings.TrimPrefix(old, c.Name)
		var taken bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE household_id = $1 AND name = $2 AND id <> $3)`, hh, to, aid).
			Scan(&taken); err != nil {
			return err
		}
		if taken {
			return invalid("there is already a category %s; merge into it instead", categorize.Label(to))
		}
	}
	// Longest names first is not needed (each row is renamed once by id), but a stable order keeps
	// the statements predictable.
	ids := make([]int64, 0, len(tree))
	for aid := range tree {
		ids = append(ids, aid)
	}
	sort.Slice(ids, func(i, j int) bool { return tree[ids[i]] < tree[ids[j]] })
	for _, aid := range ids {
		old := tree[aid]
		to := name + strings.TrimPrefix(old, c.Name)
		if c.Kind == KindSpend {
			if _, chosen := classes[old]; !chosen {
				if was, now := spending.DefaultClass(old), spending.DefaultClass(to); was != now {
					if _, err := q.Exec(ctx, `INSERT INTO spend_class (household_id, category, class, set_by_member_id)
						VALUES ($1, $2, $3, $4) ON CONFLICT (household_id, category) DO NOTHING`, hh, old, string(was), member); err != nil {
						return err
					}
				}
			}
		}
		if _, err := q.Exec(ctx, `UPDATE account SET name = $2 WHERE id = $1`, aid, to); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM category_alias WHERE household_id = $1 AND old_name = $2`, hh, to); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO category_alias (household_id, old_name, account_id, member_id) VALUES ($1, $2, $3, $4)
			ON CONFLICT (household_id, old_name) DO UPDATE SET account_id = EXCLUDED.account_id, member_id = EXCLUDED.member_id, created_at = now()`,
			hh, old, aid, member); err != nil {
			return err
		}
	}
	// The family's choices and quiet periods follow the names.
	for _, t := range []struct{ table, col string }{{"spend_class", "category"}, {"spend_quiet", "grp"}} {
		if _, err := q.Exec(ctx, `UPDATE `+t.table+` SET `+t.col+` = $3 || substr(`+t.col+`, length($2) + 1)
			WHERE household_id = $1 AND (`+t.col+` = $2 OR `+t.col+` LIKE $2 || ':%')`, hh, c.Name, name); err != nil {
			return err
		}
	}
	return nil
}

// SetHidden hides a category (and those under it) from every picker and guess, or shows it again.
// Payments filed under it keep it. q must be the system role.
func SetHidden(ctx context.Context, q db.Q, hh, id int64, hidden bool, now time.Time) (Category, error) {
	c, err := get(ctx, q, hh, id)
	if err != nil {
		return c, err
	}
	if err := hideTree(ctx, q, hh, c.Name, hidden, now); err != nil {
		return c, err
	}
	return reload(ctx, q, hh, id)
}

func hideTree(ctx context.Context, q db.Q, hh int64, name string, hidden bool, now time.Time) error {
	var closed any
	if hidden {
		closed = now.Format("2006-01-02")
	}
	_, err := q.Exec(ctx, `UPDATE account SET closed_on = $3::date WHERE household_id = $1 AND merged_into_id IS NULL
		AND owner_member_id IS NULL AND (name = $2 OR name LIKE $2 || ':%')`, hh, name, closed)
	return err
}

// MergeResult is what a merge did.
type MergeResult struct {
	Into  Category `json:"into"`
	Moved int      `json:"payments_moved"`
}

// Merge moves everything filed under category from into category into, for the whole family, and
// closes from: each payment's money moves on its own date and raw event, proposals, merchant memory,
// budgets, Splitwise links and System 1's edges follow, and from's name becomes an alias of into.
// A category with sub-categories is merged only once they are moved or merged. q must be the
// system role.
func Merge(ctx context.Context, q db.Q, hh, member, from, into int64, now time.Time) (MergeResult, error) {
	var res MergeResult
	if from == into {
		return res, invalid("pick a different category to merge into")
	}
	f, err := get(ctx, q, hh, from)
	if err != nil {
		return res, err
	}
	t, err := get(ctx, q, hh, into)
	if err != nil {
		return res, err
	}
	if f.Locked != "" {
		return res, invalid("%s can't be merged away: %s. You can hide it", f.Label, f.Locked)
	}
	if f.Kind != t.Kind {
		return res, invalid("%s and %s are different kinds of category", f.Label, t.Label)
	}
	tree, err := subtree(ctx, q, hh, f.Name)
	if err != nil {
		return res, err
	}
	if len(tree) > 1 {
		return res, invalid("%s has categories under it; move or merge those first", f.Label)
	}
	if strings.HasPrefix(t.Name, f.Name+":") {
		return res, invalid("a category can't be merged into one under it")
	}
	// The money: one move per payment (its raw event, else its entry), dated on the payment's day.
	rows, err := q.Query(ctx, `SELECT e.raw_event_id, min(e.id), min(e.entry_date), min(e.narration), sum(p.amount_paise)::bigint
		FROM posting p JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.account_id = $1
		GROUP BY e.raw_event_id, CASE WHEN e.raw_event_id IS NULL THEN e.id END
		HAVING sum(p.amount_paise) <> 0 ORDER BY min(e.entry_date), min(e.id)`, from)
	if err != nil {
		return res, err
	}
	type move struct {
		raw   *int64
		date  time.Time
		narr  string
		paise int64
	}
	var moves []move
	var m move
	var eid int64
	if _, err := pgx.ForEachRow(rows, []any{&m.raw, &eid, &m.date, &m.narr, &m.paise}, func() error {
		x := m
		if m.raw != nil {
			r := *m.raw
			x.raw = &r
		}
		moves = append(moves, x)
		return nil
	}); err != nil {
		return res, err
	}
	for _, mv := range moves {
		narr := "Categorised: " + mv.narr
		if len(narr) > 300 {
			narr = narr[:300]
		}
		if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: mv.date, RawEventID: mv.raw, CreatedBy: "user",
			Narration: narr, Postings: []ledger.Posting{{AccountID: from, Paise: -mv.paise}, {AccountID: into, Paise: mv.paise}}}); err != nil {
			return res, fmt.Errorf("move: %w", err)
		}
	}
	res.Moved = len(moves)
	// Everything that names the category.
	for _, sql := range []string{
		`UPDATE txn_proposal SET category_account_id = $3 WHERE household_id = $1 AND category_account_id = $2`,
		`UPDATE txn_proposal SET suggested_account_id = $3 WHERE household_id = $1 AND suggested_account_id = $2`,
		`UPDATE merchant_memory SET account_id = $3 WHERE household_id = $1 AND account_id = $2`,
		`UPDATE context SET category_account_ids = array_replace(category_account_ids, $2, $3)
			WHERE household_id = $1 AND $2 = ANY(category_account_ids)`,
		`UPDATE splitwise_link SET category_account_id = $3 WHERE household_id = $1 AND category_account_id = $2`,
		`UPDATE category_alias SET account_id = $3 WHERE household_id = $1 AND account_id = $2`,
	} {
		if _, err := q.Exec(ctx, sql, hh, from, into); err != nil {
			return res, err
		}
	}
	// Budgets naming both keep it once.
	if _, err := q.Exec(ctx, `UPDATE context SET category_account_ids = ARRAY(SELECT DISTINCT x FROM unnest(category_account_ids) x)
		WHERE household_id = $1 AND $2 = ANY(category_account_ids)`, hh, into); err != nil {
		return res, err
	}
	// System 1's edges that still point at it (agent notes; filed payments moved with the proposals).
	if _, err := q.Exec(ctx, `INSERT INTO assoc AS a (household_id, src_type, src_id, rel, dst_type, dst_id, n, weight, last_at)
		SELECT household_id, src_type, src_id, rel, dst_type, $3::text, n, weight, last_at FROM assoc
		WHERE household_id = $1 AND dst_type = 'category' AND dst_id = $2::text
		ON CONFLICT (household_id, src_type, src_id, rel, dst_type, dst_id) DO UPDATE SET n = a.n + EXCLUDED.n,
		  weight = a.weight + EXCLUDED.weight, last_at = GREATEST(a.last_at, EXCLUDED.last_at)`, hh, fmt.Sprint(from), fmt.Sprint(into)); err != nil {
		return res, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM assoc WHERE household_id = $1 AND dst_type = 'category' AND dst_id = $2::text`, hh, fmt.Sprint(from)); err != nil {
		return res, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM spend_class WHERE household_id = $1 AND category = $2`, hh, f.Name); err != nil {
		return res, err
	}
	if _, err := q.Exec(ctx, `UPDATE account SET closed_on = $3::date, merged_into_id = $2 WHERE id = $1`,
		from, into, now.Format("2006-01-02")); err != nil {
		return res, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO category_alias (household_id, old_name, account_id, member_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT (household_id, old_name) DO UPDATE SET account_id = EXCLUDED.account_id, member_id = EXCLUDED.member_id, created_at = now()`,
		hh, f.Name, into, member); err != nil {
		return res, err
	}
	res.Into, err = reload(ctx, q, hh, into)
	return res, err
}
