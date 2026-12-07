package oblig

import (
	"testing"
	"time"
)

func TestDetectNotice(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, IST)
	d := func(y int, m time.Month, dd int) time.Time { return time.Date(y, m, dd, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		name, text string
		kind       string
		on         time.Time
		paise      int64
		rec        string
	}{
		{"trial with date and price", "Your free trial ends on 14 Dec 2026. After that you'll be charged ₹649/month.", NoticeTrial, d(2026, 12, 14), 64900, "monthly"},
		{"trial, month first, no year", "Reminder: your StreamFlix trial will end on December 10. Your plan of Rs 1,499 per year starts then.", NoticeTrial, d(2026, 12, 10), 149900, "yearly"},
		{"trial numeric date", "Your trial expires 09/12/2026, then INR 299 a month", NoticeTrial, d(2026, 12, 9), 29900, "monthly"},
		{"price change", "We're updating our prices. From 1st Jan 2027 your plan price will change from ₹499 to ₹649 a month.", NoticePrice, d(2027, 1, 1), 64900, "monthly"},
	}
	for _, c := range cases {
		n, ok := DetectNotice(c.text, now)
		if !ok || n.Kind != c.kind || n.On == nil || !n.On.Equal(c.on) || n.AmountPaise != c.paise || n.Recurrence != c.rec {
			t.Errorf("%s: %v %+v %v", c.name, ok, n, n.On)
		}
	}
	for _, text := range []string{
		"Start your free trial today!",                    // marketing: no end date
		"Your order of Rs 499 has shipped on 12 Dec 2026", // not a notice
		"New prices are here, check them out",             // no amount
	} {
		if n, ok := DetectNotice(text, now); ok {
			t.Errorf("%q: %+v", text, n)
		}
	}
}

func TestPayeeOfNarration(t *testing.T) {
	for in, want := range map[string]string{
		"ACH D- TP ACH ICICIPRULIFE-123456": "ICICIPRULIFE",
		"ACH DEBIT STREAMFLIX":              "STREAMFLIX",
		"UPI AUTOPAY MUSICO 512345678901":   "MUSICO",
		"NACH/DR/HDFC MF SIP/0012":          "HDFC MF SIP",
	} {
		if got := payeeOfNarration(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
