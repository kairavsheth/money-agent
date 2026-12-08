package dictation

import (
	"testing"
	"time"
)

func TestParseLoansAndGifts(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, IST)
	for _, c := range []struct {
		say, intent, kind, gift, person string
		amount                          int64
		earlier, sure                   bool
	}{
		{"lent Ravi 2500 cash", Loan, "lent", "", "ravi", 250000, false, true},
		{"Ravi ko 2500 udhaar diya cash", Loan, "lent", "", "ravi", 250000, false, true},
		{"borrowed 5k from Ravi in cash", Loan, "borrowed", "", "ravi", 500000, false, true},
		{"Ravi paid me back 2500 cash", Loan, "repaid_to_me", "", "ravi", 250000, false, true},
		{"paid Ravi back 3000 cash", Loan, "repaid_by_me", "", "ravi", 300000, false, true},
		{"Ravi owes me 10000 from March", Loan, "lent", "", "ravi", 1000000, true, true},
		{"lent Ravi 2500", Loan, "lent", "", "ravi", 250000, false, false}, // cash or UPI? asked
		{"gave Priya 2100 shagun for her wedding", Gift, "", "given", "priya", 210000, false, true},
		{"the Mehtas gave 5100 at the wedding", Gift, "", "received", "mehtas", 510000, false, true},
		{"paid 5000 for the birthday dinner", Expense, "", "", "", 500000, false, true},
		{"gave Mom 5000 cash", Float, "", "", "mom", 500000, false, true},
		{"lent Ravi 2000 cash", Loan, "lent", "", "ravi", 200000, false, true},
		{"Ravi ko 2500 udhaar diya cash", Loan, "lent", "", "ravi", 250000, false, true},
	} {
		in := Parse(c.say, now)
		if in.Intent != c.intent || in.LoanKind != c.kind || in.GiftDir != c.gift || in.Person != c.person ||
			in.AmountPaise != c.amount || in.LoanEarlier != c.earlier || (in.Confidence >= Sure) != c.sure {
			t.Errorf("%q: %+v", c.say, in)
		}
	}
}

// A bare 20xx is money unless the words put a year there.
func TestTwentyHundredsAreAmounts(t *testing.T) {
	for say, want := range map[string]int64{
		"paid 2000 cash for groceries":   200000,
		"spent 2050 on petrol":           205000,
		"paid 500 for the 2025 calendar": 50000,
		"paid 300 cash in 2025":          30000,
	} {
		if got, _, _ := findAmount(normalise(say)); got != want {
			t.Errorf("%q: %d, want %d", say, got, want)
		}
	}
}
