package home

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/household"
)

// Option is one choice on a card: Key is what goes back to the server, Label what the member reads.
type Option struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// Txn is a transaction as a card shows it, with the choices that fit it. The phone edits it in
// place (tapping a choice never files it) and saves once with POST /answers:
// {proposal_id, action: confirm|change, category, note, spent_for, spent_for_member_id, context_id, split_with}.
type Txn struct {
	ProposalID  int64  `json:"proposal_id"`
	Status      string `json:"status"` // pending | auto_posted | confirmed | edited
	AmountPaise int64  `json:"amount_paise"`
	Direction   string `json:"direction"` // debit | credit
	Merchant    string `json:"merchant"`
	Account     string `json:"account"` // "HDFC card ··4250"
	Via         string `json:"via"`     // "SMS", "Bank app", "Email", "You said it", "Statement"
	At          string `json:"at"`
	// Category is where it is filed, or the guess; Guessed says it is only a guess so far.
	Category      string `json:"category,omitempty"`
	CategoryLabel string `json:"category_label,omitempty"`
	Guessed       bool   `json:"guessed,omitempty"`
	// Transfer: filed as money moved between the household's own accounts (a card bill payment,
	// a self-transfer), so it is neither spending nor income and shows without a sign.
	Transfer  bool     `json:"transfer,omitempty"`
	Note      string   `json:"note,omitempty"`
	SplitWith []string `json:"split_with,omitempty"`
	// SplitGroupID / SplitGroup: the Splitwise group it goes in, when picked.
	SplitGroupID int64  `json:"split_group_id,omitempty"`
	SplitGroup   string `json:"split_group,omitempty"`
	// SplitShares: an uneven split, name → paise ("me": the member's own share).
	SplitShares map[string]int64 `json:"split_shares,omitempty"`
	// SplitOptions answer "Split with who?" once it is split: the member's Splitwise groups
	// (key "group:<id>", pick one), then people (key "person:<name>", pick any): household members
	// and Splitwise friends.
	SplitOptions []Option `json:"split_options"`
	// For is me | family | shared | member:<id>.
	For       string `json:"for,omitempty"`
	ContextID int64  `json:"context_id,omitempty"`
	// Question is the one thing the card asks; the choices below answer it.
	Question        string   `json:"question"`
	CategoryOptions []Option `json:"category_options"`
	ForOptions      []Option `json:"for_options"`
	Contexts        []Option `json:"contexts"`
	// Editable: the member can change it here ("Who made this?" goes to the spender first).
	Editable bool `json:"editable"`
	// Sources: the kinds of source behind it, drawn as small icons; Place: where it happened.
	Sources []string `json:"sources"`
	Place   string   `json:"place,omitempty"`
	// Ask: how the card asks, as likely whole answers and then one question at a time (chips.go).
	// The fields above stay for app builds before 0.14.
	Ask *Ask `json:"ask,omitempty"`
}

// StarterSpend: categories a spend offers when the household has little history.
var StarterSpend = []string{"Expenses:Food:Dining", "Expenses:Food:Delivery", "Expenses:Food:Groceries", "Expenses:Transport:Cabs",
	"Expenses:Shopping:Household", "Expenses:Utilities:Mobile-Internet", "Expenses:Entertainment:Outings", "Expenses:Health:Medical",
	"Expenses:Transport:Fuel", "Expenses:Travel:Tickets"}

var starterIncome = []string{"Income:Salary", "Income:Interest", "Income:Gifts", "Income:Other"}

// AccountLabel names the account a proposal moved money in.
func AccountLabel(p capture.Proposal) string {
	kind, inst := "", ""
	if p.AccountKind != nil {
		kind = *p.AccountKind
	}
	if p.Institution != nil {
		inst = *p.Institution
	}
	if kind == "" && inst == "" {
		if p.Last4 != nil && *p.Last4 != "" {
			return "Account ··" + *p.Last4
		}
		if p.Account != nil {
			return Short(*p.Account)
		}
		return "Account not known yet"
	}
	return household.Label(kind, inst, p.Last4, nil, p.Nickname)
}

func via(p capture.Proposal) string {
	switch p.Channel {
	case "sms":
		if p.Sender != nil && *p.Sender != "" {
			return "SMS from " + *p.Sender
		}
		return "SMS"
	case "notification":
		return "App notification"
	case "email":
		return "Email"
	case "dictation":
		return "You said it"
	case "csv":
		return "Statement"
	}
	return ""
}

// TxnFor builds the editable view of a proposal.
func TxnFor(p capture.Proposal, env Env) Txn {
	t := Txn{ProposalID: p.ID, Status: p.Status, AmountPaise: p.AmountPaise, Direction: p.Direction,
		Account: AccountLabel(p), Via: via(p), At: p.OccurredAt.Format("2006-01-02T15:04:05Z07:00"),
		CategoryOptions: []Option{}, ForOptions: []Option{}, Contexts: []Option{}, SplitOptions: []Option{}}
	if p.HolderID != nil && *p.HolderID != env.Me {
		// Someone else's (or a joint) account this member manages or was asked about: say whose it is.
		for _, m := range env.Members {
			if m.ID == *p.HolderID {
				t.Account += " · " + m.Name + "’s"
			}
		}
	}
	if p.Counterparty != nil {
		t.Merchant = strings.TrimSpace(*p.Counterparty)
	}
	if t.Merchant == "" {
		t.Merchant = "Unknown payee"
	}
	switch {
	case p.Category != nil:
		t.Category = *p.Category
	case p.Suggested != nil:
		t.Category, t.Guessed = *p.Suggested, true
	}
	if t.Category != "" {
		t.CategoryLabel = categorize.Label(t.Category)
	}
	if !t.Guessed && strings.HasPrefix(t.Category, "Assets:Clearing:") {
		t.Transfer = true
		if t.Category == "Assets:Clearing:Household-Transfers" {
			t.CategoryLabel = "Transfer between your accounts"
			if p.AccountKind != nil && *p.AccountKind == "card" {
				t.CategoryLabel = "Card bill payment"
			}
		}
	}
	if p.Note != nil {
		t.Note = *p.Note
	}
	if len(p.SplitWith) > 0 {
		t.SplitWith = p.SplitWith
	}
	if p.SplitGroupID != nil {
		t.SplitGroupID = *p.SplitGroupID
	}
	if p.SplitGroupName != nil {
		t.SplitGroup = *p.SplitGroupName
	}
	if len(p.SplitShares) > 0 {
		t.SplitShares = p.SplitShares
	}
	if p.ContextID != nil {
		t.ContextID = *p.ContextID
	}
	t.Editable = p.NudgeKind == nil || *p.NudgeKind != "who_made"

	// Category choices: the current one, then its siblings, then what the household uses most.
	seen := map[string]bool{}
	add := func(name string) {
		if name == "" || seen[name] || len(t.CategoryOptions) >= 8 {
			return
		}
		if !strings.HasPrefix(name, "Expenses:") && !(p.Direction == "credit" && strings.HasPrefix(name, "Income:")) {
			return
		}
		if !categorize.Pickable(name) {
			return
		}
		seen[name] = true
		t.CategoryOptions = append(t.CategoryOptions, Option{Key: name, Label: categorize.Label(name)})
	}
	add(t.Category)
	pool := append(append([]string{}, env.Categories...), StarterSpend...)
	if p.Direction == "credit" {
		pool = append(append([]string{}, env.Categories...), starterIncome...)
	}
	if t.Category != "" {
		group := t.Category[:strings.LastIndex(t.Category, ":")+1]
		for _, c := range pool {
			if strings.HasPrefix(c, group) && strings.Count(c, ":") > 1 {
				add(c)
			}
		}
	}
	for _, c := range pool {
		add(c)
	}

	// Who it was for: only a spend has one.
	if p.Direction == "debit" {
		t.ForOptions = append(t.ForOptions, Option{"me", "Just me"}, Option{"family", "Household"}, Option{"shared", "Split"})
		for _, m := range env.Members {
			if m.ID != env.Me {
				t.ForOptions = append(t.ForOptions, Option{fmt.Sprintf("member:%d", m.ID), "For " + m.Call()})
			}
		}
		t.For = "me"
		if p.SpentFor != nil {
			switch *p.SpentFor {
			case "family", "shared":
				t.For = *p.SpentFor
			case "member":
				if p.SpentForMember != nil && *p.SpentForMember != env.Me {
					t.For = "member:" + strconv.FormatInt(*p.SpentForMember, 10)
				}
			}
		}
	}
	t.Contexts = append(t.Contexts, env.Contexts...)
	if p.Direction == "debit" {
		t.SplitOptions = SplitOptions(env)
	}

	switch {
	case !t.Editable:
		t.Question = "Who made this?"
	case t.Category == "" && p.Direction == "credit":
		t.Question = "What was this money?"
	case t.Category == "":
		t.Question = "What was it?"
	case t.For == "shared" && len(t.SplitWith) == 0 && t.SplitGroupID == 0:
		t.Question = "Split with who?"
	case p.Direction == "debit":
		t.Question = "Who was it for?"
	default:
		t.Question = "Looks right?"
	}
	if t.Editable {
		a := buildAsk(p, &t, env)
		t.Ask = &a
	}
	return t
}

// accountCard is "check this account": the owner confirms it, says whose it is, renames it or
// drops it, right on the card.
func accountCard(c Card, it InboxItem, p map[string]any, env Env) Card {
	id := int64(num(p["registry_id"]))
	if id == 0 {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return c
	}
	path := fmt.Sprintf("/accounts/%d", id)
	if unknown, _ := p["unknown"].(bool); unknown {
		c.Tag, c.Title = "Accounts", "Some payments didn't say which account they came from"
		c.Body = "Add your bank accounts and cards so new payments are matched to them."
		c.Actions = []Action{{Label: "Add an account", Primary: true, Type: EditAccount}, dismiss(it.ID, "Later", false)}
		return c
	}
	if joint, _ := p["joint"].(bool); joint {
		return jointCard(c, it, p, env, id)
	}
	if df, _ := p["draws_from"].(bool); df {
		return drawsFromCard(c, it, p, id)
	}
	sender, _ := p["sender"].(string)
	last4, _ := p["last4"].(string)
	kind, _ := p["kind"].(string)
	noun := "account"
	if kind == "card" {
		noun = "card"
	}
	c.Tag = "New " + noun
	c.Title = fmt.Sprintf("Is ··%s yours?", last4)
	if inst := institutionFrom(p); inst != "" {
		c.Title = fmt.Sprintf("Is the %s %s ··%s yours?", inst, noun, last4)
	}
	c.Body = joinDot("Seen in a message from "+orDash(sender), "Its payments show on your cards")
	c.Actions = []Action{{Label: "Yes, mine", Primary: true, Type: Call, Method: "PATCH", Path: path,
		Body: map[string]any{"verified": true}, Done: "Marked as yours", Clears: true}}
	for _, m := range env.Members {
		if m.ID == env.Me {
			continue
		}
		c.Actions = append(c.Actions, Action{Label: m.Call() + "’s", Type: Call, Method: "PATCH", Path: path,
			Body: map[string]any{"verified": true, "legal_owner_member_id": m.ID}, Done: "Marked as " + m.Name + "’s", Clears: true})
	}
	c.Reply = &Reply{Method: "POST", Path: path + "/reply", Placeholder: "Or say it: “Dad’s”, “salary account”, “not ours”"}
	c.Actions = append(c.Actions,
		Action{Label: "Rename or edit", Type: EditAccount, AccountID: id},
		Action{Label: "Not ours", Type: Call, Method: "DELETE", Path: path, Done: "Its payments will be ignored", Clears: true})
	return c
}

// jointCard: another member's phone or mailbox gets this account's alerts too. One tap says who
// the primary holder is (the payments are booked under them) and who manages it (gets its
// questions); the other is added as a joint holder. The payment itself is already kept once.
func jointCard(c Card, it InboxItem, p map[string]any, env Env, id int64) Card {
	path := fmt.Sprintf("/accounts/%d", id)
	holder, other := int64(num(p["holder_member_id"])), int64(num(p["other_member_id"]))
	name := func(m int64) string {
		for _, x := range env.Members {
			if x.ID == m {
				return x.Name
			}
		}
		if m == other {
			n, _ := p["other_name"].(string)
			return n
		}
		return ""
	}
	who := func(m int64, mine, theirs string) string {
		if m == env.Me {
			return mine
		}
		return fmt.Sprintf(theirs, name(m))
	}
	last4, _ := p["last4"].(string)
	noun := "account"
	if k, _ := p["kind"].(string); k == "card" {
		noun = "card"
	}
	inst, _ := p["institution"].(string)
	c.Tag = "Joint " + noun + "?"
	c.Title = strings.TrimSpace(fmt.Sprintf("Is %s %s ··%s held jointly with %s?", inst, noun, last4, name(other)))
	if holder != env.Me {
		c.Title = strings.TrimSpace(fmt.Sprintf("Is %s %s ··%s joint between %s and %s?", inst, noun, last4, name(holder), name(other)))
	}
	c.Body = fmt.Sprintf("Its alerts reach %s too. Each payment is kept once, booked under the primary holder, and whoever manages it gets its questions.", name(other))
	patch := func(owner, manager int64) map[string]any {
		b := map[string]any{"verified": true, "managers": []int64{}}
		if manager != owner {
			b["managers"] = []int64{manager}
		}
		if owner == holder {
			b["add_users"] = []int64{other}
		} else {
			b["legal_owner_member_id"] = owner
			b["add_users"] = []int64{holder}
		}
		return b
	}
	for i, o := range [][2]int64{{holder, holder}, {holder, other}, {other, other}, {other, holder}} {
		owner, manager := o[0], o[1]
		label := who(owner, "Mine", "%s’s") + ", " + who(manager, "I manage it", "%s manages it")
		done := fmt.Sprintf("Booked under %s, %s gets its questions", orDash(name(owner)), orDash(name(manager)))
		if owner == env.Me {
			done = fmt.Sprintf("Booked under you, %s gets its questions", who(manager, "you", "%s"))
		}
		c.Actions = append(c.Actions, Action{Label: label, Primary: i == 0, Type: Call, Method: "PATCH", Path: path,
			Body: patch(owner, manager), Done: done, Clears: true})
	}
	c.Actions = append(c.Actions,
		Action{Label: "Edit holders", Type: EditAccount, AccountID: id},
		dismiss(it.ID, "Not joint", false))
	c.Reply = &Reply{Method: "POST", Path: path + "/reply", Placeholder: "Or say it: “mine, Dad manages it”"}
	return c
}

func institutionFrom(p map[string]any) string {
	if l, _ := p["ledger_account"].(string); l != "" {
		tail := l[strings.LastIndex(l, ":")+1:]
		if i := strings.LastIndex(tail, "-"); i > 0 {
			return strings.ReplaceAll(tail[:i], "-", " ")
		}
	}
	return ""
}

// MaxSplitOptions caps the split choices on a card.
const MaxSplitOptions = 16

// SplitOptions: the member's Splitwise groups (most used first), then household members, then
// Splitwise friends, each person once.
func SplitOptions(env Env) []Option {
	out := []Option{}
	seen := map[string]bool{}
	for _, c := range env.Splitwise {
		if c.Kind == "group" && len(out) < 8 {
			label := c.Name
			if len(c.People) > 0 {
				label += " (" + strings.Join(firstN(c.People, 3), ", ") + ")"
			}
			out = append(out, Option{Key: fmt.Sprintf("group:%d", c.ID), Label: label})
		}
	}
	person := func(name string) {
		k := strings.ToLower(strings.TrimSpace(name))
		if k == "" || seen[k] || len(out) >= MaxSplitOptions {
			return
		}
		seen[k] = true
		out = append(out, Option{Key: "person:" + strings.TrimSpace(name), Label: strings.TrimSpace(name)})
	}
	for _, m := range env.Members {
		if m.ID != env.Me {
			person(m.Name)
		}
	}
	for _, c := range env.Splitwise {
		if c.Kind == "friend" {
			person(c.Name)
		}
	}
	return out
}

func firstN(xs []string, n int) []string {
	if len(xs) > n {
		return append(append([]string{}, xs[:n]...), "…")
	}
	return xs
}

// choices reads a card payload's bank account chips ([{id, label}]).
func choices(p map[string]any) []capture.Choice {
	list, _ := p["choices"].([]any)
	var out []capture.Choice
	for _, x := range list {
		m, _ := x.(map[string]any)
		id := int64(num(m["id"]))
		label, _ := m["label"].(string)
		if id != 0 && label != "" {
			out = append(out, capture.Choice{ID: id, Label: label})
		}
	}
	return out
}

// drawsFromCard: a debit card seen in a message. A debit card has its own number and takes money
// from one or more bank accounts; until we know which, its payments wait on the card.
func drawsFromCard(c Card, it InboxItem, p map[string]any, id int64) Card {
	path := fmt.Sprintf("/accounts/%d", id)
	c.Tag = "Debit card"
	c.Body = "Its payments are booked to the account they came from. If it can take money from more than one, each payment waits for the bank's alert or statement to say which."
	for i, ch := range choices(p) {
		c.Actions = append(c.Actions, Action{Label: ch.Label, Primary: i == 0, Type: Call, Method: "PATCH", Path: path,
			Body: map[string]any{"add_draws_from": []int64{ch.ID}, "verified": true}, Done: "Linked to " + ch.Label, Clears: true})
	}
	c.Reply = &Reply{Method: "POST", Path: path + "/reply", Placeholder: "Or say it: “9260 and 1492”, “Dad's”, “not ours”"}
	c.Actions = append(c.Actions,
		Action{Label: "Not ours", Type: Call, Method: "DELETE", Path: path, Done: "Its payments will be ignored", Clears: true})
	return c
}

// paidFromCard: a debit card payment waited a week with no bank alert or statement line saying
// which of the card's accounts paid it.
func paidFromCard(c Card, it InboxItem, p map[string]any) Card {
	pid := int64(num(p["proposal_id"]))
	c.Tag = "Debit card"
	c.Body = "The card takes money from more than one account, and no alert or statement has shown this payment yet."
	for i, ch := range choices(p) {
		c.Actions = append(c.Actions, Action{Label: ch.Label, Primary: i == 0, Type: Call, Method: "POST",
			Path: fmt.Sprintf("/proposals/%d/paid-from", pid), Body: map[string]any{"registry_id": ch.ID},
			Done: "Booked to " + ch.Label, Clears: true})
	}
	c.Actions = append(c.Actions, Action{Label: "Not sure yet", Type: Snooze, Hours: 72})
	return c
}
