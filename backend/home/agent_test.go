package home

import (
	"testing"
	"time"
)

func TestAgentCards(t *testing.T) {
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	cards := Cards(nil, []InboxItem{
		{ID: 20, Kind: "agent_question", Title: "Netflix went up to ₹799", CreatedAt: now,
			Payload: []byte(`{"body":"It was ₹649. Did you change plans?","options":["Yes, I upgraded","No, check it"],"key":"price:1"}`)},
		{ID: 21, Kind: "agent_insight", Title: "Your week", CreatedAt: now, Payload: []byte(`{"body":"Food was up.","key":"weekly:x"}`)},
	}, nil, 1)
	if len(cards) != 2 || cards[0].ID != "i:20" || cards[0].Tag != "Question" || cards[1].Tag != "Noticed" {
		t.Fatalf("%+v", cards)
	}
	q := cards[0]
	if q.Body != "It was ₹649. Did you change plans?" || len(q.Actions) != 3 {
		t.Fatalf("%+v", q)
	}
	a := q.Actions[0]
	if a.Label != "Yes, I upgraded" || !a.Primary || a.Path != "/agent/cards/20/reply" || a.Body.(map[string]any)["option"] != "Yes, I upgraded" || !a.Clears {
		t.Fatalf("option %+v", a)
	}
	if q.Actions[2].Label != "Not now" || q.Actions[2].Path != "/inbox/20/dismiss" {
		t.Fatalf("dismiss %+v", q.Actions[2])
	}
	if q.Reply == nil || q.Reply.Path != "/agent/cards/20/reply" {
		t.Fatalf("reply %+v", q.Reply)
	}
	if in := cards[1]; len(in.Actions) != 1 || in.Actions[0].Label != "Got it" || !in.Actions[0].Primary {
		t.Fatalf("insight %+v", in)
	}
}

func TestDraftCard(t *testing.T) {
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	cards := Cards(nil, []InboxItem{
		{ID: 30, Kind: "agent_insight", Title: "Ask Zomato for ₹799 back", CreatedAt: now,
			Payload: []byte(`{"body":"Here's an email.","key":"draft:x","draft":{"kind":"dispute_charge","label":"Email Zomato",
			"to":"support@zomato.com","from":"k+dad@example.com","subject":"Charged twice","body":"Hello Zomato"}}`)},
	}, nil, 1)
	c := cards[0]
	if len(c.Actions) != 2 {
		t.Fatalf("%+v", c.Actions)
	}
	a := c.Actions[0]
	if a.Type != Email || !a.Primary || a.Label != "Email Zomato" || a.To != "support@zomato.com" || a.Subject != "Charged twice" ||
		a.Text != "Hello Zomato" || a.Note != "Send it from k+dad@example.com" {
		t.Fatalf("email %+v", a)
	}
	if c.Actions[1].Label != "Done" || c.Actions[1].Primary {
		t.Fatalf("dismiss %+v", c.Actions[1])
	}
}
