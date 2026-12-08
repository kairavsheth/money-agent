package people

import (
	"testing"
	"time"
)

func TestPersonName(t *testing.T) {
	for _, c := range []struct{ cp, key, want string }{
		{"RAVI KUMAR", "vpa:ravi.k@oksynth", "Ravi Kumar"},
		{"RAVI K", "", "Ravi"},
		{"", "vpa:priya.shah92@okaxis", "Priya Shah"},
		{"NATURES BASKET LTD", "", ""},
		{"Swiggy", "vpa:swiggy@icici", ""},
		{"SHARMA", "vpa:q123456789@ybl", ""},
	} {
		if got := PersonName(c.cp, c.key); got != c.want {
			t.Errorf("PersonName(%q, %q) = %q, want %q", c.cp, c.key, got, c.want)
		}
	}
}

func TestLoanNames(t *testing.T) {
	n := LoanName("Kairav Sheth", "Ravi Kumar", DirLent)
	if n != "Assets:Loans:Kairav-Sheth:Ravi-Kumar" {
		t.Fatal(n)
	}
	dir, m, p, ok := ParseLoanName(LoanName("Kairav", "Ravi", DirBorrowed))
	if !ok || dir != DirBorrowed || m != "Kairav" || p != "Ravi" {
		t.Fatal(dir, m, p, ok)
	}
	if IsLoan("Assets:Bank:HDFC") || IsLoan("Expenses:Loans:X:Y") || !IsGift("Income:Gifts") || IsGift("Expenses:Gifted") {
		t.Fatal("kinds")
	}
}

func TestSignalAndWords(t *testing.T) {
	if Signal("UPI/123/loan for rent") != "loan" || Signal("", "Paid via GPay: shagun") != "gift" || Signal("lunch") != "" {
		t.Fatal("signal")
	}
	for text, want := range map[string]string{
		"lent it to him":           "lent",
		"she paid me back":         "repaid",
		"borrowed from ravi":       "borrowed",
		"udhaar":                   "loan",
		"shagun for the wedding":   "gift",
		"groceries for the house":  "",
		"returned the money I owe": "repaid",
	} {
		if got := Words(text); got != want {
			t.Errorf("Words(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestParseAnswer(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, IST)
	for text, want := range map[string]Answer{
		"he paid 2000 in cash":   {Action: "paid", AmountPaise: 200000},
		"got it back in cash":    {Action: "paid"},
		"let it go":              {Action: "forgive"},
		"forget it, it's a gift": {Action: "forgive"},
		"remind me next week":    {Action: "later", Days: 7},
		"ask in 2 months":        {Action: "later", Days: 60},
		"ask in march":           {Action: "later", Days: 83},
		"hmm":                    {},
	} {
		if got := ParseAnswer(text, now); got != want {
			t.Errorf("ParseAnswer(%q) = %+v, want %+v", text, got, want)
		}
	}
	if AmountIn("1.5 lakh") != 15000000 || AmountIn("2k") != 200000 || AmountIn("₹2,500") != 250000 || AmountIn("2 times") != 0 {
		t.Fatal("amounts")
	}
}

func TestReminderText(t *testing.T) {
	s := ReminderText("Ravi Kumar", 300000, "3 Oct", "me@oksynth")
	if s != "Hi Ravi, hope you're doing well! Just a gentle reminder about the ₹3,000 from 3 Oct. Whenever it suits you, you can send it to me@oksynth. Thanks!" {
		t.Fatal(s)
	}
}

func TestOccasion(t *testing.T) {
	if o := OccasionOf("for Priya's shaadi"); o == nil || *o != "wedding" {
		t.Fatal(o)
	}
	if OccasionOf("dinner") != nil {
		t.Fatal("none")
	}
}
