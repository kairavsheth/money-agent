package home

import (
	"fmt"
)

// spendCard: spending analytics cards (backend/spending). spend_jump asks the member to look at a
// category (or all spends) running above usual; spend_kudos says spends fell or a category is back
// to usual. Figures and the trend come from the payload, worked out in code; words go to Ask.
func spendCard(c Card, it InboxItem, p map[string]any) Card {
	period, _ := p["period"].(string)
	group, _ := p["group"].(string)
	name, _ := p["name"].(string)
	paise, usual := int64(num(p["paise"])), int64(num(p["usual_paise"]))
	change, _ := p["change"].(string)
	this, per := "This week", "a week"
	if period == "month" {
		this, per = "This month", "a month"
	}
	if group == "" {
		this = "Spent"
	}
	see := Action{Label: "See spending", Type: Open, Page: "spending"}
	switch it.Kind {
	case "spend_jump":
		switch {
		case change == "new":
			c.Body = fmt.Sprintf("%s on %s in the last 7 days, where there's usually nothing. Worth a look?", Rupees(paise), name)
		case group == "":
			c.Body = fmt.Sprintf("%s against a usual %s %s, not counting obligations like bills, rent, EMIs and SIPs. Here's where it went up.",
				Rupees(paise), Rupees(usual), per)
		default:
			c.Body = fmt.Sprintf("%s in the last 7 days against a usual %s %s. Have a look at what changed and keep an eye on it.",
				Rupees(paise), Rupees(usual), per)
		}
		see.Label, see.Primary = "See what changed", true
		c.Actions = []Action{see,
			{Label: "It's expected", Type: Call, Method: "POST", Path: "/spending/quiet", Body: map[string]any{"group": group},
				Done: "I won't flag it for a month", Clears: true}}
		if group != "" && group != "Expenses:Uncategorized" && group != "Expenses:Splitwise" {
			c.Actions = append(c.Actions, Action{Label: "It's an obligation", Type: Call, Method: "POST", Path: "/spending/classes",
				Body: map[string]any{"category": group, "class": "obligation"}, Done: name + " now counts as an obligation", Clears: true})
		}
	case "spend_kudos":
		switch {
		case change == "back":
			c.Body = fmt.Sprintf("%s in the last 7 days, at or under your usual %s %s. Nice.", Rupees(paise), Rupees(usual), per)
		default:
			c.Body = fmt.Sprintf("%s against a usual %s %s: %s less. Keep it going.", Rupees(paise), Rupees(usual), per, Rupees(usual-paise))
		}
		c.Actions = []Action{dismiss(it.ID, "Thanks", true), see}
	}
	var items []BlockItem
	if paise != 0 || usual != 0 {
		tone := "warn"
		if it.Kind == "spend_kudos" {
			tone = "good"
		}
		items = append(items, BlockItem{Label: this, Paise: &paise, Tone: tone}, Paise("Usually", usual))
		c.Blocks = append(c.Blocks, Block{Type: "amounts", Items: items})
	}
	if lines, ok := p["lines"].([]any); ok && len(lines) > 0 {
		var cmp []BlockItem
		for _, l := range lines {
			m, _ := l.(map[string]any)
			v, u := int64(num(m["paise"])), int64(num(m["usual_paise"]))
			tone := "good"
			if v > u {
				tone = "warn"
			}
			cmp = append(cmp, BlockItem{Label: str(m["name"]), Paise: &v, Tone: tone})
		}
		c.Blocks = append(c.Blocks, Block{Type: "compare", Items: cmp})
	}
	if tr, ok := p["trend"].([]any); ok && len(tr) > 2 {
		var pts []int64
		for _, v := range tr {
			pts = append(pts, int64(num(v)))
		}
		c.Blocks = append(c.Blocks, Block{Type: "sparkline", Points: pts})
	}
	if big, ok := p["biggest"].([]any); ok && len(big) > 0 {
		var rows []BlockItem
		for _, b := range big {
			m, _ := b.(map[string]any)
			v := int64(num(m["paise"]))
			rows = append(rows, BlockItem{Label: str(m["label"]), Paise: &v, Date: str(m["date"]), EntryID: int64(num(m["entry_id"]))})
		}
		c.Blocks = append(c.Blocks, Block{Type: "rows", Items: rows})
	}
	return c
}
