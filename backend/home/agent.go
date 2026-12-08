package home

import (
	"encoding/json"
	"fmt"
)

// agentCard draws a card the agent wrote (agent_insight, agent_question). A question's options are
// one tap each; any card can also be answered in words at the same path.
func agentCard(it InboxItem, c Card) Card {
	var p struct {
		Body    string   `json:"body"`
		Options []string `json:"options"`
		// Draft: an email the card offers to open in the phone's mail app (backend/drafts).
		Draft *struct {
			Label   string `json:"label"`
			To      string `json:"to"`
			From    string `json:"from"`
			Subject string `json:"subject"`
			Body    string `json:"body"`
		} `json:"draft"`
	}
	_ = json.Unmarshal(it.Payload, &p)
	c.Body = p.Body
	path := fmt.Sprintf("/agent/cards/%d/reply", it.ID)
	c.Actions = nil
	if d := p.Draft; d != nil && d.Body != "" {
		c.Actions = append(c.Actions, emailAction(d.Label, d.To, d.From, d.Subject, d.Body))
	}
	for i, o := range p.Options {
		c.Actions = append(c.Actions, Action{Label: o, Primary: i == 0 && p.Draft == nil, Type: Call, Method: "POST", Path: path,
			Body: map[string]any{"option": o}, Done: "Thanks", Clears: true})
	}
	label := "Got it"
	if p.Draft != nil && it.Kind == "agent_insight" {
		label = "Done"
	}
	if it.Kind == "agent_question" {
		label = "Not now"
	}
	c.Actions = append(c.Actions, dismiss(it.ID, label, len(c.Actions) == 0))
	c.Reply = &Reply{Method: "POST", Path: path, Placeholder: "Or answer in your own words"}
	return c
}
