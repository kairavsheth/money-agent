package allow

import (
	"testing"
	"time"
)

func TestPeriodStart(t *testing.T) {
	d := func(s string) time.Time { t, _ := time.Parse("2006-01-02", s); return t }
	cases := []struct {
		period string
		day    int
		on     string
		want   string
	}{
		{"monthly", 1, "2026-12-07", "2026-12-01"},
		{"monthly", 10, "2026-12-07", "2026-11-10"},
		{"monthly", 7, "2026-12-07", "2026-12-07"},
		{"monthly", 28, "2026-03-01", "2026-02-28"},
		{"weekly", 1, "2026-12-07", "2026-12-07"}, // a Monday
		{"weekly", 7, "2026-12-07", "2026-12-06"},
		{"weekly", 3, "2026-12-07", "2026-12-02"},
	}
	for _, c := range cases {
		if got := PeriodStart(c.period, c.day, d(c.on)).Format("2006-01-02"); got != c.want {
			t.Errorf("%s %d on %s: %s, want %s", c.period, c.day, c.on, got, c.want)
		}
	}
	if got := NextStart("monthly", d("2026-12-01")).Format("2006-01-02"); got != "2027-01-01" {
		t.Error(got)
	}
}

func TestParseAnswer(t *testing.T) {
	cases := []struct {
		in     string
		action string
		paise  int64
	}{
		{"yes", "approve", 0},
		{"Ok but 1500", "approve", 150000},
		{"approve ₹1,200.50", "approve", 120050},
		{"2k is enough", "approve", 200000},
		{"yes, buy 2 books", "approve", 0},
		{"no, you got some last week", "decline", 0},
		{"Not now", "decline", 0},
		{"gave cash already", "paid", 0},
		{"paid in cash", "paid", 0},
		{"what is it for?", "", 0},
	}
	for _, c := range cases {
		a := ParseAnswer(c.in)
		var p int64
		if a.AmountPaise != nil {
			p = *a.AmountPaise
		}
		if a.Action != c.action || p != c.paise {
			t.Errorf("%q: %q %d, want %q %d", c.in, a.Action, p, c.action, c.paise)
		}
	}
}
