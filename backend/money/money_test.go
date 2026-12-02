package money

import "testing"

func TestParsePaise(t *testing.T) {
	ok := map[string]int64{
		"1,23,456.78": 12345678, "0.5": 50, "12": 1200, "-12.05": -1205, "(500.00)": -50000,
		"₹ 40": 4000, "Rs. 1,000.10": 100010, "+7.00": 700, ".99": 99, "100.000": 10000,
	}
	for in, want := range ok {
		got, err := ParsePaise(in)
		if err != nil || got != want {
			t.Errorf("ParsePaise(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "1.234", "abc", "12 Cr", "1.2.3"} {
		if _, err := ParsePaise(bad); err == nil {
			t.Errorf("ParsePaise(%q) should fail", bad)
		}
	}
}

func TestFormat(t *testing.T) {
	cases := map[int64]string{0: "0.00", 5: "0.05", -5: "-0.05", 123456: "1234.56", -100: "-1.00"}
	for in, want := range cases {
		if got := Format(in); got != want {
			t.Errorf("Format(%d) = %q; want %q", in, got, want)
		}
	}
}
