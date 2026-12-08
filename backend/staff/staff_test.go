package staff

import (
	"testing"
	"time"
)

func TestParseReply(t *testing.T) {
	cases := []struct {
		text, kind string
		amount     int64
		days       float64
		how, role  string
	}{
		{"paid 7,500", "salary", 750000, 0, "", ""},
		{"paid by UPI", "salary", 0, 0, "upi", ""},
		{"advance 2000 cash", "advance", 200000, 0, "cash", ""},
		{"2 days leave", "leave", 0, 2, "", ""},
		{"bonus 5k with the next salary", "bonus", 500000, 0, "later", ""},
		{"she's our cook", "role", 0, 0, "", "cook"},
		{"not staff, that's the landlord", "no", 0, 0, "", ""},
		{"she left last week", "left", 0, 0, "", ""},
		{"hmm", "", 0, 0, "", ""},
	}
	for _, c := range cases {
		k, a, d, h, r := ParseReply(c.text)
		if k != c.kind || a != c.amount || d != c.days || h != c.how || r != c.role {
			t.Errorf("%q: %s %d %g %s %s", c.text, k, a, d, h, r)
		}
	}
}

func TestMonthly(t *testing.T) {
	d := func(m time.Month, day int) time.Time { return time.Date(2026, m, day, 0, 0, 0, 0, time.UTC) }
	if amt, day, ok := Monthly([]int64{800000, 800000, 850000}, []time.Time{d(9, 30), d(11, 1), d(12, 2)}); !ok || amt != 800000 || day == 0 {
		t.Fatalf("wraps the month end: %d %d %v", amt, day, ok)
	}
	if _, _, ok := Monthly([]int64{800000, 300000}, []time.Time{d(10, 5), d(11, 5)}); ok {
		t.Fatal("different amounts")
	}
	if _, _, ok := Monthly([]int64{800000, 800000}, []time.Time{d(10, 5), d(10, 20)}); ok {
		t.Fatal("one month")
	}
	if _, _, ok := Monthly([]int64{800000, 800000}, []time.Time{d(10, 5), d(11, 20)}); ok {
		t.Fatal("different days")
	}
}

func TestBusinessAndNames(t *testing.T) {
	if !looksLikeBusiness("SHARMA ENTERPRISES", "vpa:sharma@okhdfc") || !looksLikeBusiness("", "vpa:q123456789@ybl") || !looksLikeBusiness("", "vpa:paytmqr1x2@paytm") {
		t.Fatal("business not caught")
	}
	if looksLikeBusiness("RAMESH KUMAR", "vpa:ramesh.k@okaxis") {
		t.Fatal("person read as business")
	}
	if n := personName("", "vpa:sunita.devi92@ybl"); n != "Sunita Devi" {
		t.Fatalf("name %q", n)
	}
	if !IsCashWithdrawal("Rs.5000 withdrawn at ATM SYN0042") || IsCashWithdrawal("Rs 500 debited to Swiggy") {
		t.Fatal("atm")
	}
	if NextDiwali(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)).Format("2006-01-02") != "2027-10-29" {
		t.Fatal("diwali")
	}
}
