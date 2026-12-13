package home

import "testing"

// Stage C: a trusted slot System 1 is sure of becomes a sure step; an untrusted one is still asked.
func TestS1AutoFillTrustedSlotsOnly(t *testing.T) {
	env := chipEnv(diningHist(4))
	env.S1 = map[int64]S1Payment{1: {Model: "clef", Answers: []S1Answer{
		{Fills: Fills{SlotCategory: delivery, SlotFor: "me"}, P: 0.6},
		{Fills: Fills{SlotCategory: delivery, SlotFor: "family"}, P: 0.37},
		{Fills: Fills{SlotCategory: dining, SlotFor: "me"}, P: 0.03}}}}
	if a := TxnFor(spend(""), env).Ask; len(a.Auto) != 0 {
		t.Fatalf("nothing trusted yet: %+v", a.Auto)
	}
	env.S1Trust = map[string]bool{SlotCategory: true, SlotFor: true}
	a := TxnFor(spend(""), env).Ask
	if len(a.Auto) != 1 || a.Auto[0] != SlotCategory {
		t.Fatalf("auto: %+v", a.Auto) // for is only 0.63 sure
	}
	if len(a.Steps) == 0 || a.Steps[0].Slot != SlotCategory || !a.Steps[0].Sure || a.Steps[0].Chips[0].Fills[SlotCategory] != delivery {
		t.Fatalf("first step: %+v", a.Steps[0])
	}
	for _, c := range a.Chips {
		if c.Fills[SlotCategory] != delivery {
			t.Fatalf("a chip disagrees with the filled category: %+v", c)
		}
	}
}

func TestSlotMarginals(t *testing.T) {
	m := SlotMarginals(S1Payment{Answers: []S1Answer{
		{Fills: Fills{SlotCategory: "A", SlotFor: "me"}, P: 0.5},
		{Fills: Fills{SlotCategory: "A", SlotFor: "family"}, P: 0.46}}})
	if m[SlotCategory].Value != "A" || m[SlotCategory].P < 0.95 || m[SlotFor].Value != "me" {
		t.Fatalf("%+v", m)
	}
}

// The editors that aren't urgent follow how this payee is usually filed.
func TestTxnPageUsualOrder(t *testing.T) {
	types := func(bs []Block) (out []string) {
		for _, b := range bs {
			out = append(out, b.Type)
		}
		return
	}
	f := PageFacts{EntryID: 5, ProposalID: 7}
	if got := types(TxnPage(f)); got[1] != "plan" || got[2] != "people" {
		t.Fatalf("default: %v", got)
	}
	f.Usual = map[string]float64{"split": 0.8, "plan": 0.1}
	if got := types(TxnPage(f)); got[1] != "people" || got[2] != "plan" {
		t.Fatalf("usually split: %v", got)
	}
}
