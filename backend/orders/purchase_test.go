package orders

import (
	"testing"
	"time"
)

func TestReadFacts(t *testing.T) {
	sent := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	day := func(y int, m time.Month, d int) string {
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	}
	str := func(p *time.Time) string {
		if p == nil {
			return ""
		}
		return p.Format("2006-01-02")
	}
	cases := []struct {
		subject, text                string
		event, item, expected, retBy string
		retDays, months              int
		warrantyUntil                string
	}{
		{`Your Amazon.in order of "boAt Rockerz 450 Headphones" has shipped`, "Arriving Thursday, 10 December\nOrder #408-1234567-7654321",
			"shipped", "boAt Rockerz 450 Headphones", day(2026, 12, 10), "", 0, 0, ""},
		{`Delivered: "boAt Rockerz 450 Headphones"`, "Your package was delivered. Return window closes on 12 Dec 2026.",
			"delivered", "boAt Rockerz 450 Headphones", "", day(2026, 12, 12), 0, 0, ""},
		{"Your Order for Samsung Galaxy M35 has been delivered", "7 days replacement policy applies. 1 year manufacturer warranty.",
			"delivered", "Samsung Galaxy M35", "", "", 7, 12, ""},
		{"Order Confirmation - Order ID OD12345678901", "Expected delivery by Dec 15, 2026\nGrand Total Rs. 18,999\nWarranty: 2 years",
			"ordered", "", day(2026, 12, 15), "", 0, 24, ""},
		{"Your order has been cancelled", "Order ID OD12345678901 is cancelled. Refund of Rs. 499 initiated.",
			"cancelled", "", "", "", 0, 0, ""},
		{"Tax Invoice for your purchase", "Warranty valid till 01/12/2028. Returnable until 9th January",
			"invoice", "", "", day(2027, 1, 9), 0, 0, day(2028, 12, 1)},
		{"Your package will be delivered today", "", "", "", "", "", 0, 0, ""},
	}
	for _, c := range cases {
		f := ReadFacts(c.subject, c.text, sent)
		if f.Event != c.event || f.Item != c.item || str(f.ExpectedBy) != c.expected || str(f.ReturnBy) != c.retBy ||
			f.ReturnDays != c.retDays || f.WarrantyMonths != c.months || str(f.WarrantyUntil) != c.warrantyUntil {
			t.Errorf("ReadFacts(%q) = %+v (expected %s, return %s, warranty %s)", c.subject, f, str(f.ExpectedBy), str(f.ReturnBy), str(f.WarrantyUntil))
		}
	}
}

func TestParseWhen(t *testing.T) {
	sent := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"12 Dec 2026": "2026-12-12", "Thursday, 3 January": "2027-01-03", "Dec 12, 2026": "2026-12-12",
		"05/01/2027": "2027-01-05", "2027-01-05": "2027-01-05", "1st Feb": "2027-02-01", "10 December": "2026-12-10",
	} {
		got, ok := ParseWhen(in, sent)
		if !ok || got.Format("2006-01-02") != want {
			t.Errorf("ParseWhen(%q) = %v %v, want %s", in, got, ok, want)
		}
	}
	if _, ok := ParseWhen("hello world", sent); ok {
		t.Error("ParseWhen read a date from words")
	}
}
