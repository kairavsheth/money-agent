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
	}
	_ = json.Unmarshal(it.Payload, &p)
	c.Body = p.Body
	path := fmt.Sprintf("/agent/cards/%d/reply", it.ID)
	c.Actions = nil
	for i, o := range p.Options {
		c.Actions = append(c.Actions, Action{Label: o, Primary: i == 0, Type: Call, Method: "POST", Path: path,
			Body: map[string]any{"option": o}, Done: "Thanks", Clears: true})
	}
	label := "Got it"
	if it.Kind == "agent_question" {
		label = "Not now"
	}
	c.Actions = append(c.Actions, dismiss(it.ID, label, len(c.Actions) == 0))
	c.Reply = &Reply{Method: "POST", Path: path, Placeholder: "Or answer in your own words"}
	return c
}
