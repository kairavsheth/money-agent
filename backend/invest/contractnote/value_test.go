package contractnote

import (
	"testing"
	"time"
)

type parseCase struct {
	in   string
	want int64
	ok   bool
}

func runParse(t *testing.T, name string, fn func(string) (int64, bool), cases []parseCase) {
	t.Helper()
	for _, c := range cases {
		got, ok := fn(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("%s(%q) = %d, %v; want %d, %v", name, c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestParsePaise(t *testing.T) {
	runParse(t, "ParsePaise", ParsePaise, []parseCase{
		{"1,23,456.78", 12_345_678, true},
		{"₹ 500", 50_000, true},
		{"(500.00)", -50_000, true},
		{"-803", -80_300, true},
		{"34028.86", 3_402_886, true},
		{"0.005", 1, true}, // excess digits round half away from zero
		{"-0.005", -1, true},
		{"0.004", 0, true},
		{".5", 50, true},
		{"+12", 1_200, true},
		{"NA", 0, false},
		{"", 0, false},
		{"-", 0, false},
		{"1.2.3", 0, false},
		{"99999999999999999999", 0, false},
	})
}

func TestParseRateKeepsFourDecimals(t *testing.T) {
	runParse(t, "ParseRate", ParseRate, []parseCase{
		{"424.85", 4_248_500, true},
		{"72.9437", 729_437, true},
	})
}

func TestParseQty(t *testing.T) {
	runParse(t, "ParseQty", ParseQty, []parseCase{
		{"4065.0", 4065, true},
		{"-20", -20, true},
		{"50 ", 50, true},
		{"2.5", 3, true},
	})
}

func TestParsePaiseDrCr(t *testing.T) {
	runParse(t, "ParsePaiseDrCr", ParsePaiseDrCr, []parseCase{
		{"35910.00 CR", 3_591_000, true},
		{"10.00 DR", -1_000, true},
		{"35910.00 D", -3_591_000, true},
		{"0.24 dr", -24, true},
		// No marker: the same as ParsePaise, sign kept.
		{"-803", -80_300, true},
		{"-3776.04", -377_604, true},
		// A marker overrides a stray leading sign.
		{"-10.00 CR", 1_000, true},
		{"NA", 0, false},
	})
}

func TestParseDate(t *testing.T) {
	want := time.Date(2024, 10, 16, 0, 0, 0, 0, time.UTC)
	for _, in := range []string{"16-10-2024", "16/10/2024", "2024-10-16", "16-Oct-2024", "16 Oct 2024", " 16/10/2024 "} {
		if got, ok := ParseDate(in); !ok || !got.Equal(want) {
			t.Errorf("ParseDate(%q) = %v, %v", in, got, ok)
		}
	}
	if _, ok := ParseDate("nope"); ok {
		t.Error("ParseDate accepted nonsense")
	}
}
