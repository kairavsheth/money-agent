package home

import (
	"fmt"
	"strings"
)

// Share opens the phone's share sheet with Text (a message the member sends themselves, in the app
// they choose). Nothing is sent from here.
const Share = "share"

// peopleCard: cards about loans with people (backend/people). Each offers one-tap answers and takes
// words at /people/reply ("he paid 2000 in cash", "let it go", "remind me next month").
func peopleCard(c Card, it InboxItem, p map[string]any) Card {
	person, _ := p["person"].(string)
	amt := int64(num(p["amount_paise"]))
	first := strings.Fields(person + " ")[0]
	call := func(label, path string, body map[string]any, done string, primary bool) Action {
		return Action{Label: label, Primary: primary, Type: Call, Method: "POST", Path: path, Body: body, Done: done, Clears: true}
	}
	with := func(extra map[string]any) map[string]any {
		b := map[string]any{"person": person, "item_id": it.ID}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	reply := &Reply{Method: "POST", Path: fmt.Sprintf("/people/cards/%d/reply", it.ID)}
	if person == "" && it.Kind != "loan_confirm" && it.Kind != "gift_confirm" {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return c
	}
	switch it.Kind {
	case "loan_reminder":
		c.Body = "Nothing back from " + first + " in your bank alerts yet."
		if sw := int64(num(p["splitwise_paise"])); sw != 0 {
			c.Body += " Their Splitwise balance is separate and isn't counted here."
		}
		if msg, _ := p["message"].(string); msg != "" {
			c.Actions = append(c.Actions, Action{Label: "Send a reminder", Primary: true, Type: Share, Text: msg,
				Done: "Pick the app to send it in"})
		}
		c.Actions = append(c.Actions,
			call("Paid in cash", "/people/loans", with(map[string]any{"kind": "repaid_to_me", "how": "cash", "amount_paise": amt}),
				"Marked paid back", len(c.Actions) == 0),
			call("Let it go", "/people/forgive", with(nil), "Counted as a gift to "+first, false),
			call("Next month", "/people/later", with(map[string]any{"direction": "lent"}), "I'll ask again in a month", false))
		reply.Placeholder = "Or say it: “paid 2000 in cash”, “let it go”, “ask in March”"
		c.Reply = reply
	case "loan_owed":
		vpa, _ := p["vpa"].(string)
		if vpa != "" {
			c.Body = "Opens your UPI app with " + Rupees(amt) + " to " + first + " filled in. It closes when the payment shows up."
			c.Actions = append(c.Actions, Action{Label: "Pay " + Rupees(amt), Primary: true, Type: Pay, VPA: vpa, Payee: person,
				AmountPaise: amt, Note: "Paying back", Done: "Closes once the payment lands"})
		} else {
			c.Body = "When you pay " + first + " back, the payment closes it."
		}
		c.Actions = append(c.Actions,
			call("Paid in cash", "/people/loans", with(map[string]any{"kind": "repaid_by_me", "how": "cash", "amount_paise": amt}),
				"Marked paid back", vpa == ""),
			call("Next month", "/people/later", with(map[string]any{"direction": "borrowed"}), "I'll ask again in a month", false))
		reply.Placeholder = "Or say it: “paid 2000 in cash”, “ask in March”"
		c.Reply = reply
	case "loan_found":
		on, _ := p["debit_on"].(string)
		c.Body = "Was the " + on + " payment a loan " + first + " paid back?"
		c.Actions = []Action{
			call("Yes, a loan", fmt.Sprintf("/people/found/%d/loan", it.ID), nil, "Filed both as a loan to "+first+", paid back", true),
			dismiss(it.ID, "No", false),
		}
	case "gift_confirm":
		c.Body = "Records it from your cash, so it shows in History. Nothing moves until you say so."
		if d, _ := p["direction"].(string); d == "received" {
			c.Body = "Records it into your cash, so it shows in History. Nothing moves until you say so."
		}
		c.Actions = []Action{
			call("Record it", fmt.Sprintf("/people/confirm/%d", it.ID), nil, "Recorded", true),
			dismiss(it.ID, "No", false),
		}
	case "loan_confirm":
		c.Body = "Nothing moves until you say so."
		c.Actions = []Action{
			call("Record it", fmt.Sprintf("/people/confirm/%d", it.ID), nil, "Recorded", true),
			dismiss(it.ID, "No", false),
		}
	default:
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
	}
	return c
}
