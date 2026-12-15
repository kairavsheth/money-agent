package capture

import (
	"testing"
	"time"
)

func TestOccurredAt(t *testing.T) {
	recv := time.Date(2026, 12, 15, 21, 40, 0, 0, IST)
	day := func(y int, m time.Month, d int) *time.Time {
		t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		return &t
	}
	exact := time.Date(2026, 12, 10, 8, 5, 0, 0, IST)
	for _, c := range []struct {
		name string
		p    Parsed
		want time.Time
	}{
		{"nothing printed", Parsed{}, recv},
		{"time given wins", Parsed{OccurredAt: &exact, PrintedDate: day(2026, 12, 1)}, exact},
		{"same day keeps the message's time", Parsed{PrintedDate: day(2026, 12, 15)}, recv},
		{"earlier day at noon IST", Parsed{PrintedDate: day(2026, 12, 14)}, time.Date(2026, 12, 14, 12, 0, 0, 0, IST)},
		{"a month back", Parsed{PrintedDate: day(2026, 11, 20)}, time.Date(2026, 11, 20, 12, 0, 0, 0, IST)},
		{"after the message: not believed", Parsed{PrintedDate: day(2026, 12, 20)}, recv},
		{"too long before: not believed", Parsed{PrintedDate: day(2026, 9, 1)}, recv},
	} {
		if got := OccurredAt(recv, c.p); !got.Equal(c.want) {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	// A mail received just after midnight IST (still the day before in UTC) for a payment that day.
	late := time.Date(2026, 12, 15, 0, 20, 0, 0, IST)
	if got := OccurredAt(late, Parsed{PrintedDate: day(2026, 12, 15)}); !got.Equal(late) {
		t.Errorf("IST day: got %s", got)
	}
}
