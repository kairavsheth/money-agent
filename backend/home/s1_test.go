package home

import (
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
)

func diningHist(n int) []Past {
	var hist []Past
	for i := 0; i < n; i++ {
		f := dining
		if i%2 == 1 {
			f = delivery
		}
		hist = append(hist, Past{Category: f, For: "me", AgeDays: float64(i * 5)})
	}
	return hist
}

// System 1's probability decides one chip versus two or three, in place of the counting rule.
func TestS1DecidesChipCount(t *testing.T) {
	env := chipEnv(diningHist(4)) // the counting rule: two chips, 50/50
	if a := TxnFor(spend(""), env).Ask; len(a.Chips) != 2 || a.By != "" {
		t.Fatalf("rules: %+v", a)
	}
	env.S1 = map[int64]S1Payment{1: {Model: "clef", Answers: []S1Answer{
		{Fills: Fills{SlotCategory: delivery, SlotFor: "me"}, P: 0.9},
		{Fills: Fills{SlotCategory: dining, SlotFor: "me"}, P: 0.08}}}}
	a := TxnFor(spend(""), env).Ask
	if len(a.Chips) != 1 || a.Chips[0].Fills[SlotCategory] != delivery || a.Question != "Same as usual?" || a.By != "system1" || a.P1 != 0.9 {
		t.Fatalf("sure: %+v", a)
	}
	env.S1[1] = S1Payment{Model: "clef", Answers: []S1Answer{
		{Fills: Fills{SlotCategory: dining, SlotFor: "me"}, P: 0.55},
		{Fills: Fills{SlotCategory: delivery, SlotFor: "me"}, P: 0.35}}}
	if a := TxnFor(spend(""), env).Ask; len(a.Chips) != 2 || a.Chips[0].Fills[SlotCategory] != dining || a.Question != "Which was it?" {
		t.Fatalf("unsure: %+v", a)
	}
}

// An answer that is no longer a candidate (or never was) is dropped; with none left, the rules decide.
func TestS1UnknownAnswersDropped(t *testing.T) {
	env := chipEnv(diningHist(4))
	env.S1 = map[int64]S1Payment{1: {Model: "clef", Answers: []S1Answer{
		{Fills: Fills{SlotCategory: "Expenses:Made:Up", SlotFor: "me"}, P: 0.95},
		{Fills: Fills{SlotCategory: dining, SlotFor: "member:99", SlotContext: "4"}, P: 0.9}}}}
	if a := TxnFor(spend(""), env).Ask; a.By != "" || len(a.Chips) != 2 {
		t.Fatalf("should fall back to the rules: %+v", a)
	}
	// A payee never filed: a category on its own is fine, if it can be picked.
	env = chipEnv(nil)
	env.S1 = map[int64]S1Payment{1: {Model: "clef", Answers: []S1Answer{
		{Fills: Fills{SlotCategory: "Expenses:Splitwise:Priya"}, P: 0.9},
		{Fills: Fills{SlotCategory: groceries}, P: 0.7}}, Categories: map[string]float64{groceries: 0.7, dining: 0.2}}}
	a := TxnFor(spend(""), env).Ask
	if len(a.Chips) != 1 || a.Chips[0].Fills[SlotCategory] != groceries || a.Question != "Which was it?" {
		t.Fatalf("new payee: %+v", a)
	}
	if a.Steps[0].Chips[0].Fills[SlotCategory] != groceries {
		t.Fatalf("category step not in System 1's order: %+v", a.Steps[0].Chips)
	}
}

func lookAlike(id int64, amount int64, at time.Time) capture.Proposal {
	p := spend("")
	p.ID, p.AmountPaise, p.OccurredAt = id, amount, at
	return p
}

// Look-alikes become one card only when every one is like the others and they share the top answer.
func TestGroupLookAlikes(t *testing.T) {
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	props := []capture.Proposal{lookAlike(1, 30000, at), lookAlike(2, 41200, at.Add(time.Hour)), lookAlike(3, 9900, at.Add(2*time.Hour))}
	top := Fills{SlotCategory: dining, SlotFor: "me"}
	hist := diningHist(4)
	env := chipEnv(nil)
	env.History = map[int64][]Past{1: hist, 2: hist, 3: hist}
	env.S1 = map[int64]S1Payment{}
	for _, p := range props {
		env.S1[p.ID] = S1Payment{Model: "clef", Answers: []S1Answer{{Fills: top, P: 0.9}}, Group: "swiggy", Same: 0.8}
	}
	cards := CardsFor(props, nil, env)
	if len(cards) != 1 || cards[0].Kind != "payment_group" || cards[0].ID != "g:1-2-3" || cards[0].Title != "3 payments at Swiggy" {
		t.Fatalf("grouped: %+v", cards)
	}
	if cards[0].Reply == nil || cards[0].Reply.Path != "/proposals/group/reply?ids=1,2,3" || len(cards[0].Actions) != 2 {
		t.Fatalf("group card: %+v", cards[0])
	}
	if cards[0].Amount() != 81100 {
		t.Fatalf("amount %d", cards[0].Amount())
	}
	// One of them isn't like the others: no group.
	d := env.S1[3]
	d.Same = 0.3
	env.S1[3] = d
	if cards := CardsFor(props, nil, env); len(cards) != 2 || cards[0].Kind != "payment_group" {
		t.Fatalf("two alike stay grouped, the third alone: %+v", cards)
	}
	// Different top answers: no group.
	for _, id := range []int64{1, 2, 3} {
		d := env.S1[id]
		d.Same = 0.9
		if id == 2 {
			d.Answers = []S1Answer{{Fills: Fills{SlotCategory: delivery, SlotFor: "me"}, P: 0.9}}
		}
		env.S1[id] = d
	}
	for _, c := range CardsFor(props, nil, env) {
		if c.Kind == "payment_group" && len(c.Blocks[1].Items) == 3 {
			t.Fatal("grouped payments whose top answers differ")
		}
	}
	// Split up by the member: single cards.
	env.S1[2] = env.S1[1]
	env.NoGroup = map[string]bool{"g:1-2-3": true}
	if cards := CardsFor(props, nil, env); len(cards) != 3 {
		t.Fatalf("split group: %d cards", len(cards))
	}
}
