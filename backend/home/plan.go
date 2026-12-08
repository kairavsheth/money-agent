package home

import (
	"fmt"
	"strings"
	"time"
)

// planCard: the cash-flow forecast and goals cards (backend/plan). Each offers only the taps the
// system is sure of, and takes words for anything else.
func planCard(c Card, it InboxItem, p map[string]any) Card {
	open := Action{Label: "See the forecast", Type: Open, Page: "ahead"}
	switch it.Kind {
	case "forecast_short":
		var parts []string
		if due, ok := p["due"].([]any); ok {
			for _, d := range due {
				m, _ := d.(map[string]any)
				label, _ := m["label"].(string)
				parts = append(parts, label+" "+Rupees(int64(num(m["amount_paise"])))+" "+shortDay(str(m["on"])))
			}
		}
		if len(parts) > 0 {
			c.Body = "Going out before then: " + joinList(parts) + "."
		}
		if n, ok := p["next_in"].(map[string]any); ok {
			c.Body = strings.TrimSpace(c.Body + " " + fmt.Sprintf("%s %s expected around %s.", str(n["label"]), Rupees(int64(num(n["amount_paise"]))), shortDay(str(n["on"]))))
		}
		open.Primary = true
		c.Actions = []Action{open, dismiss(it.ID, "Got it", false),
			{Label: "Remind me in 3 days", Type: Snooze, Hours: 72, Done: "I'll show it again in 3 days", Clears: true}}
		c.Reply = &Reply{Method: "POST", Path: "/forecast/reply", Placeholder: "What's off? “rent is already paid”"}
	case "goal_found":
		id := int64(num(p["goal_id"]))
		if id == 0 {
			break
		}
		base := fmt.Sprintf("/goals/%d", id)
		if why, _ := p["why"].(string); why != "" {
			c.Body = "Found from " + why + ". Nothing moves: you set money aside, I keep count."
		}
		c.Actions = []Action{
			{Label: "Yes, " + Rupees(int64(num(p["monthly_paise"]))) + " a month", Primary: true, Type: Call, Method: "POST", Path: base + "/accept",
				Done: "Saving for " + str(p["name"]), Clears: true},
			{Label: "Not needed", Type: Call, Method: "POST", Path: base + "/dismiss", Done: "I won't ask again", Clears: true},
		}
		c.Reply = &Reply{Method: "POST", Path: base + "/reply", Placeholder: "Or say it: “the premium is 21,000”"}
	case "goal_checkin":
		id := int64(num(p["goal_id"]))
		amt := int64(num(p["amount_paise"]))
		if id == 0 || amt <= 0 {
			break
		}
		base := fmt.Sprintf("/goals/%d", id)
		c.Body = fmt.Sprintf("%s of %s saved", Rupees(int64(num(p["saved_paise"]))), Rupees(int64(num(p["target_paise"]))))
		if due := str(p["due_on"]); due != "" {
			c.Body += " for " + shortDay(due)
		}
		if acct := str(p["account"]); acct != "" {
			c.Body += ". Money moved into " + acct + " counts by itself"
		}
		c.Actions = []Action{
			{Label: "Set aside " + Rupees(amt), Primary: true, Type: Call, Method: "POST", Path: base + "/contribute",
				Body: map[string]any{"amount_paise": amt}, Done: "Noted", Clears: true},
			{Label: "Skip this month", Type: Call, Method: "POST", Path: base + "/skip", Done: "Skipped", Clears: true},
		}
		c.Reply = &Reply{Method: "POST", Path: base + "/reply", Placeholder: "Or say it: “put 3,000”"}
	case "goal_reached":
		c.Body = "Well done. Close it once the money is spent, or raise the target."
		c.Actions = []Action{dismiss(it.ID, "Got it", true), open}
	}
	if len(c.Actions) == 0 {
		c.Actions = []Action{dismiss(it.ID, "Got it", true)}
	}
	return c
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func shortDay(iso string) string {
	if t, err := time.Parse("2006-01-02", iso); err == nil {
		return t.Format("2 Jan")
	}
	return iso
}

func joinList(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	}
	out := xs[0]
	for _, x := range xs[1 : len(xs)-1] {
		out += ", " + x
	}
	return out + " and " + xs[len(xs)-1]
}
