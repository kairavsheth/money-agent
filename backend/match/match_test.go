package match

import (
	"testing"
	"time"
)

func day(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }

func TestScore(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	cases := []struct {
		name     string
		c        Candidate
		want     float64
		autoLink bool // alone, would Pick link it?
	}{
		{"exact, same day, no shared words", Candidate{300000, 300000, day(19), day(19), "Dinner", "UPI-SWIGGY-402912345678"}, 0.9, true},
		{"exact, same day, same words", Candidate{300000, 300000, day(19), day(19), "Dinner at Toit", "POS TOIT BREWPUB"}, 0.95, true},
		{"exact, one day apart", Candidate{300000, 300000, day(19), day(20), "Dinner", "Swiggy"}, 0.855, true},
		{"exact, two days apart, no words", Candidate{300000, 300000, day(19), day(21), "Dinner", "Swiggy"}, 0.81, false},
		{"exact, two days apart, shared word", Candidate{300000, 300000, day(19), day(21), "Toit dinner", "TOIT"}, 0.91, true},
		{"exact, three days apart", Candidate{300000, 300000, day(19), day(22), "Dinner", "Swiggy"}, 0.75, false},
		{"four days apart is outside the window", Candidate{300000, 300000, day(19), day(23), "Dinner", "Dinner"}, 0, false},
		{"fee within tolerance", Candidate{300000, 301000, day(19), day(19), "Hotel", "Hotel"}, 0.78, false},
		{"amount beyond tolerance", Candidate{300000, 320000, day(19), day(19), "Hotel", "Hotel"}, 0, false},
		{"small amount uses the ₹5 floor", Candidate{10000, 10400, day(19), day(19), "Tea", "tea"}, 0.628, false},
		{"signs are ignored", Candidate{300000, -300000, day(19), day(19), "", ""}, 0.9, true},
		{"dates are read as calendar days in their own zone",
			Candidate{50000, 50000, time.Date(2026, 11, 19, 23, 30, 0, 0, ist), day(19), "", ""}, 0.9, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Score(tc.c)
			if got != tc.want {
				t.Fatalf("Score = %v, want %v", got, tc.want)
			}
			if _, ok := Pick([]float64{got}); ok != tc.autoLink {
				t.Fatalf("Pick alone = %v, want %v", ok, tc.autoLink)
			}
		})
	}
}

func TestTextScore(t *testing.T) {
	cases := []struct {
		a, b string
		want float64
	}{
		{"Dinner", "dinner", 1},
		{"Goa trip: villa", "UPI/VILLA GOA/402912", 1},
		{"Groceries for flat", "BigBasket groceries", 0.5},
		{"Cab to airport", "Uber", 0},
		{"", "anything", 0},
		{"UPI payment ref 12345", "UPI transfer 12345", 0}, // only noise and numbers
		{"movie night popcorn", "PVR movie", 0.5},
		{"movie night", "night bus ticket", 0.5},
	}
	for _, tc := range cases {
		if got := TextScore(tc.a, tc.b); got != tc.want {
			t.Errorf("TextScore(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestPick(t *testing.T) {
	cases := []struct {
		name   string
		scores []float64
		idx    int
		ok     bool
	}{
		{"none", nil, -1, false},
		{"one clear", []float64{0.9}, 0, true},
		{"one below threshold", []float64{0.84}, 0, false},
		{"clear lead", []float64{0.6, 0.95, 0.75}, 1, true},
		{"lead of exactly 0.15", []float64{0.9, 0.75}, 0, true},
		{"lead too small", []float64{0.9, 0.855}, 0, false},
		{"tie", []float64{0.9, 0.9}, 0, false},
		{"runner-up after best", []float64{0.95, 0.85}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, ok := Pick(tc.scores)
			if idx != tc.idx || ok != tc.ok {
				t.Fatalf("Pick(%v) = %d, %v; want %d, %v", tc.scores, idx, ok, tc.idx, tc.ok)
			}
		})
	}
}

func TestDayDistance(t *testing.T) {
	if d := DayDistance(day(30), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)); d != 2 {
		t.Fatalf("across months: %d", d)
	}
}
