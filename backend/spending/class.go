// Package spending splits what a member spends into voluntary spends (what they could avoid: the
// target of analytics) and obligations (insurance, investments and SIPs, EMIs, rent, bills, staff
// pay, fees, taxes, medical: what has to be paid), and watches the spends: each category against
// its usual week and month, a card when one jumps, kudos when spending falls (Kairav, 2026-12-14).
//
// Everything here is rules and arithmetic on History rows (home.History, read as the member), so a
// figure is the member's own share, the same as History and the weekly review. No model is called;
// the cards' words are templates.
package spending

import (
	"context"
	"sort"
	"strings"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
)

// Class is what a payment is for analytics.
type Class string

const (
	Spend      Class = "spend"
	Obligation Class = "obligation"
)

// obligationGroups: top-level categories that are obligations whatever their sub-category.
var obligationGroups = map[string]bool{
	"Insurance": true, "Investments": true, "Taxes": true, "Tax": true, "Rent": true, "EMI": true, "Loans": true,
	"Interest": true, "Utilities": true, "Bills": true,
}

// obligationCats: sub-categories that are obligations in a group that is otherwise spending.
var obligationCats = map[string]bool{
	"Health:Insurance": true, "Health:Medical": true, "Home:Rent": true, "Home:Staff": true, "Home:Maintenance": true,
	"Education:Fees": true, "Fees:Bank": true, "Finance:Fees": true, "Finance:Interest": true,
	// Pocket money paid to the children and support sent to parents are set amounts, not choices.
	"Family:PocketMoney": true, "Family:Support": true,
}

// DefaultClass is the class a category has until someone in the household says otherwise.
func DefaultClass(account string) Class {
	parts := strings.Split(account, ":")
	if len(parts) < 2 || parts[0] != "Expenses" {
		return Spend
	}
	if obligationGroups[parts[1]] {
		return Obligation
	}
	for _, p := range parts[1:] {
		if strings.Contains(strings.ToLower(p), "insurance") || p == "EMI" {
			return Obligation
		}
	}
	if len(parts) >= 3 && obligationCats[parts[1]+":"+parts[2]] {
		return Obligation
	}
	return Spend
}

// Group is the top-level category of an expense account: "Expenses:Food:Delivery" → "Expenses:Food".
// Splitwise shares nobody categorised yet and Uncategorized keep their own group.
func Group(account string) string {
	parts := strings.Split(account, ":")
	if len(parts) < 2 {
		return "Expenses:Uncategorized"
	}
	return parts[0] + ":" + parts[1]
}

// GroupName is a group for people: "Expenses:Food" → "Food".
func GroupName(group string) string {
	_, name, _ := strings.Cut(group, ":")
	switch name {
	case "", "Uncategorized", "Uncategorised":
		return "Not sorted yet"
	case "Splitwise":
		return "Splitwise shares"
	}
	return strings.ReplaceAll(name, "-", " / ")
}

// Classes is the household's choices over the defaults: a category account or a group ("Expenses:
// Food") mapped to its class. The longest match wins.
type Classes map[string]Class

// Of is an expense account's class: the household's choice for it or its nearest parent, else the
// default.
func (cs Classes) Of(account string) (Class, bool) {
	for a := account; a != ""; {
		if c, ok := cs[a]; ok {
			return c, true
		}
		i := strings.LastIndex(a, ":")
		if i <= 0 {
			break
		}
		a = a[:i]
	}
	return DefaultClass(account), false
}

// LoadClasses reads the household's choices (table spend_class, migration 280).
func LoadClasses(ctx context.Context, q db.Q, hh int64) (Classes, error) {
	rows, err := q.Query(ctx, `SELECT category, class FROM spend_class WHERE household_id = $1`, hh)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := Classes{}
	for rows.Next() {
		var cat, class string
		if err := rows.Scan(&cat, &class); err != nil {
			return nil, err
		}
		out[cat] = Class(class)
	}
	return out, rows.Err()
}

// Links are payments that pay something already known to be an obligation, whatever their
// category: a household bill's cycle, a SIP instalment, staff salary, advance or bonus.
type Links struct {
	Entries   map[int64]bool
	Proposals map[int64]bool
}

// LoadLinks reads them for the household. q must see every row (the system role).
func LoadLinks(ctx context.Context, q db.Q, hh int64) (Links, error) {
	l := Links{Entries: map[int64]bool{}, Proposals: map[int64]bool{}}
	rows, err := q.Query(ctx, `
		SELECT entry_id, NULL::bigint FROM bill_cycle WHERE household_id = $1 AND entry_id IS NOT NULL AND status = 'paid'
		UNION ALL SELECT entry_id, NULL FROM sip_instalment WHERE household_id = $1 AND entry_id IS NOT NULL
		UNION ALL SELECT tp.entry_id, se.proposal_id FROM staff_event se JOIN txn_proposal tp ON tp.id = se.proposal_id
		  WHERE se.household_id = $1 AND se.kind IN ('salary', 'advance', 'bonus')`, hh)
	if err != nil {
		return l, err
	}
	defer rows.Close()
	for rows.Next() {
		var e, p *int64
		if err := rows.Scan(&e, &p); err != nil {
			return l, err
		}
		if e != nil {
			l.Entries[*e] = true
		}
		if p != nil {
			l.Proposals[*p] = true
		}
	}
	return l, rows.Err()
}

// CategoryChoice is one category the member has spent in, with its class and whether the household
// chose it.
type CategoryChoice struct {
	Category string `json:"category"`
	Name     string `json:"name"`
	Class    Class  `json:"class"`
	Chosen   bool   `json:"chosen"`
}

// Choices lists the groups and categories seen in rows with their classes, groups first.
func Choices(cs Classes, accounts []string) []CategoryChoice {
	seen := map[string]bool{}
	var out []CategoryChoice
	add := func(a, name string) {
		if seen[a] {
			return
		}
		seen[a] = true
		c, chosen := cs.Of(a)
		out = append(out, CategoryChoice{Category: a, Name: name, Class: c, Chosen: chosen})
	}
	sort.Strings(accounts)
	for _, a := range accounts {
		add(Group(a), GroupName(Group(a)))
	}
	for _, a := range accounts {
		if a != Group(a) {
			add(a, subName(a))
		}
	}
	return out
}

func subName(account string) string {
	parts := strings.Split(account, ":")
	if len(parts) > 1 {
		parts = parts[1:]
	}
	return strings.ReplaceAll(strings.Join(parts, " · "), "-", " / ")
}

// RowClass is a History spend row's class: an obligation when it pays a known bill, SIP or staff
// salary, else its category's.
func RowClass(r home.Row, cs Classes, links Links) Class {
	if links.Entries[r.EntryID] || (r.ProposalID != nil && links.Proposals[*r.ProposalID]) {
		return Obligation
	}
	c, _ := cs.Of(r.CategoryAccount)
	return c
}
