// Package contexts keeps contexts (spec, Context model): any budgeted context, such as a trip, an
// event (a wedding, a party), a club activity, a project or renovation, or anything else, with a date
// range, places, people, a linked Splitwise group, vendor or payee terms, linked categories, a budget
// and a reimbursable flag. A context is proposed from a booking, a new Splitwise group or spending
// clustered in another city (or created by hand or by dictation), becomes active only when a member
// confirms it, and then has the debits in its window tagged (txn_context) when a signal says they
// belong to it (Decide); when a weaker one does, the member is asked.
//
// Tags are the agent's context lane: they can be undone, and a member's own tag or "not part of
// this" is never changed by the agent.
package contexts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound  = errors.New("context not found")
	ErrForbidden = errors.New("only the context's members or the admin may change it")
	ErrInvalid   = errors.New("invalid context")
	ErrConflict  = errors.New("context is not in a state that allows this")
)

// Inbox kinds this package opens.
const (
	KindProposed = "context_proposed"
	KindQuestion = "context_question"
	KindBudget   = "context_budget"
)

// OpenWindowDays bounds the tagging window of a context without an end date.
const OpenWindowDays = 30

// ReimburseDays is how long a reimbursement is given after the context closes.
const ReimburseDays = 30

// Context is one context as the API shows it.
type Context struct {
	ID               int64    `json:"id"`
	Kind             string   `json:"kind"`
	Name             string   `json:"name"`
	StartsOn         *string  `json:"starts_on"`
	EndsOn           *string  `json:"ends_on"`
	Status           string   `json:"status"`
	BudgetPaise      *int64   `json:"budget_paise"`
	Reimbursable     bool     `json:"reimbursable"`
	ReimbursedBy     *string  `json:"reimbursed_by"`
	ProposedFrom     *string  `json:"proposed_from"`
	SplitwiseGroupID *int64   `json:"splitwise_group_id"`
	CreatedBy        *int64   `json:"created_by_member_id"`
	MemberIDs        []int64  `json:"member_ids"`
	Places           []string `json:"places"`
	MatchTerms       []string `json:"match_terms"`
	CategoryIDs      []int64  `json:"category_account_ids"`
	LearnedTerms     []string `json:"learned_terms"` // payee words and merchant keys learned from the members' own tags
	// Spending the caller can see.
	SpentPaise int64  `json:"spent_paise"`
	PctSpent   *int64 `json:"pct_spent"`
	DaysLeft   *int   `json:"days_left"`
	Summary    string `json:"summary"`
	Entries    []Tag  `json:"entries,omitempty"`
}

// Tag is one entry tagged to a context.
type Tag struct {
	EntryID     int64  `json:"entry_id"`
	Date        string `json:"date"`
	Narration   string `json:"narration"`
	AmountPaise int64  `json:"amount_paise"`
	SetBy       string `json:"set_by"`
}

// Today is the calendar date in India.
func Today(now time.Time) time.Time {
	l := now.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// asMember makes can_see_entry answer for this member in the current transaction. Under the
// member's own row-level security it changes nothing; on the system pool it lets one query honour
// what the member may see.
func asMember(ctx context.Context, q db.Q, hh, member int64) error {
	_, err := q.Exec(ctx, `SELECT set_config('app.household_id', $1, true), set_config('app.member_id', $2, true)`,
		fmt.Sprint(hh), fmt.Sprint(member))
	return err
}

// spentSQL: tagged entries' amounts (the money that moved) visible to the member set by asMember.
const spentSQL = `SELECT COALESCE(SUM(amt), 0)::bigint FROM (
	SELECT (SELECT SUM(p.amount_paise) FROM posting p WHERE p.entry_id = tc.entry_id AND p.amount_paise > 0) AS amt
	FROM txn_context tc
	WHERE tc.context_id = $1 AND can_see_entry(tc.entry_id)
	  AND NOT EXISTS (SELECT 1 FROM journal_entry r WHERE r.reverses_id = tc.entry_id)) t`

// Summary is the one-line burn: "70% spent, 3 days left", or "₹14,000 spent, 3 days left" without a
// budget.
func Summary(spent int64, budget *int64, daysLeft *int) string {
	s := splitwise.Rupees(spent) + " spent"
	if budget != nil && *budget > 0 {
		s = fmt.Sprintf("%d%% spent", spent*100 / *budget)
	}
	if daysLeft != nil {
		switch d := *daysLeft; {
		case d < 0:
			s += ", ended"
		case d == 0:
			s += ", last day"
		case d == 1:
			s += ", 1 day left"
		default:
			s += fmt.Sprintf(", %d days left", d)
		}
	}
	return s
}

// Get returns one context of the household with the spending the member can see and the entries
// tagged to it.
func Get(ctx context.Context, q db.Q, hh, member, id int64, today time.Time) (Context, error) {
	if err := asMember(ctx, q, hh, member); err != nil {
		return Context{}, err
	}
	cs, err := list(ctx, q, hh, `AND c.id = $2`, id)
	if err != nil {
		return Context{}, err
	}
	if len(cs) == 0 {
		return Context{}, ErrNotFound
	}
	c := cs[0]
	if err := fill(ctx, q, &c, today); err != nil {
		return c, err
	}
	rows, err := q.Query(ctx, `SELECT e.id, to_char(e.entry_date, 'YYYY-MM-DD'), e.narration,
		COALESCE((SELECT SUM(p.amount_paise) FROM posting p WHERE p.entry_id = e.id AND p.amount_paise > 0), 0)::bigint, tc.set_by
		FROM txn_context tc JOIN journal_entry e ON e.id = tc.entry_id
		WHERE tc.context_id = $1 AND can_see_entry(e.id) ORDER BY e.entry_date, e.id LIMIT 1000`, id)
	if err != nil {
		return c, err
	}
	c.Entries, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Tag])
	if c.Entries == nil {
		c.Entries = []Tag{}
	}
	return c, err
}

// List returns the household's contexts (optionally of one status), newest first, with the spending
// the member can see.
func List(ctx context.Context, q db.Q, hh, member int64, status string, today time.Time) ([]Context, error) {
	if err := asMember(ctx, q, hh, member); err != nil {
		return nil, err
	}
	where, args := "", []any{}
	if status != "" {
		where, args = `AND c.status = $2`, []any{status}
	}
	cs, err := list(ctx, q, hh, where, args...)
	if err != nil {
		return nil, err
	}
	for i := range cs {
		if err := fill(ctx, q, &cs[i], today); err != nil {
			return nil, err
		}
	}
	return cs, nil
}

func list(ctx context.Context, q db.Q, hh int64, where string, args ...any) ([]Context, error) {
	rows, err := q.Query(ctx, `SELECT c.id, c.kind, c.name, to_char(c.starts_on, 'YYYY-MM-DD'), to_char(c.ends_on, 'YYYY-MM-DD'),
		c.status, c.budget_paise, c.reimbursable, c.reimbursed_by, c.proposed_from, c.splitwise_group_id, c.created_by_member_id,
		COALESCE((SELECT array_agg(m.member_id ORDER BY m.member_id) FROM context_member m WHERE m.context_id = c.id AND m.member_id IS NOT NULL), '{}'),
		COALESCE((SELECT array_agg(coalesce(p.city, p.label) ORDER BY p.id) FROM context_place cp JOIN place p ON p.id = cp.place_id
		          WHERE cp.context_id = c.id AND coalesce(p.city, p.label) IS NOT NULL), '{}'),
		c.match_terms, c.category_account_ids
		FROM context c WHERE c.household_id = $1 `+where+` ORDER BY c.starts_on DESC NULLS LAST, c.id DESC LIMIT 200`,
		append([]any{hh}, args...)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Context, error) {
		var c Context
		err := r.Scan(&c.ID, &c.Kind, &c.Name, &c.StartsOn, &c.EndsOn, &c.Status, &c.BudgetPaise, &c.Reimbursable,
			&c.ReimbursedBy, &c.ProposedFrom, &c.SplitwiseGroupID, &c.CreatedBy, &c.MemberIDs, &c.Places,
			&c.MatchTerms, &c.CategoryIDs)
		return c, err
	})
}

func fill(ctx context.Context, q db.Q, c *Context, today time.Time) error {
	if err := q.QueryRow(ctx, spentSQL, c.ID).Scan(&c.SpentPaise); err != nil {
		return err
	}
	if c.BudgetPaise != nil && *c.BudgetPaise > 0 {
		p := c.SpentPaise * 100 / *c.BudgetPaise
		c.PctSpent = &p
	}
	if c.EndsOn != nil && c.Status == "active" {
		end, _ := time.Parse("2006-01-02", *c.EndsOn)
		d := int(end.Sub(today).Hours() / 24)
		c.DaysLeft = &d
	}
	c.Summary = Summary(c.SpentPaise, c.BudgetPaise, c.DaysLeft)
	l, err := Learn(ctx, q, c.ID)
	if err != nil {
		return err
	}
	c.LearnedTerms = append(append([]string{}, l.Words...), l.MerchantKeys...)
	return nil
}

// New is a context to create.
type New struct {
	Kind             string
	Name             string
	StartsOn, EndsOn *time.Time
	BudgetPaise      *int64
	Reimbursable     bool
	ReimbursedBy     string
	ProposedFrom     string // booking | splitwise_group | location | dictation | manual | calendar
	SplitwiseGroupID *int64
	MemberIDs        []int64
	Places           []string // city names
	MatchTerms       []string // vendor or payee words
	CategoryIDs      []int64  // linked category accounts
	Status           string   // proposed (default) | active
	ProposalKey      string   // proposals: the same key is never proposed twice
	CreatedBy        *int64
}

func dayArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format("2006-01-02")
}

// Create stores a context. A proposal (status proposed) asks each member in their inbox; a key
// already used returns id 0 and false. q must be the owner role.
func Create(ctx context.Context, q db.Q, hh int64, n New) (int64, bool, error) {
	if n.Kind == "" {
		n.Kind = "other"
	}
	if n.Status == "" {
		n.Status = "proposed"
	}
	if strings.TrimSpace(n.Name) == "" || len(n.Name) > 120 {
		return 0, false, fmt.Errorf("%w: name is required (at most 120 characters)", ErrInvalid)
	}
	if err := checkKind(n.Kind); err != nil {
		return 0, false, err
	}
	terms, err := cleanTerms(n.MatchTerms)
	if err != nil {
		return 0, false, err
	}
	cats, err := checkCategories(ctx, q, hh, n.CategoryIDs)
	if err != nil {
		return 0, false, err
	}
	if n.StartsOn != nil && n.EndsOn != nil && n.EndsOn.Before(*n.StartsOn) {
		return 0, false, fmt.Errorf("%w: ends_on is before starts_on", ErrInvalid)
	}
	if n.BudgetPaise != nil && *n.BudgetPaise < 0 {
		return 0, false, fmt.Errorf("%w: budget_paise must not be negative", ErrInvalid)
	}
	if len(n.MemberIDs) == 0 {
		return 0, false, fmt.Errorf("%w: a context needs at least one member", ErrInvalid)
	}
	if err := checkMembers(ctx, q, hh, n.MemberIDs); err != nil {
		return 0, false, err
	}
	var key, by *string
	if n.ProposalKey != "" {
		key = &n.ProposalKey
	}
	if n.ReimbursedBy != "" {
		by = &n.ReimbursedBy
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO context (household_id, kind, name, starts_on, ends_on, status, splitwise_group_id,
		budget_paise, reimbursable, reimbursed_by, proposed_from, created_by_member_id, proposal_key, match_terms, category_account_ids)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (household_id, proposal_key) WHERE proposal_key IS NOT NULL DO NOTHING RETURNING id`,
		hh, n.Kind, strings.TrimSpace(n.Name), dayArg(n.StartsOn), dayArg(n.EndsOn), n.Status, n.SplitwiseGroupID,
		n.BudgetPaise, n.Reimbursable, by, n.ProposedFrom, n.CreatedBy, key, terms, cats).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if err := setMembers(ctx, q, id, n.MemberIDs); err != nil {
		return 0, false, err
	}
	if err := addPlaces(ctx, q, hh, id, n.Places); err != nil {
		return 0, false, err
	}
	if n.Status == "proposed" {
		if err := askConfirm(ctx, q, hh, id); err != nil {
			return 0, false, err
		}
	}
	return id, true, nil
}

// Kinds a context may be.
var Kinds = []string{"trip", "event", "wedding", "project", "renovation", "club", "other"}

func checkKind(k string) error {
	for _, x := range Kinds {
		if k == x {
			return nil
		}
	}
	return fmt.Errorf("%w: kind must be trip, event, wedding, project, renovation, club or other", ErrInvalid)
}

// Limits on a context's match terms (and linked categories).
const (
	MaxTerms   = 20
	MinTermLen = 2
	MaxTermLen = 40
)

// cleanTerms trims the terms, drops repeats (ignoring case) and checks the limits.
func cleanTerms(terms []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, t := range terms {
		t = strings.Join(strings.Fields(t), " ")
		if n := utf8.RuneCountInString(t); n < MinTermLen || n > MaxTermLen {
			return nil, fmt.Errorf("%w: match_terms must be %d to %d characters each", ErrInvalid, MinTermLen, MaxTermLen)
		}
		if k := strings.ToLower(t); !seen[k] {
			seen[k] = true
			out = append(out, t)
		}
	}
	if len(out) > MaxTerms {
		return nil, fmt.Errorf("%w: at most %d match_terms", ErrInvalid, MaxTerms)
	}
	return out, nil
}

// checkCategories checks every id is a category of the household: an Expenses: or Income: account
// (as capture names categories) that is not a registered bank, card or wallet account.
func checkCategories(ctx context.Context, q db.Q, hh int64, ids []int64) ([]int64, error) {
	out := []int64{}
	seen := map[int64]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	if len(out) > MaxTerms {
		return nil, fmt.Errorf("%w: at most %d category_account_ids", ErrInvalid, MaxTerms)
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM account a WHERE a.id = ANY($1) AND a.household_id = $2
		AND a.kind IN ('expense','income') AND NOT EXISTS (SELECT 1 FROM account_registry r WHERE r.account_id = a.id)`,
		out, hh).Scan(&n); err != nil {
		return nil, err
	}
	if n != len(out) {
		return nil, fmt.Errorf("%w: category_account_ids must be categories of the household", ErrInvalid)
	}
	return out, nil
}

func checkMembers(ctx context.Context, q db.Q, hh int64, ids []int64) error {
	var n int
	if err := q.QueryRow(ctx, `SELECT count(DISTINCT id) FROM member WHERE household_id = $1 AND id = ANY($2)`, hh, ids).Scan(&n); err != nil {
		return err
	}
	distinct := map[int64]bool{}
	for _, id := range ids {
		distinct[id] = true
	}
	if n != len(distinct) {
		return fmt.Errorf("%w: member_ids must be members of the household", ErrInvalid)
	}
	return nil
}

func setMembers(ctx context.Context, q db.Q, id int64, members []int64) error {
	if _, err := q.Exec(ctx, `DELETE FROM context_member WHERE context_id = $1 AND member_id IS NOT NULL AND NOT (member_id = ANY($2))`,
		id, members); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO context_member (context_id, member_id) SELECT $1, m FROM unnest($2::bigint[]) m
		ON CONFLICT (context_id, member_id) WHERE member_id IS NOT NULL DO NOTHING`, id, members)
	return err
}

// PlaceFor returns the household's place for a city, creating a label-only one (no coordinates).
func PlaceFor(ctx context.Context, q db.Q, hh int64, city string) (int64, error) {
	city = strings.TrimSpace(city)
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM place WHERE household_id = $1 AND lower(city) = lower($2) ORDER BY id LIMIT 1`, hh, city).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `INSERT INTO place (household_id, label, city) VALUES ($1, $2, $2) RETURNING id`, hh, city).Scan(&id)
	}
	return id, err
}

func addPlaces(ctx context.Context, q db.Q, hh, id int64, cities []string) error {
	for _, c := range cities {
		if strings.TrimSpace(c) == "" {
			continue
		}
		if len(c) > 80 {
			return fmt.Errorf("%w: place names are at most 80 characters", ErrInvalid)
		}
		pid, err := PlaceFor(ctx, q, hh, c)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO context_place (context_id, place_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id, pid); err != nil {
			return err
		}
	}
	return nil
}

func span(starts, ends *string) string {
	f := func(s string) string { t, _ := time.Parse("2006-01-02", s); return t.Format("2 Jan") }
	switch {
	case starts == nil:
		return ""
	case ends == nil:
		return " from " + f(*starts)
	case *starts == *ends:
		return " on " + f(*starts)
	}
	return " " + f(*starts) + "–" + f(*ends)
}

// askConfirm opens a "confirm this context?" item for each member of a proposal.
func askConfirm(ctx context.Context, q db.Q, hh, id int64) error {
	cs, err := list(ctx, q, hh, `AND c.id = $2`, id)
	if err != nil || len(cs) == 0 {
		return err
	}
	c := cs[0]
	for _, m := range c.MemberIDs {
		m := m
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: KindProposed,
			DedupeKey: fmt.Sprintf("context_proposed:%d:%d", id, m),
			Title:     fmt.Sprintf("%s%s? Confirm it to tag its spending", c.Name, span(c.StartsOn, c.EndsOn)),
			Payload: map[string]any{"context_id": id, "name": c.Name, "kind": c.Kind, "starts_on": c.StartsOn,
				"ends_on": c.EndsOn, "places": c.Places, "proposed_from": c.ProposedFrom}}); err != nil {
			return err
		}
	}
	return nil
}

func resolveItems(ctx context.Context, q db.Q, hh, id int64, kinds ...string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND kind = ANY($2) AND payload->>'context_id' = $3`,
		hh, kinds, fmt.Sprint(id))
	return err
}

// load reads the context's status and checks the member may change it: a member of it, or the
// household admin.
func load(ctx context.Context, q db.Q, hh, member, id int64) (string, error) {
	var status string
	var allowed bool
	err := q.QueryRow(ctx, `SELECT c.status,
		EXISTS (SELECT 1 FROM context_member m WHERE m.context_id = c.id AND m.member_id = $3)
		OR EXISTS (SELECT 1 FROM member a WHERE a.id = $3 AND a.household_id = c.household_id AND a.role = 'admin')
		FROM context c WHERE c.id = $2 AND c.household_id = $1 FOR UPDATE OF c`, hh, id, member).Scan(&status, &allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !allowed {
		return status, ErrForbidden
	}
	return status, nil
}

// Confirm makes a proposed context active and tags its window at once.
func Confirm(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) error {
	status, err := load(ctx, q, hh, member, id)
	if err != nil {
		return err
	}
	if status != "proposed" {
		return fmt.Errorf("%w: it is %s", ErrConflict, status)
	}
	if _, err := q.Exec(ctx, `UPDATE context SET status = 'active' WHERE id = $1`, id); err != nil {
		return err
	}
	if err := resolveItems(ctx, q, hh, id, KindProposed); err != nil {
		return err
	}
	_, err = TagContext(ctx, q, hh, id, Today(now))
	return err
}

// Reject turns a proposal down. Its bookings stay linked to it, so they are not proposed again.
func Reject(ctx context.Context, q db.Q, hh, member, id int64) error {
	status, err := load(ctx, q, hh, member, id)
	if err != nil {
		return err
	}
	if status != "proposed" {
		return fmt.Errorf("%w: it is %s", ErrConflict, status)
	}
	if _, err := q.Exec(ctx, `UPDATE context SET status = 'rejected' WHERE id = $1`, id); err != nil {
		return err
	}
	return resolveItems(ctx, q, hh, id, KindProposed)
}

// Close ends an active context. A reimbursable one opens a reimbursement obligation for everything
// tagged to it, expected from whoever reimburses.
func Close(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) (*int64, error) {
	status, err := load(ctx, q, hh, member, id)
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, fmt.Errorf("%w: it is %s", ErrConflict, status)
	}
	if _, err := q.Exec(ctx, `UPDATE context SET status = 'closed', ends_on = COALESCE(ends_on, GREATEST(starts_on, $2::date))
		WHERE id = $1`, id, Today(now).Format("2006-01-02")); err != nil {
		return nil, err
	}
	if err := resolveItems(ctx, q, hh, id, KindProposed, KindQuestion, KindBudget); err != nil {
		return nil, err
	}
	return reimburse(ctx, q, hh, member, id, now)
}

func reimburse(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) (*int64, error) {
	var (
		name  string
		reimb bool
		by    *string
	)
	if err := q.QueryRow(ctx, `SELECT name, reimbursable, reimbursed_by FROM context WHERE id = $1`, id).Scan(&name, &reimb, &by); err != nil {
		return nil, err
	}
	if !reimb {
		return nil, nil
	}
	// Everything tagged, whoever can see it: the claim is for the whole context.
	var spent int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0)::bigint FROM txn_context tc
		JOIN posting p ON p.entry_id = tc.entry_id AND p.amount_paise > 0
		WHERE tc.context_id = $1 AND NOT EXISTS (SELECT 1 FROM journal_entry r WHERE r.reverses_id = tc.entry_id)`, id).Scan(&spent); err != nil {
		return nil, err
	}
	if spent == 0 {
		return nil, nil
	}
	who := ""
	if by != nil {
		who = *by
	}
	words := []string{}
	for w := range match.Tokens(who) {
		words = append(words, w)
	}
	from := Today(now)
	due := from.AddDate(0, 0, ReimburseDays)
	title := fmt.Sprintf("Reimbursement of %s for %s", splitwise.Rupees(spent), name)
	if who != "" {
		title += " from " + who
	}
	oid, _, err := oblig.Open(ctx, q, oblig.Obligation{HouseholdID: hh, MemberID: &member, Kind: oblig.Reimbursement,
		Title: title, ExpectedPaise: &spent, DueFrom: &from, DueBy: &due, Counterparty: who, ContextID: &id,
		Matcher:  map[string]any{"direction": "credit", "counterparty_words": words, "amount_paise": spent},
		OpenedBy: "system", DedupeKey: fmt.Sprintf("reimb:context:%d", id)})
	if err != nil {
		return nil, err
	}
	return &oid, nil
}

// Patch changes a context; nil fields are left alone. A budget of 0 removes it.
type Patch struct {
	Name         *string   `json:"name"`
	Kind         *string   `json:"kind"`
	MatchTerms   *[]string `json:"match_terms"`
	CategoryIDs  *[]int64  `json:"category_account_ids"`
	StartsOn     *string   `json:"starts_on"`
	EndsOn       *string   `json:"ends_on"`
	BudgetPaise  *int64    `json:"budget_paise"`
	MemberIDs    *[]int64  `json:"member_ids"`
	Places       *[]string `json:"places"`
	Reimbursable *bool     `json:"reimbursable"`
	ReimbursedBy *string   `json:"reimbursed_by"`
}

func parseDay(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, fmt.Errorf("%w: dates are YYYY-MM-DD", ErrInvalid)
	}
	return &t, nil
}

// Update applies a patch. Rejected contexts can't be changed.
func Update(ctx context.Context, q db.Q, hh, member, id int64, p Patch) error {
	status, err := load(ctx, q, hh, member, id)
	if err != nil {
		return err
	}
	if status == "rejected" {
		return fmt.Errorf("%w: it was rejected", ErrConflict)
	}
	if p.Name != nil {
		if n := strings.TrimSpace(*p.Name); n == "" || len(n) > 120 {
			return fmt.Errorf("%w: name is required (at most 120 characters)", ErrInvalid)
		}
		if _, err := q.Exec(ctx, `UPDATE context SET name = $2 WHERE id = $1`, id, strings.TrimSpace(*p.Name)); err != nil {
			return err
		}
	}
	if p.Kind != nil {
		if err := checkKind(*p.Kind); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE context SET kind = $2 WHERE id = $1`, id, *p.Kind); err != nil {
			return err
		}
	}
	if p.MatchTerms != nil {
		terms, err := cleanTerms(*p.MatchTerms)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE context SET match_terms = $2 WHERE id = $1`, id, terms); err != nil {
			return err
		}
	}
	if p.CategoryIDs != nil {
		cats, err := checkCategories(ctx, q, hh, *p.CategoryIDs)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE context SET category_account_ids = $2 WHERE id = $1`, id, cats); err != nil {
			return err
		}
	}
	for col, v := range map[string]*string{"starts_on": p.StartsOn, "ends_on": p.EndsOn} {
		if v == nil {
			continue
		}
		d, err := parseDay(*v)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE context SET `+col+` = $2 WHERE id = $1`, id, dayArg(d)); err != nil {
			return err
		}
	}
	var bad bool
	if err := q.QueryRow(ctx, `SELECT ends_on < starts_on FROM context WHERE id = $1`, id).Scan(&bad); err == nil && bad {
		return fmt.Errorf("%w: ends_on is before starts_on", ErrInvalid)
	}
	if p.BudgetPaise != nil {
		if *p.BudgetPaise < 0 {
			return fmt.Errorf("%w: budget_paise must not be negative", ErrInvalid)
		}
		var b *int64
		if *p.BudgetPaise > 0 {
			b = p.BudgetPaise
		}
		if _, err := q.Exec(ctx, `UPDATE context SET budget_paise = $2 WHERE id = $1`, id, b); err != nil {
			return err
		}
	}
	if p.Reimbursable != nil {
		if _, err := q.Exec(ctx, `UPDATE context SET reimbursable = $2 WHERE id = $1`, id, *p.Reimbursable); err != nil {
			return err
		}
	}
	if p.ReimbursedBy != nil {
		if _, err := q.Exec(ctx, `UPDATE context SET reimbursed_by = NULLIF(trim($2), '') WHERE id = $1`, id, *p.ReimbursedBy); err != nil {
			return err
		}
	}
	if p.MemberIDs != nil {
		if len(*p.MemberIDs) == 0 {
			return fmt.Errorf("%w: a context needs at least one member", ErrInvalid)
		}
		if err := checkMembers(ctx, q, hh, *p.MemberIDs); err != nil {
			return err
		}
		if err := setMembers(ctx, q, id, *p.MemberIDs); err != nil {
			return err
		}
	}
	if p.Places != nil {
		if _, err := q.Exec(ctx, `DELETE FROM context_place WHERE context_id = $1`, id); err != nil {
			return err
		}
		if err := addPlaces(ctx, q, hh, id, *p.Places); err != nil {
			return err
		}
	}
	return nil
}

// visibleEntries returns the ids among entries that are the household's and that member may see.
func visibleEntries(ctx context.Context, q db.Q, hh, member int64, entries []int64) error {
	if len(entries) == 0 || len(entries) > 200 {
		return fmt.Errorf("%w: entry_ids must hold 1 to 200 entries", ErrInvalid)
	}
	if err := asMember(ctx, q, hh, member); err != nil {
		return err
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT count(DISTINCT e.id) FROM journal_entry e WHERE e.id = ANY($1) AND e.household_id = $2
		AND can_see_entry(e.id)`, entries, hh).Scan(&n); err != nil {
		return err
	}
	distinct := map[int64]bool{}
	for _, e := range entries {
		distinct[e] = true
	}
	if n != len(distinct) {
		return fmt.Errorf("%w: entry not found", ErrNotFound)
	}
	return nil
}

// TagEntries is a member's own tagging: the entries belong to this context. It replaces any agent
// tag (or an earlier tag to another context) and forgets an earlier "not part of this".
func TagEntries(ctx context.Context, q db.Q, hh, member, id int64, entries []int64, now time.Time) error {
	status, err := load(ctx, q, hh, member, id)
	if err != nil {
		return err
	}
	if status == "rejected" {
		return fmt.Errorf("%w: it was rejected", ErrConflict)
	}
	if err := visibleEntries(ctx, q, hh, member, entries); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO txn_context (entry_id, context_id, set_by, set_by_member_id, created_at)
		SELECT e, $2, 'user', $3, now() FROM unnest($1::bigint[]) e
		ON CONFLICT (entry_id) DO UPDATE SET context_id = EXCLUDED.context_id, set_by = 'user',
		  set_by_member_id = EXCLUDED.set_by_member_id, created_at = now()`, entries, id, member); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM txn_context_excluded WHERE context_id = $1 AND entry_id = ANY($2)`, id, entries); err != nil {
		return err
	}
	if status == "active" {
		_, err = TagContext(ctx, q, hh, id, Today(now))
	}
	return err
}

// UntagEntries is a member saying the entries are not part of this context: their tag to it goes
// and the agent never tags them to it again.
func UntagEntries(ctx context.Context, q db.Q, hh, member, id int64, entries []int64, now time.Time) error {
	status, err := load(ctx, q, hh, member, id)
	if err != nil {
		return err
	}
	if err := visibleEntries(ctx, q, hh, member, entries); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM txn_context WHERE context_id = $1 AND entry_id = ANY($2)`, id, entries); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO txn_context_excluded (entry_id, context_id, member_id)
		SELECT e, $2, $3 FROM unnest($1::bigint[]) e ON CONFLICT DO NOTHING`, entries, id, member); err != nil {
		return err
	}
	if status == "active" {
		_, err = TagContext(ctx, q, hh, id, Today(now))
	}
	return err
}

// ActiveForCapture reports whether id is an active context of the household, so a phone may attach
// it to a payment.
func ActiveForCapture(ctx context.Context, q db.Q, hh, id int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context WHERE id = $1 AND household_id = $2 AND status = 'active')`,
		id, hh).Scan(&ok)
	return ok, err
}

// TagFromProposal tags a posted entry with the active context its phone named when it was captured.
// The member's phone said so, so the tag is the member's; an existing tag is left alone.
func TagFromProposal(ctx context.Context, q db.Q, proposalID, entryID int64) error {
	_, err := q.Exec(ctx, `INSERT INTO txn_context (entry_id, context_id, set_by, set_by_member_id)
		SELECT $2, p.context_id, 'user', p.member_id FROM txn_proposal p
		JOIN context c ON c.id = p.context_id AND c.household_id = p.household_id AND c.status = 'active'
		WHERE p.id = $1
		ON CONFLICT (entry_id) DO NOTHING`, proposalID, entryID)
	return err
}
