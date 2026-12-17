// Package home builds the phone's one screen: a few glance figures and the cards that need the
// member, each carrying the one-tap actions the phone runs. The phone draws whatever arrives, so a
// new kind of card needs no app update.
package home

import (
	"encoding/json"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/categorize"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Action types the phone knows how to run.
const (
	// Call sends Method Path with Body as the member's own signed request.
	Call = "call"
	// Change opens the phone's category picker for ProposalID.
	Change = "change"
	// Pay opens the member's UPI app with VPA, Payee, AmountPaise and Note filled in.
	Pay = "pay"
	// Copy puts Text on the clipboard.
	Copy = "copy"
	// LinkSplitwise starts linking the member's own Splitwise.
	LinkSplitwise = "link_splitwise"
	// LinkGmail signs a mailbox in with Google: POST /gmail/link with Body (connection_id to sign
	// an existing mailbox in again), then open the returned url.
	LinkGmail = "link_gmail"
	// Snooze hides the card on this phone for Hours.
	Snooze = "snooze"
	// EditAccount opens the phone's account editor for AccountID (0: a new account).
	EditAccount = "edit_account"
	// Calendar opens the phone's calendar app with an all-day event on Date (YYYY-MM-DD) titled
	// Text, Note as its description. Nothing is written until the member saves it there.
	Calendar = "calendar"
	// Open opens one of the phone's screens: Page ("invest", "ahead", "details").
	Open = "open"
	// Email opens the phone's mail app on a new email: To (may be empty), Subject, Text as the body.
	// Note names the address to send it from, when known. Nothing is sent until the member presses
	// send in their mail app.
	Email = "email"
)

type Action struct {
	Label       string `json:"label"`
	Primary     bool   `json:"primary,omitempty"`
	Type        string `json:"type"`
	Method      string `json:"method,omitempty"`
	Path        string `json:"path,omitempty"`
	Body        any    `json:"body,omitempty"`
	ProposalID  int64  `json:"proposal_id,omitempty"`
	VPA         string `json:"vpa,omitempty"`
	Payee       string `json:"payee,omitempty"`
	AmountPaise int64  `json:"amount_paise,omitempty"`
	Note        string `json:"note,omitempty"`
	Text        string `json:"text,omitempty"`
	Hours       int    `json:"hours,omitempty"`
	AccountID   int64  `json:"account_id,omitempty"`
	Date        string `json:"date,omitempty"`
	Page        string `json:"page,omitempty"`
	To          string `json:"to,omitempty"`
	Subject     string `json:"subject,omitempty"`
	// Done is the short line the phone shows once the action worked.
	Done string `json:"done,omitempty"`
	// Clears: the card goes away once the action worked.
	Clears bool `json:"clears,omitempty"`
}

type Card struct {
	ID    string `json:"id"` // stable across refreshes: "p:12", "i:40", "i:40:7"
	Kind  string `json:"kind"`
	Tag   string `json:"tag"`
	Title string `json:"title"`
	// Body and Txn go out as blocks (blocks.go): text, and the payment editor.
	Body    string    `json:"-"`
	At      time.Time `json:"at"`
	Actions []Action  `json:"actions"`
	// Txn is set on a transaction card: what the phone shows and lets the member edit in place.
	Txn *Txn `json:"-"`
	// Blocks: figures, dates and lists the card's kind adds after its body.
	Blocks []Block `json:"-"`
	// Reply: the card also takes an answer in the member's own words (typed or spoken). The phone
	// sends {"text": "..."} to Method Path and shows the response's done, answer or question.
	Reply *Reply `json:"reply,omitempty"`
	rank  int
	// urgency orders payment cards among themselves: unsure and large first.
	urgency float64
	// Why: why the card sits where it does (the ranker, backend/cards); Fixed: a safety or deadline
	// card, which can't be muted or faded, only snoozed to a date.
	Why   string `json:"-"`
	Fixed bool   `json:"-"`
	// Score: the rule ranker's score (backend/cards), the fallback when System 1 has none.
	Score float64 `json:"-"`
}

// Reply is where a card's free-text answer goes.
type Reply struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Placeholder string `json:"placeholder,omitempty"`
	// Secret: the answer is a password; the phone hides what is typed and offers no voice input.
	Secret bool `json:"secret,omitempty"`
	// Remember: the label of an unticked box under the reply ("Remember it for…"); the phone sends
	// {"text", "remember": true} when the member ticks it.
	Remember string `json:"remember,omitempty"`
}

type Glance struct {
	Key         string `json:"key"` // month | context | people
	Label       string `json:"label"`
	ValuePaise  int64  `json:"value_paise"`
	BudgetPaise *int64 `json:"budget_paise,omitempty"`
	ContextID   *int64 `json:"context_id,omitempty"`
	Note        string `json:"note,omitempty"`
}

type Home struct {
	Glance []Glance `json:"glance"`
	Cards  []Card   `json:"cards"`
}

type Member struct {
	ID   int64
	Name string
	// Label is what the viewer calls them ("Dad", from member_relation); "" uses Name.
	Label string
}

// Call is how a chip or button names the member for the viewer: "Dad", else "Nitin".
func (m Member) Call() string {
	if m.Label != "" {
		return m.Label
	}
	return m.Name
}

// Env is what the cards are built against: the household's members (the caller first), the
// running plans a payment can belong to, and the categories the household uses most.
type Env struct {
	Members    []Member
	Me         int64
	Contexts   []Option
	Categories []string
	// Splitwise: the member's groups and friends, for "Split with who?".
	Splitwise []splitwise.Contact
	// History: each pending payment's earlier filed answers for the same payee, newest first.
	History map[int64][]Past
	// SplitPrior: who the member split each category with before (any payee), newest first.
	SplitPrior map[string][]Past
	// ForPrior: how the household answered "who was it for?" per category.
	ForPrior map[string][]ForCount
	// Plans: the running plans with their dates (Contexts lists the same plans for older apps).
	Plans []Plan
	// People: for payments with a person (not a business), who they are, open loans with them and
	// what they gave last (backend/people).
	People map[int64]people.Hint
	// S1: System 1's stored decision for each pending payment (backend/system1); a payment without
	// one gets the counting rules.
	S1 map[int64]S1Payment
	// S1Trust: the slots whose sure System 1 answers have proved right (stage C), so a sure answer
	// for them is filled without asking.
	S1Trust map[string]bool
	// NoGroup: look-alike groups the member split up ("One at a time"), by card id.
	NoGroup map[string]bool
}

// InboxItem is an open inbox row the member can see.
type InboxItem struct {
	ID        int64
	Kind      string
	Title     string
	Payload   json.RawMessage
	CreatedAt time.Time
}

// Cards turns proposals waiting on the member and their open inbox items into cards, most
// pressing first.
func Cards(props []capture.Proposal, items []InboxItem, members []Member, me int64) []Card {
	return CardsFor(props, items, Env{Members: members, Me: me})
}

// CardsFor is Cards with the plans and categories a transaction card offers.
func CardsFor(props []capture.Proposal, items []InboxItem, env Env) []Card {
	out := []Card{}
	for _, p := range props {
		if c, ok := proposalCard(p, env.Members, env.Me); ok {
			t := TxnFor(p, env)
			c.Txn = &t
			if t.Ask != nil {
				c.urgency = (1 - t.Ask.P1) * float64(p.AmountPaise)
			}
			if t.Editable {
				c.Reply = &Reply{Method: "POST", Path: fmt.Sprintf("/proposals/%d/reply", p.ID),
					Placeholder: "Or say it: “groceries, split with Rohan”"}
			}
			out = append(out, c)
		}
	}
	for _, it := range items {
		var p map[string]any
		_ = json.Unmarshal(it.Payload, &p)
		for _, c := range inboxCards(it, env) {
			addBlocks(&c, it.Kind, p)
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].rank != out[j].rank {
			return out[i].rank < out[j].rank
		}
		return out[i].At.After(out[j].At)
	})
	orderPayments(out)
	return groupLookAlikes(out, props, env)
}

// orderPayments reorders the payment cards within each rank by urgency (how unsure the guess is
// times the amount), keeping every other card where it is: an unsure ₹40,000 comes before a sure ₹20.
func orderPayments(cards []Card) {
	byRank := map[int][]int{}
	for i, c := range cards {
		if c.Txn != nil && c.Txn.Ask != nil {
			byRank[c.rank] = append(byRank[c.rank], i)
		}
	}
	for _, idx := range byRank {
		sub := make([]Card, len(idx))
		for k, i := range idx {
			sub[k] = cards[i]
		}
		sort.SliceStable(sub, func(a, b int) bool { return sub[a].urgency > sub[b].urgency })
		for k, i := range idx {
			cards[i] = sub[k]
		}
	}
}

func answer(body map[string]any) (string, string, any) { return "POST", "/answers", body }

func proposalCard(p capture.Proposal, members []Member, me int64) (Card, bool) {
	who := "an unknown payee"
	if p.Counterparty != nil && *p.Counterparty != "" {
		who = *p.Counterparty
	}
	title := Rupees(p.AmountPaise) + " at " + who
	if p.Direction == "credit" {
		title = Rupees(p.AmountPaise) + " from " + who
	}
	c := Card{ID: fmt.Sprintf("p:%d", p.ID), Title: title, At: p.OccurredAt}
	from := AccountLabel(p)
	kind := ""
	if p.NudgeKind != nil {
		kind = *p.NudgeKind
	}
	switch kind {
	case "auto_posted":
		return Card{}, false // filed already; History shows it
	case "who_made":
		c.Kind, c.Tag, c.rank = "who_made", "Who made this?", 0
		c.Body = joinDot("Paid from "+from, "Pick who spent it")
		for i, m := range members {
			if i == 4 {
				break
			}
			label, done := m.Name, "Marked as "+m.Name+"’s"
			if m.ID == me {
				label, done = "Me", "Marked as yours"
			}
			method, path, body := answer(map[string]any{"proposal_id": p.ID, "action": "who", "spent_by_member_id": m.ID})
			c.Actions = append(c.Actions, Action{Label: label, Primary: m.ID == me, Type: Call, Method: method, Path: path, Body: body,
				Done: done, Clears: true})
		}
		return c, true
	}
	if (kind == "asked" || kind == "context") && p.PayerID != nil && *p.PayerID != me {
		return sharedCard(c, p, members, kind), true
	}
	c.Kind, c.Tag, c.rank = "new_spend", "New spend", 1
	if p.Direction == "credit" {
		c.Tag = "Money in"
	}
	guess := ""
	if p.Suggested != nil {
		guess = Short(*p.Suggested)
	}
	if guess != "" {
		c.Body = joinDot(from, "Looks like "+guess)
		method, path, body := answer(map[string]any{"proposal_id": p.ID, "action": "confirm"})
		c.Actions = append(c.Actions, Action{Label: "Looks right", Primary: true, Type: Call, Method: method, Path: path, Body: body,
			Done: "Filed as " + guess, Clears: true})
	} else {
		c.Body = joinDot(from, "What was it?")
	}
	c.Actions = append(c.Actions, Action{Label: "Change", Primary: guess == "", Type: Change, ProposalID: p.ID})
	method, path, body := answer(map[string]any{"proposal_id": p.ID, "action": "reject"})
	c.Actions = append(c.Actions, Action{Label: "Not a payment", Type: Call, Method: method, Path: path, Body: body,
		Done: "Left out", Clears: true})
	c.Actions = append(c.Actions, askActions(p.ID, members, me)...)
	return c, true
}

// MaxAsk caps the "Ask <member>" buttons on a card.
const MaxAsk = 3

// askActions: "Ask Dad" for each other member (delegating this one payment).
func askActions(pid int64, members []Member, me int64) []Action {
	var out []Action
	for _, m := range members {
		if m.ID == me || len(out) == MaxAsk {
			continue
		}
		out = append(out, Action{Label: "Ask " + m.Call(), Type: Call, Method: "POST", Path: fmt.Sprintf("/proposals/%d/ask", pid),
			Body: map[string]any{"member_id": m.ID}, Done: "Asked " + m.Name + ". It shows on their phone"})
	}
	return out
}

func memberName(members []Member, id *int64) string {
	if id == nil {
		return ""
	}
	for _, m := range members {
		if m.ID == *id {
			return m.Name
		}
	}
	return ""
}

// sharedCard: another member's payment this member was asked about ("Kairav asks"), or whose order
// email reached their mailbox. They can file it, change it or say what it was; the payer hears back.
func sharedCard(c Card, p capture.Proposal, members []Member, kind string) Card {
	payer := orDash(memberName(members, p.PayerID))
	c.Kind, c.rank = "shared_payment", 1
	from := AccountLabel(p)
	switch {
	case kind == "asked":
		asker := orDash(memberName(members, p.AskedBy))
		c.Tag = asker + " asks"
		q := "What was this for?"
		if p.AskText != nil && strings.TrimSpace(*p.AskText) != "" {
			q = "“" + strings.TrimSpace(*p.AskText) + "”"
		}
		c.Body = joinDot("Paid from "+payer+"’s "+from, q)
	case p.Why != nil && *p.Why == "order":
		c.Tag = "Your order"
		c.Body = joinDot(payer+" paid from "+from, "The order email came to you. What was it?")
	default:
		c.Tag = payer + "’s payment"
		c.Body = joinDot("Paid from "+from, "What was it?")
	}
	guess := ""
	switch {
	case p.Category != nil:
		guess = Short(*p.Category)
	case p.Suggested != nil:
		guess = Short(*p.Suggested)
	}
	if guess != "" {
		method, path, body := answer(map[string]any{"proposal_id": p.ID, "action": "confirm"})
		c.Actions = append(c.Actions, Action{Label: "Yes, " + guess, Primary: true, Type: Call, Method: method, Path: path, Body: body,
			Done: "Filed as " + guess + ". " + payer + " will see it", Clears: true})
	}
	c.Actions = append(c.Actions, Action{Label: "Change", Primary: guess == "", Type: Change, ProposalID: p.ID})
	return c
}

func dismiss(id int64, label string, primary bool) Action {
	return Action{Label: label, Primary: primary, Type: Call, Method: "POST", Path: fmt.Sprintf("/inbox/%d/dismiss", id), Done: "Done", Clears: true}
}

func inboxCards(it InboxItem, env Env) []Card {
	var p map[string]any
	_ = json.Unmarshal(it.Payload, &p)
	tag, rank := tagFor(it.Kind)
	c := Card{ID: fmt.Sprintf("i:%d", it.ID), Kind: it.Kind, Tag: tag, Title: it.Title, At: it.CreatedAt, rank: rank}
	switch it.Kind {
	case "settle_up":
		vpa, _ := p["vpa"].(string)
		name, _ := p["creditor_name"].(string)
		amt := int64(num(p["amount_paise"]))
		if vpa != "" && amt > 0 {
			c.Body = "Opens your UPI app with the amount filled in."
			c.Actions = []Action{{Label: "Pay " + Rupees(amt), Primary: true, Type: Pay, VPA: vpa, Payee: name, AmountPaise: amt,
				Note: "Settle up", Done: "Settles here once the debit lands"}}
		} else {
			c.Body = "There's no UPI ID on file for " + orDash(name) + " yet."
		}
		c.Actions = append(c.Actions, Action{Label: "Later", Type: Snooze, Hours: 24, Done: "I'll show it again tomorrow", Clears: true})
		return []Card{c}
	case "context_proposed":
		id := int64(num(p["context_id"]))
		if id == 0 {
			break
		}
		name, _ := p["name"].(string)
		c.Tag, c.Title = "New plan?", it.Title
		c.Actions = []Action{
			{Label: "Yes, track it", Primary: true, Type: Call, Method: "POST", Path: fmt.Sprintf("/contexts/%d/confirm", id),
				Done: orDash(name) + " is on", Clears: true},
			{Label: "No", Type: Call, Method: "POST", Path: fmt.Sprintf("/contexts/%d/reject", id), Done: "Dropped", Clears: true},
		}
		return []Card{c}
	case "context_question":
		id := int64(num(p["context_id"]))
		name, _ := p["context_name"].(string)
		entries, _ := p["entries"].([]any)
		var out []Card
		for _, e := range entries {
			m, _ := e.(map[string]any)
			eid := int64(num(m["entry_id"]))
			if id == 0 || eid == 0 {
				continue
			}
			narr, _ := m["narration"].(string)
			date, _ := m["date"].(string)
			body := map[string]any{"entry_ids": []int64{eid}}
			path := fmt.Sprintf("/contexts/%d/tag", id)
			out = append(out, Card{ID: fmt.Sprintf("i:%d:%d", it.ID, eid), Kind: it.Kind, Tag: orDash(name), rank: rank, At: it.CreatedAt,
				Title: joinDot(Rupees(int64(num(m["amount_paise"]))), narr), Body: joinDot("Part of "+orDash(name)+"?", date),
				Actions: []Action{
					{Label: "Yes", Primary: true, Type: Call, Method: "POST", Path: path, Body: body, Done: "Added to " + orDash(name), Clears: true},
					{Label: "No", Type: Call, Method: "DELETE", Path: path, Body: body, Done: "Kept out of " + orDash(name), Clears: true},
				}})
		}
		if len(out) > 0 {
			return out
		}
	case "refund_overdue", "reimbursement_followup":
		if f, ok := p["follow_up"].(map[string]any); ok {
			subj, _ := f["subject"].(string)
			body, _ := f["body"].(string)
			if body != "" {
				to, _ := p["to"].(string)
				from, _ := p["send_from"].(string)
				c.Body = "A follow-up email is drafted. Open it in your mail app, check it and send it."
				if steps, ok := f["steps"].([]any); ok && len(steps) > 0 {
					c.Body += "\n\nIf that doesn't work:"
					for _, st := range steps {
						if s, ok := st.(string); ok {
							c.Body += "\n• " + s
						}
					}
				}
				c.Actions = []Action{emailAction("Write follow-up", to, from, subj, body),
					{Label: "Copy", Type: Copy, Text: strings.TrimSpace(subj + "\n\n" + body), Done: "Copied"}}
			}
		}
		c.Actions = append(c.Actions, dismiss(it.ID, "Got it", len(c.Actions) == 0))
		return []Card{c}
	case "digest":
		return []Card{digestCard(c, it.ID, p)}
	case "card_bill_due":
		// The warning before paying only the minimum, or after it (oblig.MinimumWarning).
		c.Body, _ = p["warning"].(string)
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		if st, _ := p["stage"].(string); st != "overdue" && st != "minimum_only" {
			c.Actions = append(c.Actions, Action{Label: "Remind me tomorrow", Type: Snooze, Hours: 24,
				Done: "I'll show it again tomorrow", Clears: true})
		}
		return []Card{c}
	case "reward_points_expiring":
		days := int(num(p["days_left"]))
		c.Body = "Redeem them in the bank's app or rewards site before they lapse."
		if days <= 1 {
			c.Body = "They lapse tomorrow. Redeem them in the bank's app or rewards site today."
		}
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		if days > 3 {
			c.Actions = append(c.Actions, Action{Label: "Remind me in 3 days", Type: Snooze, Hours: 72,
				Done: "I'll show it again in 3 days", Clears: true})
		}
		return []Card{c}
	case "money_request", "allowance_due":
		return []Card{requestCard(c, it, p)}
	case "money_request_answer":
		if n, _ := p["note"].(string); n != "" {
			c.Body = "“" + n + "”"
		}
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return []Card{c}
	case "staff_found", "staff_payday", "staff_payment", "staff_bonus":
		return []Card{staffCard(c, it, p)}
	case "loan_reminder", "loan_owed", "loan_found", "loan_confirm", "gift_confirm":
		return []Card{peopleCard(c, it, p)}
	case "forecast_short", "goal_found", "goal_checkin", "goal_reached":
		return []Card{planCard(c, it, p)}
	case "spend_jump", "spend_kudos":
		return []Card{spendCard(c, it, p)}
	case "splitwise_relink":
		c.Actions = []Action{{Label: "Link Splitwise", Primary: true, Type: LinkSplitwise}, dismiss(it.ID, "Not now", false)}
		return []Card{c}
	case "splitwise_expected":
		return []Card{expectedCard(c, it, p)}
	case "splitwise_unmatched":
		return []Card{unmatchedCard(c, it, p)}
	case "splitwise_split_differs":
		c.Body, _ = p["differs"].(string)
		if c.Body != "" {
			c.Body += ". Splitwise's split is what's booked; change it there if it's wrong."
		}
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return []Card{c}
	case "registry_prompt":
		return []Card{accountCard(c, it, p, env)}
	case "debit_card_paid_from":
		return []Card{paidFromCard(c, it, p)}
	case "agent_insight", "agent_question":
		return []Card{agentCard(it, c)}
	case "sip_missed", "dividend_check", "dividend_missing", "ipo_blocked", "ais_mismatch":
		if card, ok := incomeCard(c, it, p); ok {
			return []Card{card}
		}
	case "bill_found", "deadline_found":
		if id := int64(num(p["found_id"])); id > 0 {
			return []Card{foundCard(c, id, env)}
		}
	case "bill_due", "deadline_due":
		if due, _ := p["due_on"].(string); due != "" {
			c.Actions = []Action{dismiss(it.ID, "Got it", true), calendarAction(it.Title, due)}
			return []Card{c}
		}
	case "statement_locked", "statement_unmatched", "statement_unreadable":
		return []Card{statementCard(c, it, p)}
	case "funds_mismatch":
		// The funds account line by line, next to what the broker reported (Kairav 2026-12-17).
		if reg := int64(num(p["funds_registry_id"])); reg > 0 {
			c.Actions = []Action{{Label: "See the lines", Primary: true, Type: Open, Page: "funds", AccountID: reg},
				dismiss(it.ID, "Got it", false)}
			return []Card{c}
		}
	case "notice_unmatched":
		c.Body, _ = p["body"].(string)
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return []Card{c}
	case "trades_unconfirmed":
		c.Body, _ = p["body"].(string)
		if lines, ok := p["lines"].([]any); ok {
			for _, l := range lines {
				if s, ok := l.(string); ok {
					c.Body += "\n• " + s
				}
			}
		}
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return []Card{c}
	case "gmail_relink":
		c.Actions = []Action{{Label: "Sign in again", Primary: true, Type: LinkGmail, Body: map[string]any{"connection_id": p["connection_id"]}},
			dismiss(it.ID, "Not now", false)}
		return []Card{c}
	}
	c.Actions = []Action{dismiss(it.ID, "Got it", true)}
	return []Card{c}
}

// foundCard asks who pays a bill (or takes care of a deadline) found in mail, SMS or payments: one
// tap per member, "Not ours", and a reply in words.
func foundCard(c Card, id int64, env Env) Card {
	path := fmt.Sprintf("/found/%d", id)
	for _, m := range env.Members {
		label := m.Call()
		if m.ID == env.Me {
			label = "Me"
		}
		c.Actions = append(c.Actions, Action{Label: label, Primary: m.ID == env.Me, Type: Call, Method: "POST", Path: path + "/accept",
			Body: map[string]any{"member_id": m.ID}, Done: "Tracking it", Clears: true})
	}
	c.Actions = append(c.Actions, Action{Label: "Not ours", Type: Call, Method: "POST", Path: path + "/ignore", Done: "Won't ask again", Clears: true})
	c.Reply = &Reply{Method: "POST", Path: path + "/reply", Placeholder: "Who pays it? Or \"not ours\""}
	return c
}

// calendarAction puts a due date on the member's phone calendar (no Google access needed).
func calendarAction(title, due string) Action {
	return Action{Label: "Add to calendar", Type: Calendar, Text: title, Date: due, Note: "From Money agent", Done: "Opened your calendar"}
}

// tagFor is the short label above a card, and how soon it should be seen (lower first).
func tagFor(kind string) (string, int) {
	switch kind {
	case "settle_up":
		return "Settle up", 2
	case "money_request":
		return "Money request", 1
	case "allowance_due":
		return "To pay", 2
	case "money_request_answer":
		return "Your request", 3
	case "allowance_budget":
		return "Pocket money", 3
	case "card_bill_due":
		return "Card bill", 2
	case "reward_points_expiring":
		return "Reward points", 3
	case "bill_due", "bill_missed":
		return "Bill", 2
	case "bill_jump":
		return "Bill went up", 3
	case "advance_tax", "tax_harvest":
		return "Tax", 2
	case "deadline_due":
		return "Deadline", 2
	case "sip_missed":
		return "SIP", 2
	case "dividend_check", "dividend_missing":
		return "Dividend", 3
	case "ipo_blocked":
		return "IPO", 2
	case "ais_mismatch":
		return "AIS", 3
	case "bill_found":
		return "New bill?", 2
	case "deadline_found":
		return "Deadline?", 2
	case "refund_overdue":
		return "Refund", 3
	case "reimbursement_followup":
		return "Reimbursement", 3
	case "context_proposed":
		return "New plan?", 3
	case "context_question", "context_budget":
		return "Budget", 3
	case "subscription_alert":
		return "Subscription", 3
	case "float_low":
		return "Cash", 3
	case "staff_payday":
		return "Staff pay", 2
	case "loan_reminder", "loan_owed":
		return "Loan", 3
	case "loan_found", "loan_confirm":
		return "Loan?", 2
	case "gift_confirm":
		return "Gift?", 2
	case "forecast_short":
		return "Money ahead", 1
	case "spend_jump":
		return "Spending up", 3
	case "spend_kudos":
		return "Well done", 4
	case "goal_found":
		return "Save for it?", 3
	case "goal_checkin":
		return "Set aside", 3
	case "goal_reached":
		return "Goal", 3
	case "staff_found", "staff_payment", "staff_bonus":
		return "Staff", 3
	case "dictation_reminder":
		return "Reminder", 2
	case "details_overdue":
		return "Needs details", 3
	case "missing_transaction":
		return "Missing payment", 4
	case "splitwise_expected":
		return "Splitwise", 2
	case "splitwise_mismatch", "splitwise_relink", "splitwise_unmatched", "splitwise_split_differs":
		return "Splitwise", 4
	case "statement_locked", "statement_unmatched", "statement_unreadable":
		return "Statement", 4
	case "trades_unconfirmed", "notice_unmatched":
		return "Investments", 4
	case "gmail_relink":
		return "Email", 4
	case "model_ask", "model_promotion", "gate_disabled", "gate_widened":
		return "To approve", 4
	case "registry_prompt", "debit_card_paid_from":
		return "Account", 2
	case "agent_question":
		return "Question", 2
	case "shared_answer":
		return "Answered", 2
	case "agent_insight":
		return "Noticed", 3
	case "digest":
		return "Today", 5
	case "sync_error", "books_mismatch", "unsupported_currency":
		return "Check", 5
	}
	if strings.Contains(kind, "broker") || strings.Contains(kind, "holdings") || strings.Contains(kind, "funds") ||
		strings.Contains(kind, "cas") || strings.Contains(kind, "acquisition") || strings.Contains(kind, "payout") ||
		strings.Contains(kind, "settlement") || strings.Contains(kind, "instrument") {
		return "Investments", 4
	}
	return "For you", 5
}

// Short is an account name for people: "Expenses:Food:Dining" → "Food · Dining",
// "Assets:Bank:HDFC 4417" → "HDFC 4417".
func Short(name string) string {
	parts := strings.Split(name, ":")
	switch {
	case categorize.IsInvesting(name):
		parts = append([]string{"Investments"}, parts[2:]...)
	case parts[0] == "Expenses" || parts[0] == "Income":
		parts = parts[1:]
	case parts[0] == "Assets" || parts[0] == "Liabilities" || parts[0] == "Equity":
		return parts[len(parts)-1]
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	for i, p := range parts {
		parts[i] = splitCaps(p) // "PocketMoney" → "Pocket Money" (a name typed as words)
	}
	return strings.Join(parts, " · ")
}

// Rupees formats paise the Indian way, without paise when they're zero: ₹1,24,000.
func Rupees(p int64) string { return splitwise.Rupees(p) }

func joinDot(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, " · ")
}

func orDash(s string) string {
	if s == "" {
		return "them"
	}
	return s
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

// requestCard: a money request for its approver (approve and pay in one tap, or say no), or money
// to pay (an approved request or this period's pocket money). Paying opens the member's UPI app
// with the amount filled in; the debit SMS closes it. Words go to /money-requests/{id}/reply.
func requestCard(c Card, it InboxItem, p map[string]any) Card {
	id := int64(num(p["request_id"]))
	amt := int64(num(p["amount_paise"]))
	vpa, _ := p["vpa"].(string)
	who, _ := p["requester"].(string)
	purpose, _ := p["purpose"].(string)
	kind, _ := p["kind"].(string)
	if id == 0 || amt <= 0 {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return c
	}
	base := fmt.Sprintf("/money-requests/%d", id)
	pending := it.Kind == "money_request"
	if vpa != "" {
		c.Body = "Opens your UPI app with " + Rupees(amt) + " to " + orDash(who) + " filled in. It closes when the payment shows up."
		pay := Action{Label: "Pay " + Rupees(amt), Primary: true, Type: Pay, VPA: vpa, Payee: who, AmountPaise: amt,
			Note: purpose, Done: "Closes once the payment lands"}
		if pending {
			// The phone approves first (Method, Path), then opens the UPI app.
			pay.Label, pay.Method, pay.Path = "Approve & pay "+Rupees(amt), "POST", base+"/approve"
		}
		c.Actions = append(c.Actions, pay)
	} else {
		c.Body = "There's no UPI ID on file for " + orDash(who) + " yet: add one to their bank account to pay from here."
		if pending {
			c.Actions = append(c.Actions, Action{Label: "Approve", Primary: true, Type: Call, Method: "POST", Path: base + "/approve",
				Done: "Approved", Clears: true})
		}
	}
	c.Actions = append(c.Actions, Action{Label: "Paid in cash", Type: Call, Method: "POST", Path: base + "/paid",
		Body: map[string]any{"how": "cash"}, Done: "Marked paid", Clears: true})
	switch {
	case pending:
		c.Actions = append(c.Actions, Action{Label: "Say no", Type: Call, Method: "POST", Path: base + "/decline",
			Done: "Told " + orDash(who) + " no", Clears: true})
	case kind == "allowance":
		c.Actions = append(c.Actions, Action{Label: "Skip this time", Type: Call, Method: "POST", Path: base + "/cancel",
			Done: "Skipped", Clears: true})
	}
	ph := "Or say it: “ok but ₹1,500” or “no, …”"
	if !pending {
		ph = "Or say it: “paid in cash”"
	}
	c.Reply = &Reply{Method: "POST", Path: base + "/reply", Placeholder: ph}
	return c
}

// TaxRulesCard asks the admin to approve the tax rules that tax figures are waiting on. Nothing is
// approved from the card itself: it opens the investments and tax screen, where each rule is read
// with its source and approved one by one.
func TaxRulesCard(drafts int, at time.Time) Card {
	body := "Capital-gains and advance-tax figures stay blocked until you approve them, each with the law it comes from."
	return Card{ID: "tax_rules", Kind: "tax_rules", Tag: "To approve", At: at,
		Title: fmt.Sprintf("%d tax rule%s wait for your approval", drafts, map[bool]string{true: "", false: "s"}[drafts == 1]),
		Body:  body, Actions: []Action{{Label: "Review rules", Primary: true, Type: Open, Page: "invest"}}}
}

// expectedCard: a split payment with no Splitwise expense after a few days. "Add to Splitwise"
// creates the draft shown in the body (the tap is the member's confirmation), "It's …" matches it
// to an unmatched Splitwise expense near it, "Not splitting" takes the split off.
func expectedCard(c Card, it InboxItem, p map[string]any) Card {
	entry := int64(num(p["entry_id"]))
	if entry == 0 {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return c
	}
	base := fmt.Sprintf("/txn/%d/splitwise", entry)
	d, _ := p["draft"].(map[string]any)
	ready, _ := d["ready"].(bool)
	summary, _ := d["summary"].(string)
	group, _ := d["group_name"].(string)
	var unresolved []string
	if us, ok := d["unresolved"].([]any); ok {
		for _, u := range us {
			if s, ok := u.(string); ok {
				unresolved = append(unresolved, s)
			}
		}
	}
	switch {
	case ready:
		c.Body = "Add it as: " + summary
		if group != "" {
			c.Body += " (in " + group + ")"
		}
		c.Body += "."
		c.Actions = append(c.Actions, Action{Label: "Add to Splitwise", Primary: true, Type: Call, Method: "POST", Path: base + "/add",
			Done: "Added to Splitwise", Clears: true})
	case len(unresolved) > 0:
		verb := " isn't"
		if len(unresolved) > 1 {
			verb = " aren't"
		}
		c.Body = strings.Join(unresolved, ", ") + verb + " among your Splitwise friends, so it can't be added from here."
	default:
		c.Body = "Add it on Splitwise, or match it to an expense that's there."
	}
	if near, ok := p["nearby"].([]any); ok {
		for i, n := range near {
			if i == 2 {
				break
			}
			m, _ := n.(map[string]any)
			id := int64(num(m["splitwise_link_id"]))
			desc, _ := m["description"].(string)
			if id == 0 {
				continue
			}
			c.Actions = append(c.Actions, Action{Label: "It's “" + shorten(desc, 24) + "” " + Rupees(int64(num(m["amount_paise"]))),
				Primary: !ready && i == 0, Type: Call, Method: "POST", Path: base + "/match", Body: map[string]any{"splitwise_link_id": id},
				Done: "Matched to Splitwise", Clears: true})
		}
	}
	c.Actions = append(c.Actions,
		Action{Label: "Not splitting", Type: Call, Method: "POST", Path: base + "/not-split", Done: "Not split: it's all yours", Clears: true},
		Action{Label: "Later", Type: Snooze, Hours: 48, Done: "I'll ask again in 2 days", Clears: true})
	return c
}

// unmatchedCard: a Splitwise expense or settle-up no bank payment matched. Each likely payment is
// one tap ("It's UPI/ROHAN on 21 Nov"); an unanswered payment card is filed as the settle-up.
func unmatchedCard(c Card, it InboxItem, p map[string]any) Card {
	link := int64(num(p["splitwise_link_id"]))
	if cs, ok := p["candidates"].([]any); ok && link > 0 {
		path := fmt.Sprintf("/splitwise/items/%d/match", link)
		for _, x := range cs {
			if len(c.Actions) == 2 {
				break
			}
			m, _ := x.(map[string]any)
			narr, _ := m["narration"].(string)
			date, _ := m["date"].(string)
			label := "It's " + shorten(narr, 22)
			if t, err := time.Parse("2006-01-02", date); err == nil {
				label += " on " + t.Format("2 Jan")
			}
			var body map[string]any
			switch {
			case num(m["entry_id"]) > 0:
				body = map[string]any{"entry_id": int64(num(m["entry_id"]))}
			case num(m["proposal_id"]) > 0:
				body = map[string]any{"proposal_id": int64(num(m["proposal_id"]))}
			default:
				continue
			}
			c.Actions = append(c.Actions, Action{Label: label, Primary: len(c.Actions) == 0, Type: Call, Method: "POST", Path: path,
				Body: body, Done: "Matched", Clears: true})
		}
	}
	if len(c.Actions) > 0 {
		c.Body = "Which payment was it?"
		c.Actions = append(c.Actions, dismiss(it.ID, "None of these", false))
	} else {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
	}
	return c
}

func shorten(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n-1])) + "…"
	}
	return s
}

// incomeCard: SIPs, dividends, IPO money and AIS differences (N3), each with its taps.
func incomeCard(c Card, it InboxItem, p map[string]any) (Card, bool) {
	c.Body, _ = p["body"].(string)
	switch it.Kind {
	case "sip_missed":
		id := int64(num(p["sip_id"]))
		due, _ := p["due_on"].(string)
		if id == 0 {
			return c, false
		}
		path := fmt.Sprintf("/invest/sips/%d", id)
		c.Actions = []Action{dismiss(it.ID, "Got it", true),
			{Label: "It went through", Type: Call, Method: "POST", Path: path + "/paid", Body: map[string]any{"due_on": due}, Done: "Noted as paid", Clears: true},
			{Label: "SIP stopped", Type: Call, Method: "POST", Path: path + "/stop", Done: "I won't expect it", Clears: true}}
	case "dividend_check":
		id := int64(num(p["dividend_id"]))
		if id == 0 {
			return c, false
		}
		path := fmt.Sprintf("/invest/dividends/%d", id)
		c.Actions = []Action{{Label: "Yes, a dividend", Primary: true, Type: Call, Method: "POST", Path: path + "/yes", Done: "Booked as dividend income", Clears: true},
			{Label: "No", Type: Call, Method: "POST", Path: path + "/no", Done: "Left as it was", Clears: true}}
	case "dividend_missing":
		id := int64(num(p["dividend_id"]))
		if id == 0 {
			return c, false
		}
		c.Actions = []Action{dismiss(it.ID, "Got it", true),
			{Label: "Not due to me", Type: Call, Method: "POST", Path: fmt.Sprintf("/invest/dividends/%d/not-mine", id), Done: "Won't expect it", Clears: true}}
	case "ipo_blocked":
		id := int64(num(p["ipo_id"]))
		if id == 0 {
			return c, false
		}
		path := fmt.Sprintf("/invest/ipos/%d", id)
		c.Actions = []Action{{Label: "It's released", Primary: true, Type: Call, Method: "POST", Path: path + "/released", Done: "Noted", Clears: true},
			{Label: "Remind me in 2 days", Type: Snooze, Hours: 48, Done: "I'll show it again in 2 days", Clears: true}}
		if st, _ := p["stage"].(string); st == "quiet" {
			c.Actions = append(c.Actions, Action{Label: "I withdrew it", Type: Call, Method: "POST", Path: path + "/withdrawn", Done: "Noted", Clears: true})
		}
	case "ais_mismatch":
		id := int64(num(p["check_id"]))
		if id == 0 {
			return c, false
		}
		path := fmt.Sprintf("/tax/ais/checks/%d", id)
		c.Actions = []Action{{Label: "AIS is right", Type: Call, Method: "POST", Path: path, Body: map[string]any{"right": "ais"}, Done: "The return uses the AIS figure", Clears: true},
			{Label: "My books are right", Type: Call, Method: "POST", Path: path, Body: map[string]any{"right": "ours"}, Done: "Give feedback on the AIS on the tax portal", Clears: true},
			{Label: "Open investments", Type: Open, Page: "invest"}}
	default:
		return c, false
	}
	return c, true
}

// splitCaps puts a space where a lower-case letter meets a capital: "PocketMoney" → "Pocket Money".
func splitCaps(c string) string {
	return strings.ReplaceAll(categorize.Words(strings.ReplaceAll(c, "-", "\x00")), "\x00", "-")
}

var istZone = time.FixedZone("IST", 5*3600+1800)

// mailLine says when the mail came and to which address (Kairav 2026-12-17): "Received 4 Dec 2026,
// 9:28 PM on kns@example.com (inv@example.com mailbox)". The fields are added by the home query
// from the mail itself (mail_sent_at, mail_to, mailbox).
func mailLine(p map[string]any) string {
	at, _ := p["mail_sent_at"].(string)
	to, _ := p["mail_to"].(string)
	box, _ := p["mailbox"].(string)
	line := "Received"
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil && !t.IsZero() {
		line += " " + t.In(istZone).Format("2 Jan 2006, 3:04 PM")
	}
	switch {
	case to != "" && box != "" && !strings.EqualFold(to, box):
		line += " on " + to + " (" + box + " mailbox)"
	case to != "":
		line += " on " + to
	case box != "":
		line += " on " + box
	}
	if line == "Received" {
		return ""
	}
	return line
}

// statementCard: an emailed statement, CAS, contract note or funds statement the intake couldn't
// import on its own. The body says which mail it was (sender, subject, file) and why. A locked one
// takes the password in the reply box (or "Add my details" builds it); an unmatched one offers one
// chip per account it could be for, or "Add the account" when there is none to pick.
func statementCard(c Card, it InboxItem, p map[string]any) Card {
	id := int64(num(p["attachment_id"]))
	from, _ := p["from"].(string)
	subject, _ := p["subject"].(string)
	file, _ := p["file_name"].(string)
	reason, _ := p["reason"].(string)
	hint, _ := p["password_hint"].(string)
	var lines []string
	if who := senderLabel(from); who != "" {
		lines = append(lines, "From "+who)
	}
	if subject != "" {
		lines = append(lines, "“"+subject+"”")
	}
	if file != "" {
		lines = append(lines, "File: "+file)
	}
	head := strings.Join(lines, " · ")
	if mail := mailLine(p); mail != "" {
		head += "\n" + mail
	}
	path := fmt.Sprintf("/email/attachments/%d/import", id)
	switch it.Kind {
	case "statement_locked":
		body := head
		if hint != "" {
			body += "\n\nThe email says: " + hint
		}
		body += "\n\nNone of the passwords built from your saved details opened it. Type the password below, or check your details (bank customer IDs go there too)."
		c.Body = strings.TrimSpace(body)
		c.Actions = []Action{{Label: "Check my details", Type: Open, Page: "details"}, dismiss(it.ID, "Skip this file", false)}
		if id > 0 {
			c.Reply = &Reply{Method: "POST", Path: fmt.Sprintf("/email/attachments/%d/reply", id), Placeholder: "Type the PDF's password",
				Secret: true, Remember: "Remember it for statements from this sender"}
		}
	case "statement_unmatched":
		c.Body = strings.TrimSpace(head + "\n\n" + plainReason(reason))
		cands, _ := p["candidates"].([]any)
		for _, x := range cands {
			m, _ := x.(map[string]any)
			reg := int64(num(m["registry_id"]))
			if reg == 0 || id == 0 {
				continue
			}
			inst, _ := m["institution"].(string)
			kind, _ := m["kind"].(string)
			last4, _ := m["last4"].(string)
			label := strings.TrimSpace(inst + " " + kind)
			if last4 != "" {
				label += " ··" + last4
			}
			c.Actions = append(c.Actions, Action{Label: label, Type: Call, Method: "POST", Path: path,
				Body: map[string]any{"account_id": reg}, Done: "Importing it", Clears: true})
		}
		if len(c.Actions) == 0 {
			c.Body += "\n\nNo account on file fits it. Add the account, then tap Try again."
			c.Actions = append(c.Actions, Action{Label: "Add the account", Primary: true, Type: Open, Page: "accounts"})
			if id > 0 {
				c.Actions = append(c.Actions, Action{Label: "Try again", Type: Call, Method: "POST", Path: path, Body: map[string]any{},
					Done: "Tried again", Clears: true})
			}
		} else if len(c.Actions) == 1 {
			c.Actions[0].Primary = true
		}
		c.Actions = append(c.Actions, dismiss(it.ID, "Not ours", false))
	default: // statement_unreadable
		c.Body = strings.TrimSpace(head + "\n\n" + plainReason(reason))
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
	}
	return c
}

// senderLabel: "HDFC Bank <alerts@hdfcbank.net>" → "HDFC Bank", a bare address stays as it is.
func senderLabel(from string) string {
	from = strings.TrimSpace(from)
	if i := strings.Index(from, "<"); i > 0 {
		if name := strings.Trim(strings.TrimSpace(from[:i]), "\""); name != "" {
			return name
		}
	}
	return strings.Trim(from, "<>")
}

// plainReason turns the intake's reason into a sentence for people.
func plainReason(r string) string {
	if r == "" {
		return ""
	}
	r = strings.ToUpper(r[:1]) + r[1:]
	if !strings.HasSuffix(r, ".") {
		r += "."
	}
	return r
}

// digestCard: the day's roll-up of payments still waiting for a category. They can be from any day
// (a late alert, a mailbox read again), so the card names each with its date and opens it.
func digestCard(c Card, id int64, p map[string]any) Card {
	items, _ := p["items"].([]any)
	type item struct {
		pid, paise int64
		label      string
	}
	var all []item
	var total int64
	for _, x := range items {
		m, _ := x.(map[string]any)
		pid := int64(num(m["proposal_id"]))
		if pid == 0 {
			continue
		}
		amt := int64(num(m["amount_paise"]))
		if d, _ := m["direction"].(string); d == "debit" {
			total += amt
		}
		label := Rupees(amt)
		if cp, _ := m["counterparty"].(string); strings.TrimSpace(cp) != "" {
			label += " at " + strings.TrimSpace(cp)
		}
		if at, _ := m["occurred_at"].(string); at != "" {
			if t, err := time.Parse(time.RFC3339, at); err == nil {
				label += " on " + t.In(istZone).Format("2 Jan 2006")
			}
		}
		all = append(all, item{pid, amt, label})
	}
	c.Actions = nil
	switch len(all) {
	case 0:
		c.Actions = []Action{dismiss(id, "Got it", true)}
		return c
	case 1:
		c.Title = "Still needs a category: " + all[0].label
		c.Body = "Open it to pick one, or reply on its own card with what it was."
	default:
		c.Title = fmt.Sprintf("%d payments still need a category (%s spent)", len(all), Rupees(total))
		var lines []string
		for i, it := range all {
			if i == 5 {
				lines = append(lines, fmt.Sprintf("and %d more", len(all)-5))
				break
			}
			lines = append(lines, "• "+it.label)
		}
		c.Body = strings.Join(lines, "\n") + "\n\nEach is also a card of its own. Open one to pick a category."
	}
	for i, it := range all {
		if i == 3 {
			break
		}
		label := "Open it"
		if len(all) > 1 {
			label = "Open " + Rupees(it.paise)
		}
		c.Actions = append(c.Actions, Action{Label: label, Primary: i == 0, Type: Open, Page: "payment", ProposalID: it.pid})
	}
	c.Actions = append(c.Actions, dismiss(id, "Got it", false))
	return c
}
