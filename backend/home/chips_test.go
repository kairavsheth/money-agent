package home

import (
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
)

const (
	groceries = "Expenses:Food:Groceries"
	delivery  = "Expenses:Food:Delivery"
	dining    = "Expenses:Food:Dining"
)

func chipEnv(hist []Past) Env {
	return Env{Me: 5, Members: []Member{{ID: 5, Name: "Kairav"}, {ID: 6, Name: "Dad"}, {ID: 7, Name: "Mom"}},
		History: map[int64][]Past{1: hist}, Categories: []string{groceries, dining, delivery}}
}

func spend(suggested string) capture.Proposal {
	p := capture.Proposal{ID: 1, OccurredAt: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC), AmountPaise: 41200, Direction: "debit",
		Counterparty: ptr("Swiggy"), Status: "pending", NudgeKind: ptr("details")}
	if suggested != "" {
		p.Suggested = &suggested
	}
	return p
}

func labels(cs []Chip) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Label)
	}
	return out
}

// A payee always filed the same way: one chip that says everything it files, and nothing left to ask.
func TestSureAnswerIsOneChip(t *testing.T) {
	var hist []Past
	for i := 0; i < 5; i++ {
		hist = append(hist, Past{Category: groceries, For: "family", AgeDays: float64(i * 7)})
	}
	tx := TxnFor(spend(groceries), chipEnv(hist))
	a := tx.Ask
	if a == nil || len(a.Chips) != 1 || a.Chips[0].Label != "Yes, Groceries · Household" || !a.Chips[0].Primary || a.Question != "Same as usual?" {
		t.Fatalf("sure: %+v", a)
	}
	if f, next := a.Next(a.Chips[0].Fills); next != nil || f[SlotFor] != "family" || f[SlotCategory] != groceries {
		t.Fatalf("after the tap: %v %+v", f, next)
	}
	if a.P1 < 0.99 {
		t.Fatalf("p1 %v", a.P1)
	}
}

// Two usual answers: both as whole answers (one tap files a split in the usual group), never padded.
func TestFewAnswers(t *testing.T) {
	var hist []Past
	for i := 0; i < 11; i++ {
		hist = append(hist, Past{Category: delivery, For: "me", AgeDays: float64(i * 3)})
	}
	for i := 0; i < 4; i++ {
		hist = append(hist, Past{Category: delivery, For: "shared", Split: "group:12", SplitName: "Flat", AgeDays: float64(i * 5)})
	}
	a := TxnFor(spend(delivery), chipEnv(hist)).Ask
	got := labels(a.Chips)
	if len(got) != 2 || got[0] != "Delivery" || got[1] != "Delivery · split in Flat" || a.Question != "Which was it?" {
		t.Fatalf("chips %v", got)
	}
	f, next := a.Next(a.Chips[1].Fills)
	if next != nil || f[SlotSplit] != "group:12" {
		t.Fatalf("split chip leaves %v %+v", f, next)
	}
	// "Something else": What was it? with history and the guess first, three chips, the rest behind Other….
	cat := a.Steps[0]
	if cat.Slot != SlotCategory || len(cat.Chips) != 3 || cat.Chips[0].Fills[SlotCategory] != delivery || !cat.Search || len(cat.More) == 0 {
		t.Fatalf("category step %+v", cat)
	}
}

// A new payee: three category guesses, then who it was for (answered from the household's habit for
// that category when it is sure), then the split people with the household's members up front.
func TestNewPayeeStepsOneAtATime(t *testing.T) {
	env := chipEnv(nil)
	env.ForPrior = map[string][]ForCount{groceries: {{For: "family", N: 9}}, dining: {{For: "me", N: 3}, {For: "shared", N: 3}}}
	a := TxnFor(spend(""), env).Ask
	if len(a.Chips) != 0 || a.Question != "What was it?" {
		t.Fatalf("new payee: %+v", a)
	}
	f, step := a.Next(Fills{})
	if step == nil || step.Slot != SlotCategory || len(step.Chips) != 3 {
		t.Fatalf("first: %+v", step)
	}
	f, step = a.Next(Fills{SlotCategory: groceries})
	if step != nil || f[SlotFor] != "family" {
		t.Fatalf("groceries is always for the household: %v %+v", f, step)
	}
	f, step = a.Next(Fills{SlotCategory: dining})
	if step == nil || step.Slot != SlotFor || step.Sure || labels(step.Chips)[0] != "Just me" {
		t.Fatalf("dining asks who: %+v", step)
	}
	f, step = a.Next(Fills{SlotCategory: dining, SlotFor: "shared"})
	if step == nil || step.Slot != SlotSplit || !step.Multi {
		t.Fatalf("split step: %+v", step)
	}
	got := strings.Join(labels(step.Chips), ",")
	if !strings.Contains(got, "Dad") || !strings.Contains(got, "Mom") {
		t.Fatalf("members should be one tap each: %v", got)
	}
	if f, step = a.Next(Fills{SlotCategory: dining, SlotFor: "shared", SlotSplit: "person:Dad"}); step != nil {
		t.Fatalf("done: %v %+v", f, step)
	}
	// Money in asks only what it was.
	p := spend("")
	p.Direction = "credit"
	in := TxnFor(p, env).Ask
	if _, step := in.Next(Fills{SlotCategory: "Income:Salary"}); step != nil || len(in.Slots) != 1 {
		t.Fatalf("credit: %+v", in)
	}
}

// A plan is asked only when likely: a short trip covering the date, or this payee went to it before.
func TestPlanOnlyWhenLikely(t *testing.T) {
	env := chipEnv(nil)
	env.Plans = []Plan{{ID: 4, Name: "Goa trip", Starts: "2026-12-06", Ends: "2026-12-10"}, {ID: 9, Name: "Renovation", Starts: "2026-01-01", Ends: "2027-06-30"}}
	a := TxnFor(spend(dining), env).Ask
	_, step := a.Next(Fills{SlotCategory: dining, SlotFor: "me"})
	if step == nil || step.Slot != SlotContext || labels(step.Chips)[0] != "Goa trip" || len(step.Chips) != 2 {
		t.Fatalf("plan step: %+v", step)
	}
	p := spend(dining)
	p.OccurredAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if a := TxnFor(p, env).Ask; len(a.Slots) != 3 {
		t.Fatalf("no plan is likely in November: %v", a.Slots)
	}
}

// An unsure big payment comes before a sure small one.
func TestUnsureLargeFirst(t *testing.T) {
	sure := []Past{}
	for i := 0; i < 5; i++ {
		sure = append(sure, Past{Category: groceries, For: "family"})
	}
	small := spend(groceries)
	small.AmountPaise = 2000
	big := spend("")
	big.ID, big.AmountPaise, big.OccurredAt = 2, 4000000, small.OccurredAt.Add(-time.Hour)
	env := chipEnv(sure)
	cards := CardsFor([]capture.Proposal{small, big}, nil, env)
	if cards[0].ID != "p:2" {
		t.Fatalf("order %s, %s", cards[0].ID, cards[1].ID)
	}
}
