package splitwise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/match"
)

// A payment the member split ("split with Rohan", a group, uneven shares) expects a Splitwise
// expense for it (Kairav, 2026-12-08). Each such payment gets a splitwise_expect row that waits
// for the matcher to pair a Splitwise expense with the payment. When the match comes, the people
// and shares are checked against what the member said. When none comes within ExpectDays, a card
// offers to add it to Splitwise (a draft, created only on the member's tap), to match it to a
// Splitwise expense near it, or to say it isn't split after all.

// ExpectDays is how long a split payment waits for its Splitwise expense before the card asks.
const ExpectDays = match.WindowDays

// ExpectSince bounds how old a split payment may be when it is first picked up: older splits
// (from before this existed, or a backfill) are not asked about.
const ExpectSince = 30 * 24 * time.Hour

// Expect states.
const (
	ExpectWaiting  = "waiting"
	ExpectCreating = "creating"
	ExpectCreated  = "created"
	ExpectMatched  = "matched"
	ExpectNotSplit = "not_split"
	ExpectDropped  = "dropped"
)

// ErrNoExpect: the payment isn't marked split.
var ErrNoExpect = errors.New("this payment isn't marked as split")

// ErrInvalidMatch: the Splitwise expense or the payment can't be matched (gone, already matched,
// someone else's).
var ErrInvalidMatch = errors.New("can't match these")

type ExpectResult struct {
	Picked   int `json:"picked"`
	Matched  int `json:"matched"`
	Differs  int `json:"differs"`
	Asked    int `json:"asked"`
	Dropped  int `json:"dropped"`
	Resolved int `json:"resolved"`
}

// expectRow is one splitwise_expect row.
type expectRow struct {
	ID, Member, Proposal, Entry, Amount int64
	PaidOn                              time.Time
	People                              []string
	GroupID                             *int64
	GroupName                           *string
	Shares                              map[string]int64
	Status                              string
	LinkID, CreatedExpense              *int64
	Differs                             *string
}

const expectCols = `x.id, x.member_id, x.proposal_id, x.entry_id, x.amount_paise, x.paid_on, x.people, x.group_id, x.group_name,
	x.shares, x.status, x.link_id, x.created_expense_id, x.differs`

func scanExpect(row pgx.Row) (expectRow, error) {
	var x expectRow
	var shares []byte
	err := row.Scan(&x.ID, &x.Member, &x.Proposal, &x.Entry, &x.Amount, &x.PaidOn, &x.People, &x.GroupID, &x.GroupName,
		&shares, &x.Status, &x.LinkID, &x.CreatedExpense, &x.Differs)
	if err == nil && len(shares) > 0 && string(shares) != "null" {
		err = json.Unmarshal(shares, &x.Shares)
	}
	return x, err
}

func expectedKey(id int64) string { return fmt.Sprintf("sw-expect:%d", id) }
func differsKey(id int64) string  { return fmt.Sprintf("sw-differs:%d", id) }

// Expect keeps the household's expectations in step with the splits on filed payments and with
// the matcher, and asks about the ones Splitwise never got. It runs as the system after Match.
func Expect(ctx context.Context, q db.Q, hh int64, now time.Time) (ExpectResult, error) {
	var res ExpectResult
	today := now.In(ist)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)

	// New splits, and changes to splits still waiting (a split taken off and put back waits again).
	tag, err := q.Exec(ctx, `INSERT INTO splitwise_expect (household_id, member_id, proposal_id, entry_id, amount_paise, paid_on,
			people, group_id, group_name, shares)
		SELECT tp.household_id, tp.member_id, tp.id, tp.entry_id, tp.amount_paise, tp.occurred_on,
			COALESCE(tp.split_with, '{}'), tp.split_group_id, tp.split_group_name, tp.split_shares
		FROM txn_proposal tp
		JOIN splitwise_connection c ON c.member_id = tp.member_id AND c.status = 'active'
		WHERE tp.household_id = $1 AND tp.entry_id IS NOT NULL AND tp.direction = 'debit'
		  AND tp.status IN ('confirmed','edited','auto_posted')
		  AND (COALESCE(cardinality(tp.split_with), 0) > 0 OR tp.split_group_id IS NOT NULL)
		  AND tp.occurred_on >= $2
		ON CONFLICT (proposal_id) DO UPDATE SET people = EXCLUDED.people, group_id = EXCLUDED.group_id,
			group_name = EXCLUDED.group_name, shares = EXCLUDED.shares, entry_id = EXCLUDED.entry_id,
			status = CASE WHEN splitwise_expect.status IN ('dropped','not_split') THEN 'waiting' ELSE splitwise_expect.status END,
			updated_at = now()
		WHERE splitwise_expect.status IN ('waiting','dropped','not_split')
		  AND (splitwise_expect.people IS DISTINCT FROM EXCLUDED.people OR splitwise_expect.group_id IS DISTINCT FROM EXCLUDED.group_id
		    OR splitwise_expect.shares IS DISTINCT FROM EXCLUDED.shares OR splitwise_expect.entry_id IS DISTINCT FROM EXCLUDED.entry_id
		    OR splitwise_expect.status <> 'waiting')`,
		hh, today.Add(-ExpectSince))
	if err != nil {
		return res, err
	}
	res.Picked = int(tag.RowsAffected())

	// Splits taken off the payment (or the payment taken back) stop waiting.
	rows, err := q.Query(ctx, `UPDATE splitwise_expect x SET status = 'dropped', updated_at = now()
		FROM txn_proposal tp WHERE tp.id = x.proposal_id AND x.household_id = $1 AND x.status = 'waiting'
		  AND (tp.status NOT IN ('confirmed','edited','auto_posted')
		    OR NOT (COALESCE(cardinality(tp.split_with), 0) > 0 OR tp.split_group_id IS NOT NULL))
		RETURNING x.id`, hh)
	if err != nil {
		return res, err
	}
	dropped, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return res, err
	}
	for _, id := range dropped {
		if err := resolveItem(ctx, q, hh, expectedKey(id)); err != nil {
			return res, err
		}
	}
	res.Dropped = len(dropped)

	// The open ones: matched now, or still waiting. Also matched ones checked before Splitwise told
	// who was on the expense (people filled in since), so a split that differs still gets its card.
	rows, err = q.Query(ctx, `SELECT `+expectCols+` FROM splitwise_expect x
		WHERE x.household_id = $1 AND (x.status IN ('waiting','created')
		  OR (x.status = 'matched' AND x.differs IS NULL AND EXISTS (SELECT 1 FROM splitwise_link l
		    WHERE l.id = x.link_id AND l.last_synced_at > x.updated_at AND jsonb_array_length(COALESCE(l.people, '[]')) > 0)))
		ORDER BY x.id`, hh)
	if err != nil {
		return res, err
	}
	open, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (expectRow, error) { return scanExpect(r) })
	if err != nil {
		return res, err
	}
	for _, x := range open {
		matched, differs, err := settle(ctx, q, hh, x)
		if err != nil {
			return res, fmt.Errorf("split %d: %w", x.ID, err)
		}
		if matched {
			res.Matched++
			if differs {
				res.Differs++
			}
			continue
		}
		if x.Status != ExpectWaiting || match.DayDistance(today, x.PaidOn) <= ExpectDays {
			continue
		}
		asked, err := askExpected(ctx, q, hh, x)
		if err != nil {
			return res, fmt.Errorf("split %d: %w", x.ID, err)
		}
		if asked {
			res.Asked++
		}
	}
	return res, nil
}

// settle checks whether a Splitwise expense is matched to the payment; when one is, the
// expectation is met, its card closes, and a difference in people or shares opens a card.
func settle(ctx context.Context, q db.Q, hh int64, x expectRow) (matched, differs bool, err error) {
	var linkID int64
	err = q.QueryRow(ctx, `SELECT link_id FROM splitwise_match WHERE bank_entry_id = $1`, x.Entry).Scan(&linkID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	var desc string
	var people []byte
	var groupID *int64
	var memberUID int64
	if err := q.QueryRow(ctx, `SELECT l.description, l.people, l.group_id, COALESCE(c.splitwise_user_id, 0)
		FROM splitwise_link l LEFT JOIN splitwise_connection c ON c.member_id = l.member_id WHERE l.id = $1`, linkID).
		Scan(&desc, &people, &groupID, &memberUID); err != nil {
		return false, false, err
	}
	var ps []Person
	if len(people) > 0 {
		_ = json.Unmarshal(people, &ps)
	}
	diff := Differences(x, ps, groupID, memberUID)
	var diffArg *string
	if diff != "" {
		diffArg = &diff
	}
	if _, err := q.Exec(ctx, `UPDATE splitwise_expect SET status = 'matched', link_id = $2, differs = $3, updated_at = now()
		WHERE id = $1`, x.ID, linkID, diffArg); err != nil {
		return false, false, err
	}
	if err := resolveItem(ctx, q, hh, expectedKey(x.ID)); err != nil {
		return false, false, err
	}
	if diff != "" {
		member := x.Member
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "splitwise_split_differs",
			DedupeKey: differsKey(x.ID), Title: fmt.Sprintf("%s on Splitwise isn't split the way you said", orName(desc)),
			Payload: map[string]any{"expect_id": x.ID, "entry_id": x.Entry, "splitwise_link_id": linkID, "differs": diff,
				"description": desc}}); err != nil {
			return false, false, err
		}
	}
	return true, diff != "", nil
}

// Differences says, in words, how a matched Splitwise expense differs from the split the member
// gave: people missing on either side, and the member's own share. Empty: it agrees (or Splitwise
// didn't say who was on it).
func Differences(x expectRow, ps []Person, groupID *int64, memberUID int64) string {
	if len(ps) == 0 {
		return ""
	}
	var parts []string
	if x.GroupID != nil && (groupID == nil || *groupID != *x.GroupID) {
		name := "the group you picked"
		if x.GroupName != nil && *x.GroupName != "" {
			name = *x.GroupName
		}
		parts = append(parts, "it isn't in "+name)
	}
	said := x.People
	if len(x.Shares) > 0 {
		said = nil
		for k := range x.Shares {
			if k != "me" {
				said = append(said, k)
			}
		}
		sort.Strings(said)
	}
	var on []string // others owing a share on Splitwise
	var myOwed int64
	for _, p := range ps {
		if p.ID == memberUID {
			myOwed = p.Owed
			continue
		}
		if p.Owed > 0 {
			on = append(on, p.Name)
		}
	}
	var missing, extra []string
	for _, n := range said {
		if !nameIn(n, on) {
			missing = append(missing, n)
		}
	}
	for _, n := range on {
		if !nameIn(n, said) {
			extra = append(extra, n)
		}
	}
	// A group split without names covers the group, whoever Splitwise has on it.
	if len(x.People) > 0 || len(x.Shares) > 0 {
		if len(missing) > 0 {
			parts = append(parts, strings.Join(missing, ", ")+" "+isAre(len(missing))+" not on it")
		}
		if len(extra) > 0 && x.GroupID == nil {
			parts = append(parts, strings.Join(extra, ", ")+" "+isAre(len(extra))+" on it too")
		}
	}
	if want, ok := myShare(x, len(said)); ok && want != myOwed {
		parts = append(parts, fmt.Sprintf("your share there is %s, you said %s", Rupees(myOwed), Rupees(want)))
	}
	if len(parts) == 0 {
		return ""
	}
	s := strings.Join(parts, "; ")
	return strings.ToUpper(s[:1]) + s[1:]
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// myShare is the member's own share as they gave it: their "me" amount, or an even split.
func myShare(x expectRow, others int) (int64, bool) {
	if v, ok := x.Shares["me"]; ok {
		return v, true
	}
	if len(x.Shares) > 0 || others == 0 {
		return 0, false
	}
	n := int64(others + 1)
	return x.Amount/n + x.Amount%n, true
}

// nameIn reports whether a name the member gave fits one of names: the same full name, or the
// same first name.
func nameIn(n string, names []string) bool {
	for _, m := range names {
		if sameName(n, m) {
			return true
		}
	}
	return false
}

func sameName(a, b string) bool {
	a, b = norm(a), norm(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return first(a) == first(b) && (!strings.Contains(a, " ") || !strings.Contains(b, " "))
}

func norm(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

func first(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return s
}

// askExpected opens (or refreshes) the "not on Splitwise yet" card. A dismissed card stays
// dismissed.
func askExpected(ctx context.Context, q db.Q, hh int64, x expectRow) (bool, error) {
	d, err := DraftFor(ctx, q, hh, x)
	if err != nil {
		return false, err
	}
	near, err := Nearby(ctx, q, hh, x.Member, x.Entry, 3)
	if err != nil {
		return false, err
	}
	who := d.Who()
	title := fmt.Sprintf("%s %s, split with %s, isn't on Splitwise yet", Rupees(x.Amount), d.Description, who)
	payload, err := json.Marshal(map[string]any{"expect_id": x.ID, "entry_id": x.Entry, "amount_paise": x.Amount,
		"date": x.PaidOn.Format("2006-01-02"), "draft": d, "nearby": near})
	if err != nil {
		return false, err
	}
	tag, err := q.Exec(ctx, `INSERT INTO inbox_item (household_id, member_id, kind, dedupe_key, title, payload)
		VALUES ($1, $2, 'splitwise_expected', $3, $4, $5)
		ON CONFLICT (household_id, dedupe_key) DO UPDATE SET title = EXCLUDED.title, payload = EXCLUDED.payload
		WHERE inbox_item.status = 'open' AND (inbox_item.title <> EXCLUDED.title OR inbox_item.payload <> EXCLUDED.payload)`,
		hh, x.Member, expectedKey(x.ID), title, payload)
	return err == nil && tag.RowsAffected() > 0, err
}

func resolveItem(ctx context.Context, q db.Q, hh int64, key string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, key)
	return err
}

// Draft is the Splitwise expense "Add to Splitwise" would create for a split payment: the member
// paid it all, and each share is what one person owes. Ready is false while someone can't be
// found among the member's Splitwise friends and groups (Unresolved names them).
type Draft struct {
	ExpectID     int64    `json:"expect_id"`
	EntryID      int64    `json:"entry_id"`
	Description  string   `json:"description"`
	AmountPaise  int64    `json:"amount_paise"`
	Date         string   `json:"date"`
	GroupID      int64    `json:"group_id,omitempty"`
	GroupName    string   `json:"group_name,omitempty"`
	Shares       []Share  `json:"shares"`
	MySharePaise int64    `json:"my_share_paise"`
	Unresolved   []string `json:"unresolved"`
	Ready        bool     `json:"ready"`
	// Summary: "₹600 Rohan, ₹600 Priya, ₹600 you".
	Summary string `json:"summary"`
	payer   int64
	date    time.Time
}

// Who names the others in the split: "Rohan and Priya", or the group.
func (d Draft) Who() string {
	var names []string
	for _, s := range d.Shares {
		if s.Name != "You" {
			names = append(names, s.Name)
		}
	}
	names = append(names, d.Unresolved...)
	switch {
	case len(names) == 0 && d.GroupName != "":
		return d.GroupName
	case len(names) == 0:
		return "others"
	case len(names) == 1:
		return names[0]
	case len(names) > 3:
		return strings.Join(names[:2], ", ") + fmt.Sprintf(" and %d others", len(names)-2)
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// directory is everyone the member can name in Splitwise: friends, people they shared expenses
// with, phone contacts linked to a Splitwise user, and a group's members.
type dirEntry struct {
	uid   int64
	names []string
}

func directory(ctx context.Context, q db.Q, member int64) ([]dirEntry, error) {
	rows, err := q.Query(ctx, `SELECT splitwise_id, ARRAY[name] FROM splitwise_contact WHERE member_id = $1 AND kind = 'friend'
		UNION ALL SELECT splitwise_user_id, ARRAY[name] FROM splitwise_person WHERE member_id = $1
		UNION ALL SELECT splitwise_user_id, ARRAY[name] || COALESCE(nicknames, '{}') FROM contact
		  WHERE member_id = $1 AND splitwise_user_id IS NOT NULL`, member)
	if err != nil {
		return nil, err
	}
	var out []dirEntry
	var e dirEntry
	_, err = pgx.ForEachRow(rows, []any{&e.uid, &e.names}, func() error {
		out = append(out, dirEntry{uid: e.uid, names: append([]string(nil), e.names...)})
		return nil
	})
	return out, err
}

func groupMembers(ctx context.Context, q db.Q, member, group int64) ([]dirEntry, error) {
	var names []string
	var ids []int64
	err := q.QueryRow(ctx, `SELECT people, people_ids FROM splitwise_contact WHERE member_id = $1 AND kind = 'group' AND splitwise_id = $2`,
		member, group).Scan(&names, &ids)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []dirEntry
	for i, n := range names {
		if i < len(ids) {
			out = append(out, dirEntry{uid: ids[i], names: []string{n}})
		}
	}
	return out, nil
}

// resolve finds the one Splitwise user a name means: a group member first, then anyone in the
// directory; a full-name match beats a first-name one. 0 when none or several fit.
func resolve(name string, group, dir []dirEntry) (int64, string) {
	for _, pool := range [][]dirEntry{group, dir} {
		for _, exact := range []bool{true, false} {
			found := map[int64]string{}
			for _, e := range pool {
				for _, n := range e.names {
					if (exact && norm(n) == norm(name)) || (!exact && sameName(name, n)) {
						if _, ok := found[e.uid]; !ok {
							found[e.uid] = e.names[0]
						}
					}
				}
			}
			if len(found) == 1 {
				for uid, n := range found {
					return uid, n
				}
			}
			if len(found) > 1 {
				return 0, ""
			}
		}
	}
	return 0, ""
}

// DraftFor builds the draft for one expectation.
func DraftFor(ctx context.Context, q db.Q, hh int64, x expectRow) (Draft, error) {
	d := Draft{ExpectID: x.ID, EntryID: x.Entry, AmountPaise: x.Amount, Date: x.PaidOn.Format("2006-01-02"),
		Shares: []Share{}, Unresolved: []string{}, date: x.PaidOn}
	var cp, narr string
	if err := q.QueryRow(ctx, `SELECT COALESCE(tp.counterparty, ''), COALESCE(e.narration, '') FROM txn_proposal tp
		LEFT JOIN journal_entry e ON e.id = tp.entry_id WHERE tp.id = $1`, x.Proposal).Scan(&cp, &narr); err != nil {
		return d, err
	}
	d.Description = strings.TrimSpace(cp)
	if d.Description == "" {
		d.Description = strings.TrimSpace(narr)
	}
	if d.Description == "" {
		d.Description = "Shared payment"
	}
	if len(d.Description) > 100 {
		d.Description = d.Description[:100]
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(splitwise_user_id, 0) FROM splitwise_connection WHERE member_id = $1`, x.Member).
		Scan(&d.payer); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return d, err
	}
	dir, err := directory(ctx, q, x.Member)
	if err != nil {
		return d, err
	}
	var group []dirEntry
	if x.GroupID != nil {
		d.GroupID = *x.GroupID
		if x.GroupName != nil {
			d.GroupName = *x.GroupName
		}
		if group, err = groupMembers(ctx, q, x.Member, *x.GroupID); err != nil {
			return d, err
		}
	}
	type person struct {
		name string
		owed int64
		set  bool
	}
	var others []person
	var mine int64
	mineSet := false
	if len(x.Shares) > 0 {
		keys := make([]string, 0, len(x.Shares))
		for k := range x.Shares {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k == "me" {
				mine, mineSet = x.Shares[k], true
				continue
			}
			others = append(others, person{name: k, owed: x.Shares[k], set: true})
		}
	} else {
		names := x.People
		if len(names) == 0 {
			for _, g := range group {
				names = append(names, g.names[0])
			}
		}
		for _, n := range names {
			others = append(others, person{name: n})
		}
		if n := int64(len(others) + 1); len(others) > 0 {
			each := x.Amount / n
			for i := range others {
				others[i].owed = each
			}
			mine, mineSet = x.Amount-each*int64(len(others)), true
		}
	}
	var parts []string
	seen := map[int64]bool{}
	for _, p := range others {
		uid, swName := resolve(p.name, group, dir)
		if uid == 0 || uid == d.payer || seen[uid] {
			d.Unresolved = append(d.Unresolved, p.name)
			continue
		}
		seen[uid] = true
		label := firstWord(swName)
		if label == "" {
			label = p.name
		}
		d.Shares = append(d.Shares, Share{UserID: uid, Name: label, OwedPaise: p.owed})
		parts = append(parts, Rupees(p.owed)+" "+label)
	}
	if !mineSet {
		var sum int64
		for _, s := range d.Shares {
			sum += s.OwedPaise
		}
		mine = x.Amount - sum
	}
	d.MySharePaise = mine
	if mine > 0 || len(d.Shares) > 0 {
		d.Shares = append(d.Shares, Share{UserID: d.payer, Name: "You", OwedPaise: mine})
		parts = append(parts, Rupees(mine)+" you")
	}
	d.Summary = strings.Join(parts, ", ")
	d.Ready = len(d.Unresolved) == 0 && d.payer != 0 && len(d.Shares) > 1 && d.expense().Validate() == nil
	return d, nil
}

func firstWord(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

func (d Draft) expense() NewExpense {
	return NewExpense{Description: d.Description, CostPaise: d.AmountPaise, Date: d.date.Add(12 * time.Hour), GroupID: d.GroupID,
		PayerID: d.payer, Shares: d.Shares}
}

// expectFor reads the expectation of a payment (any entry of its History row) for the member.
func expectFor(ctx context.Context, q db.Q, hh, member, entryID int64, lock bool) (expectRow, error) {
	sql := `SELECT ` + expectCols + ` FROM splitwise_expect x WHERE x.household_id = $1 AND x.member_id = $2 AND x.entry_id = $3`
	if lock {
		sql += ` FOR UPDATE`
	}
	x, err := scanExpect(q.QueryRow(ctx, sql, hh, member, entryID))
	if errors.Is(err, pgx.ErrNoRows) {
		return x, ErrNoExpect
	}
	return x, err
}

// ensureExpect makes the expectation of a payment the member split just now (from its detail
// sheet, before the next job picks it up), whatever its age.
func ensureExpect(ctx context.Context, q db.Q, hh, member, entryID int64) (expectRow, error) {
	x, err := expectFor(ctx, q, hh, member, entryID, true)
	if !errors.Is(err, ErrNoExpect) {
		return x, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO splitwise_expect (household_id, member_id, proposal_id, entry_id, amount_paise, paid_on,
			people, group_id, group_name, shares)
		SELECT tp.household_id, tp.member_id, tp.id, tp.entry_id, tp.amount_paise, tp.occurred_on,
			COALESCE(tp.split_with, '{}'), tp.split_group_id, tp.split_group_name, tp.split_shares
		FROM txn_proposal tp WHERE tp.household_id = $1 AND tp.member_id = $2 AND tp.entry_id = $3 AND tp.direction = 'debit'
		  AND tp.status IN ('confirmed','edited','auto_posted')
		  AND (COALESCE(cardinality(tp.split_with), 0) > 0 OR tp.split_group_id IS NOT NULL)
		ORDER BY tp.id LIMIT 1
		ON CONFLICT (proposal_id) DO NOTHING`, hh, member, entryID); err != nil {
		return x, err
	}
	return expectFor(ctx, q, hh, member, entryID, true)
}

// Nearby is a Splitwise item near a payment that isn't matched to anything yet.
type NearbyItem struct {
	LinkID      int64  `json:"splitwise_link_id"`
	Description string `json:"description"`
	AmountPaise int64  `json:"amount_paise"`
	Date        string `json:"date"`
	Payment     bool   `json:"payment"`
	Group       *int64 `json:"group_id,omitempty"`
}

// Nearby lists the member's unmatched Splitwise items that could be this payment: the same
// direction (an expense or settle-up they paid for a debit, a settle-up they received for a
// credit), within ten days, closest amount first.
func Nearby(ctx context.Context, q db.Q, hh, member, entryID int64, limit int) ([]NearbyItem, error) {
	var amt int64
	var date time.Time
	err := q.QueryRow(ctx, `SELECT p.amount_paise, e.entry_date FROM posting p JOIN account_registry r ON r.account_id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id WHERE p.entry_id = $1 AND e.household_id = $2 ORDER BY p.id LIMIT 1`, entryID, hh).
		Scan(&amt, &date)
	if errors.Is(err, pgx.ErrNoRows) {
		return []NearbyItem{}, nil
	}
	if err != nil {
		return nil, err
	}
	want := amt
	if want < 0 {
		want = -want
	}
	rows, err := q.Query(ctx, `SELECT l.id, l.description, CASE WHEN l.is_payment THEN l.total_paise ELSE l.paid_share_paise END,
			l.expense_date, l.is_payment, l.group_id
		FROM splitwise_link l
		WHERE l.household_id = $1 AND l.member_id = $2 AND NOT l.remote_deleted AND l.currency = 'INR' AND l.entry_id IS NOT NULL
		  AND l.paid_share_paise IS NOT NULL
		  AND CASE WHEN $3 < 0 THEN l.paid_share_paise > 0 ELSE l.is_payment AND l.my_share_paise > 0 AND l.paid_share_paise = 0 END
		  AND l.expense_date BETWEEN $4::date - 10 AND $4::date + 10
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.link_id = l.id)
		ORDER BY abs(CASE WHEN l.is_payment THEN l.total_paise ELSE l.paid_share_paise END - $5), abs(l.expense_date - $4::date), l.id
		LIMIT $6`, hh, member, amt, date, want, limit)
	if err != nil {
		return nil, err
	}
	out := []NearbyItem{}
	var n NearbyItem
	var d time.Time
	_, err = pgx.ForEachRow(rows, []any{&n.LinkID, &n.Description, &n.AmountPaise, &d, &n.Payment, &n.Group}, func() error {
		n.Date = d.Format("2006-01-02")
		out = append(out, n)
		return nil
	})
	return out, err
}

// MatchManually pairs a Splitwise item with a payment the member picked: their own unmatched item,
// and a posted payment on one of their accounts that nothing else explains. The payment's split
// expectation (if any) is met right away.
func MatchManually(ctx context.Context, q db.Q, hh, member, entryID, linkID int64) error {
	l, err := scanPending(q.QueryRow(ctx, `SELECT `+pendingCols+` FROM splitwise_link l
		WHERE l.id = $1 AND l.household_id = $2 AND l.member_id = $3 AND NOT l.remote_deleted AND l.currency = 'INR'
		  AND l.entry_id IS NOT NULL AND l.paid_share_paise IS NOT NULL FOR UPDATE`, linkID, hh, member))
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: that Splitwise expense isn't yours or is gone", ErrInvalidMatch)
	}
	if err != nil {
		return err
	}
	var regAmt int64
	var regs int
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(p.amount_paise), 0), count(*) FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.entry_id = $1 AND e.household_id = $2`, entryID, hh).Scan(&regAmt, &regs); err != nil {
		return err
	}
	if regs != 1 {
		return fmt.Errorf("%w: only a bank or card payment can be matched", ErrInvalidMatch)
	}
	if (regAmt < 0) != (l.direction() < 0) {
		if l.direction() < 0 {
			return fmt.Errorf("%w: you paid on Splitwise, but this money came in", ErrInvalidMatch)
		}
		return fmt.Errorf("%w: you received this on Splitwise, but this money went out", ErrInvalidMatch)
	}
	var taken bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM splitwise_match WHERE link_id = $1 OR bank_entry_id = $2)`,
		linkID, entryID).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return fmt.Errorf("%w: one of them is matched already", ErrInvalidMatch)
	}
	if err := link(ctx, q, hh, l, candidate{EntryID: entryID, Score: 1}, "confirmed"); err != nil {
		return err
	}
	x, err := expectFor(ctx, q, hh, member, entryID, true)
	if errors.Is(err, ErrNoExpect) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = settle(ctx, q, hh, x)
	return err
}

// MatchProposal pairs a Splitwise settle-up with a payment card the member hasn't answered: the
// card is filed as the settle-up (money to or from the person), then matched.
func MatchProposal(ctx context.Context, q db.Q, hh, member, proposalID, linkID int64, now time.Time) (int64, error) {
	var payment bool
	if err := q.QueryRow(ctx, `SELECT is_payment FROM splitwise_link WHERE id = $1 AND household_id = $2 AND member_id = $3`,
		linkID, hh, member).Scan(&payment); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("%w: that Splitwise expense isn't yours or is gone", ErrInvalidMatch)
		}
		return 0, err
	}
	if !payment {
		return 0, fmt.Errorf("%w: say what the payment was first; then it can be matched to this expense", ErrInvalidMatch)
	}
	if FileProposal == nil {
		return 0, fmt.Errorf("%w: payment cards can't be filed from here", ErrInvalidMatch)
	}
	clearing, err := ledger.SystemAccount(ctx, q, hh, ledger.KeySplitwiseClearing)
	if err != nil {
		return 0, err
	}
	entry, err := FileProposal(ctx, q, hh, proposalID, clearing, now)
	if err != nil {
		return 0, err
	}
	return entry, MatchManually(ctx, q, hh, member, entry, linkID)
}

// NotSplitting takes the split off a payment the member says isn't split after all: the
// expectation closes, and the payment counts as theirs alone.
func NotSplitting(ctx context.Context, q db.Q, hh, member, entryID int64) error {
	x, err := expectFor(ctx, q, hh, member, entryID, true)
	if errors.Is(err, ErrNoExpect) {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET split_with = NULL, split_group_id = NULL, split_group_name = NULL,
			split_shares = NULL WHERE household_id = $1 AND member_id = $2 AND entry_id = $3`, hh, member, entryID); err != nil {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	if x.Status == ExpectMatched || x.Status == ExpectCreated || x.Status == ExpectCreating {
		return fmt.Errorf("%w: it's on Splitwise already; change or delete it there", ErrInvalidMatch)
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET split_with = NULL, split_group_id = NULL, split_group_name = NULL,
		split_shares = NULL WHERE id = $1`, x.Proposal); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE splitwise_expect SET status = 'not_split', people = '{}', group_id = NULL, group_name = NULL,
		shares = NULL, updated_at = now() WHERE id = $1`, x.ID); err != nil {
		return err
	}
	return resolveItem(ctx, q, hh, expectedKey(x.ID))
}

// ExpectState is the Splitwise side of a split payment, for its detail sheet.
type ExpectState struct {
	ExpectID    int64        `json:"expect_id"`
	Status      string       `json:"status"`
	Differs     string       `json:"differs,omitempty"`
	MatchedTo   string       `json:"matched_to,omitempty"`
	Draft       *Draft       `json:"draft,omitempty"`
	Nearby      []NearbyItem `json:"nearby"`
	CanAdd      bool         `json:"can_add"`
	Error       string       `json:"error,omitempty"`
	Description string       `json:"description,omitempty"`
}

// StateFor is the Splitwise side of a posted payment: its split expectation (made now if the
// payment is split), the draft, and what it could be matched to. ErrNoExpect when it isn't split
// and no Splitwise item is matched to it.
func StateFor(ctx context.Context, q db.Q, hh, member, entryID int64) (ExpectState, error) {
	st := ExpectState{Nearby: []NearbyItem{}}
	var matchedDesc *string
	if err := q.QueryRow(ctx, `SELECT l.description FROM splitwise_match m JOIN splitwise_link l ON l.id = m.link_id
		WHERE m.bank_entry_id = $1 AND m.household_id = $2`, entryID, hh).Scan(&matchedDesc); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	x, err := ensureExpect(ctx, q, hh, member, entryID)
	if errors.Is(err, ErrNoExpect) {
		if matchedDesc != nil {
			st.Status, st.MatchedTo = ExpectMatched, *matchedDesc
			return st, nil
		}
		return st, ErrNoExpect
	}
	if err != nil {
		return st, err
	}
	if x.Status == ExpectWaiting || x.Status == ExpectCreated {
		if _, _, err := settle(ctx, q, hh, x); err != nil {
			return st, err
		}
		if x, err = expectFor(ctx, q, hh, member, entryID, false); err != nil {
			return st, err
		}
	}
	st.ExpectID, st.Status = x.ID, x.Status
	if x.Differs != nil {
		st.Differs = *x.Differs
	}
	if matchedDesc != nil {
		st.MatchedTo = *matchedDesc
	}
	if x.Status == ExpectNotSplit || x.Status == ExpectDropped {
		return st, ErrNoExpect
	}
	if x.Status == ExpectWaiting || x.Status == ExpectCreating {
		d, err := DraftFor(ctx, q, hh, x)
		if err != nil {
			return st, err
		}
		st.Draft, st.CanAdd = &d, d.Ready
		if st.Nearby, err = Nearby(ctx, q, hh, member, entryID, 5); err != nil {
			return st, err
		}
	}
	var e *string
	if err := q.QueryRow(ctx, `SELECT error FROM splitwise_expect WHERE id = $1`, x.ID).Scan(&e); err != nil {
		return st, err
	}
	if e != nil && x.Status != ExpectMatched {
		st.Error = *e
	}
	return st, nil
}

// linkCreated matches each expense added from a split ("Add to Splitwise") to the payment it was
// made for, once sync has brought it in. It returns the links it matched.
func linkCreated(ctx context.Context, q db.Q, hh int64) (map[int64]bool, error) {
	rows, err := q.Query(ctx, `SELECT x.id, l.id, x.entry_id FROM splitwise_expect x
		JOIN splitwise_link l ON l.member_id = x.member_id AND l.splitwise_expense_id = x.created_expense_id
		WHERE x.household_id = $1 AND x.status = 'created' AND NOT l.remote_deleted AND l.entry_id IS NOT NULL
		  AND l.paid_share_paise IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.link_id = l.id OR m.bank_entry_id = x.entry_id)`, hh)
	if err != nil {
		return nil, err
	}
	type pair struct{ x, link, entry int64 }
	var ps []pair
	var p pair
	if _, err := pgx.ForEachRow(rows, []any{&p.x, &p.link, &p.entry}, func() error { ps = append(ps, p); return nil }); err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for _, p := range ps {
		l, err := scanPending(q.QueryRow(ctx, `SELECT `+pendingCols+` FROM splitwise_link l WHERE l.id = $1`, p.link))
		if err != nil {
			return nil, err
		}
		if err := link(ctx, q, hh, l, candidate{EntryID: p.entry, Score: 1}, "confirmed"); err != nil {
			return nil, fmt.Errorf("added split %d: %w", p.x, err)
		}
		out[p.link] = true
	}
	return out, nil
}

// CreatingTimeout: an add that never finished (the server stopped half way) may be tried again
// after this long. Splitwise may have it already, so the member is told to check.
const CreatingTimeout = 10 * time.Minute

// Create adds the payment's split to Splitwise as the draft shows it, after the member tapped Add.
// The Splitwise call runs outside any transaction; the expectation is marked creating first, so a
// second tap can't add it twice. On success the expectation waits for sync to bring the expense in,
// and Match pairs it with this payment.
func Create(ctx context.Context, sys *pgxpool.Pool, api Creator, hh, member, entryID int64, now time.Time) (Draft, int64, error) {
	var d Draft
	var id int64
	err := db.InTx(ctx, sys, func(tx pgx.Tx) error {
		x, err := ensureExpect(ctx, tx, hh, member, entryID)
		if err != nil {
			return err
		}
		var updated time.Time
		if err := tx.QueryRow(ctx, `SELECT updated_at FROM splitwise_expect WHERE id = $1`, x.ID).Scan(&updated); err != nil {
			return err
		}
		switch {
		case x.Status == ExpectWaiting:
		case x.Status == ExpectCreating && now.Sub(updated) > CreatingTimeout:
		case x.Status == ExpectCreating:
			return fmt.Errorf("%w: it's being added right now", ErrInvalidMatch)
		default:
			return fmt.Errorf("%w: it's on Splitwise already", ErrInvalidMatch)
		}
		if d, err = DraftFor(ctx, tx, hh, x); err != nil {
			return err
		}
		if !d.Ready {
			if len(d.Unresolved) > 0 {
				return fmt.Errorf("%w: %s %s not among your Splitwise friends or the group", ErrInvalidMatch,
					strings.Join(d.Unresolved, ", "), isAre(len(d.Unresolved)))
			}
			return fmt.Errorf("%w: %v", ErrInvalidMatch, d.expense().Validate())
		}
		_, err = tx.Exec(ctx, `UPDATE splitwise_expect SET status = 'creating', error = NULL, updated_at = $2 WHERE id = $1`, x.ID, now)
		return err
	})
	if err != nil {
		return d, 0, err
	}
	id, cerr := api.CreateExpense(ctx, d.expense())
	err = db.InTx(ctx, sys, func(tx pgx.Tx) error {
		if cerr != nil {
			_, err := tx.Exec(ctx, `UPDATE splitwise_expect SET status = 'waiting', error = $2, updated_at = now() WHERE id = $1`,
				d.ExpectID, truncate(cerr.Error(), 300))
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE splitwise_expect SET status = 'created', created_expense_id = $2, error = NULL,
			updated_at = now() WHERE id = $1`, d.ExpectID, id); err != nil {
			return err
		}
		return resolveItem(ctx, tx, hh, expectedKey(d.ExpectID))
	})
	if cerr != nil {
		return d, 0, cerr
	}
	return d, id, err
}
