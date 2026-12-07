package home

import (
	"fmt"
	"strings"
)

// staffCard: cards about domestic staff (backend/staff). Each asks one thing with one-tap answers
// and takes words ("paid 7,500", "advance 2000", "2 days leave") at /staff/{id}/reply.
func staffCard(c Card, it InboxItem, p map[string]any) Card {
	id := int64(num(p["staff_id"]))
	name, _ := p["name"].(string)
	if id == 0 {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
		return c
	}
	base := fmt.Sprintf("/staff/%d", id)
	call := func(label, path string, body any, done string, primary bool) Action {
		return Action{Label: label, Primary: primary, Type: Call, Method: "POST", Path: path, Body: body, Done: done, Clears: true}
	}
	reply := func(ph string) *Reply { return &Reply{Method: "POST", Path: base + "/reply", Placeholder: ph} }
	switch it.Kind {
	case "staff_found":
		c.Body = "Same payee, about the same amount, every month. Tell me what they do and I'll keep their pay, advances and leave."
		for i, r := range []string{"cook", "driver", "help"} {
			c.Actions = append(c.Actions, call(strings.ToUpper(r[:1])+r[1:], base+"/confirm", map[string]any{"role": r}, "Added "+orDash(name), i == 0))
		}
		c.Actions = append(c.Actions, call("Not staff", base+"/dismiss", nil, "I won't ask again", false))
		c.Reply = reply("Or say it: “our nanny”, “she cleans, pays on 5th”")
	case "staff_payday":
		net := int64(num(p["net_paise"]))
		period, _ := p["period"].(string)
		var parts []string
		if v := int64(num(p["salary_paise"])); v > 0 {
			parts = append(parts, Rupees(v)+" salary")
		}
		if v := int64(num(p["leave_cut_paise"])); v > 0 {
			parts = append(parts, fmt.Sprintf("− %s for %g days off", Rupees(v), num(p["leave_days"])))
		} else if d := num(p["leave_days"]); d > 0 {
			parts = append(parts, fmt.Sprintf("%g days off this month", d))
		}
		if v := int64(num(p["recover_paise"])); v > 0 {
			parts = append(parts, "− "+Rupees(v)+" advance back")
		}
		if v := int64(num(p["bonus_paise"])); v > 0 {
			parts = append(parts, "+ "+Rupees(v)+" bonus")
		}
		c.Body = strings.Join(parts, " ")
		c.Actions = append(c.Actions, call("Paid "+Rupees(net)+" cash", base+"/events",
			map[string]any{"kind": "salary", "amount_paise": net, "how": "cash", "period": period}, "Recorded", true))
		if vpa, _ := p["vpa"].(string); vpa != "" {
			c.Actions = append(c.Actions, Action{Label: "Pay by UPI", Type: Pay, VPA: vpa, Payee: name, AmountPaise: net,
				Note: "Salary " + period, Done: "Closes once the payment lands"})
		}
		c.Actions = append(c.Actions, dismiss(it.ID, "Not yet", false))
		c.Reply = reply("Or say it: “paid 7,500”, “2 days leave”, “advance 1000”")
	case "staff_payment":
		eid := int64(num(p["event_id"]))
		path := fmt.Sprintf("/staff/events/%d/sort", eid)
		kinds := []string{"Salary", "Advance", "Bonus", "Other"}
		if paid, _ := p["salary_paid"].(bool); paid {
			kinds = []string{"Advance", "Bonus", "Salary", "Other"}
		}
		for i, k := range kinds {
			c.Actions = append(c.Actions, call(k, path, map[string]any{"kind": strings.ToLower(k)}, "Filed as "+strings.ToLower(k), i == 0))
		}
		c.Reply = reply("Or say it: “advance, take it back over 2 months”")
	case "staff_bonus":
		amt := int64(num(p["amount_paise"]))
		why, _ := p["why"].(string)
		if why != "" {
			c.Body = Rupees(amt) + " is " + why + "."
		}
		c.Actions = append(c.Actions,
			call("Gave "+Rupees(amt)+" cash", base+"/events", map[string]any{"kind": "bonus", "amount_paise": amt, "how": "cash"}, "Recorded", true),
			call("Add to next salary", base+"/events", map[string]any{"kind": "bonus", "amount_paise": amt, "how": "later"}, "Added to the next pay", false),
			dismiss(it.ID, "No bonus", false))
		c.Reply = reply("Or say it: “bonus 5000”, “paid by UPI”")
	}
	return c
}
