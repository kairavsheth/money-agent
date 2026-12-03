package contractnote

import (
	"reflect"
	"testing"
)

func sum(v []int64) (s int64) {
	for _, x := range v {
		s += x
	}
	return
}

func TestApportion(t *testing.T) {
	for _, c := range []struct {
		name    string
		total   int64
		weights []int64
		want    []int64
	}{
		{"exact", 100, []int64{1, 1}, []int64{50, 50}},
		{"remainder to the largest fraction", 100, []int64{1, 1, 1}, []int64{34, 33, 33}},
		{"proportional", 332, []int64{1_538_450, 1_618_750}, []int64{162, 170}},
		{"negative total keeps its sign", -100, []int64{1, 1, 1}, []int64{-34, -33, -33}},
		{"zero weights put it on the first", 7, []int64{0, 0}, []int64{7, 0}},
		{"zero total", 0, []int64{3, 4}, []int64{0, 0}},
		{"a zero weight takes nothing", 10, []int64{0, 5, 5}, []int64{0, 5, 5}},
		{"no weights", 10, nil, nil},
		{"huge values do not overflow", 9_000_000_000_000, []int64{3_000_000_000_000_000, 6_000_000_000_000_000}, []int64{3_000_000_000_000, 6_000_000_000_000}},
	} {
		got := Apportion(c.total, c.weights)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
		if len(c.weights) > 0 && sum(got) != c.total {
			t.Errorf("%s: parts sum to %d, want %d", c.name, sum(got), c.total)
		}
	}
}

func TestSplitChargesAcrossTrades(t *testing.T) {
	n := Note{
		Trades: []Trade{
			{Side: "sell", Amount: 1_538_450},
			{Side: "buy", Amount: 1_618_750},
			{Side: "corporateAction", Amount: 999},
		},
		Charges: []Charge{
			{Name: "Brokerage", Paise: 101, Split: SplitEvenly},
			{Name: "STT", Paise: 3_200, Split: SplitProportional},
			{Name: "Rounding", Paise: -24, Split: SplitProportional},
			{Name: "Zero", Paise: 0},
		},
	}
	per, err := SplitCharges(n)
	if err != nil {
		t.Fatal(err)
	}
	if len(per) != 4 {
		t.Fatal(per)
	}
	for ci, c := range n.Charges {
		if sum(per[ci]) != c.Paise || len(per[ci]) != 3 || per[ci][2] != 0 {
			t.Errorf("charge %s: %v", c.Name, per[ci])
		}
	}
	if !reflect.DeepEqual(per[0], []int64{51, 50, 0}) {
		t.Errorf("evenly: %v", per[0])
	}
	if per[1][0] <= 0 || per[1][1] <= per[1][0] {
		t.Errorf("proportional shares should follow value: %v", per[1])
	}
}

func TestSplitChargesFallbacksAndErrors(t *testing.T) {
	// Valueless trades fall back to an even split.
	per, err := SplitCharges(Note{
		Trades:  []Trade{{Side: "buy"}, {Side: "sell"}},
		Charges: []Charge{{Name: "STT", Paise: 3, Split: SplitProportional}},
	})
	if err != nil || sum(per[0]) != 3 || per[0][0] == 0 {
		t.Fatalf("%v %v", per, err)
	}
	if _, err := SplitCharges(Note{Charges: []Charge{{Name: "STT", Paise: 3}}}); err == nil {
		t.Error("a charge with no trade to land on must error")
	}
	if _, err := SplitCharges(Note{Trades: []Trade{{Side: "buy"}}, Charges: []Charge{{Name: "x", Paise: 3, Split: "custom"}}}); err == nil {
		t.Error("an unknown split method must error")
	}
	if per, err := SplitCharges(Note{}); err != nil || len(per) != 0 {
		t.Errorf("no charges: %v %v", per, err)
	}
}
