package dictation

import (
	"slices"
	"testing"
	"time"
)

// now is Thursday 3 December 2026, 18:00 IST.
var now = time.Date(2026, 12, 3, 18, 0, 0, 0, IST)

func TestParse(t *testing.T) {
	type want struct {
		intent     string
		paise      int64
		paidWith   string
		account    string
		what       string
		cp         string
		category   string
		spentFor   string
		split      []string
		person     string
		reminder   string
		due        string
		scope      string
		qcat       string
		place      string
		ends       string
		unsure     bool // confidence below Sure
		unsureFree bool // only checked when true: confidence at or above Sure
	}
	cases := []struct {
		text string
		w    want
	}{
		// Expenses, English.
		{"paid 200 cash for auto", want{intent: Expense, paise: 20000, paidWith: "cash", what: "auto", category: "Expenses:Transport:Cabs", unsureFree: true}},
		{"Paid ₹450 for lunch at Cafe Mocha", want{intent: Expense, paise: 45000, what: "lunch", cp: "cafe mocha", category: "Expenses:Food:Dining", unsureFree: true}},
		{"spent 1200 at the market for the family", want{intent: Expense, paise: 120000, cp: "market", spentFor: "family", category: "Expenses:Food:Groceries", unsureFree: true}},
		{"spent 1,250.50 on medicines from my HDFC card", want{intent: Expense, paise: 125050, paidWith: "account", account: "hdfc card", what: "", category: "Expenses:Health:Medical"}},
		{"600 cash for the auto", want{intent: Expense, paise: 60000, paidWith: "cash", what: "auto", category: "Expenses:Transport:Cabs", unsureFree: true}},
		{"petrol 2k from card ending 4417", want{intent: Expense, paise: 200000, paidWith: "account", account: "4417", what: "petrol", category: "Expenses:Transport:Fuel"}},
		{"Rs 350 for vegetables", want{intent: Expense, paise: 35000, what: "vegetables", category: "Expenses:Food:Groceries", unsureFree: true}},
		{"paid the plumber 800 cash", want{intent: Expense, paise: 80000, paidWith: "cash", category: "Expenses:Home:Maintenance"}},
		{"paid five hundred rupees for the cab", want{intent: Expense, paise: 50000, what: "cab", category: "Expenses:Transport:Cabs", unsureFree: true}},
		{"school fees 1.2 lakh paid from the SBI account", want{intent: Expense, paise: 12000000, paidWith: "account", account: "sbi account", category: "Expenses:Education:Fees"}},
		// Expenses, Hinglish.
		{"auto ke liye 150 cash diye", want{intent: Expense, paise: 15000, paidWith: "cash", what: "auto", category: "Expenses:Transport:Cabs", unsureFree: true}},
		{"sabzi pe 300 kharcha kiya", want{intent: Expense, paise: 30000, what: "sabzi", category: "Expenses:Food:Groceries", unsureFree: true}},
		{"doodh ke liye paanch sau rupaye diye", want{intent: Expense, paise: 50000, what: "doodh", category: "Expenses:Food:Groceries", unsureFree: true}},
		{"dawai 2.5k cash", want{intent: Expense, paise: 250000, paidWith: "cash", what: "dawai", category: "Expenses:Health:Medical", unsureFree: true}},
		{"ghar ke liye do hazaar ka ration liya", want{intent: Expense, paise: 200000, spentFor: "family", category: "Expenses:Food:Groceries"}},
		// Splits.
		{"lunch 450 split with Priya", want{intent: Split, paise: 45000, what: "lunch", spentFor: "shared", split: []string{"priya"}, category: "Expenses:Food:Dining", unsureFree: true}},
		{"dinner ₹2,400 split between me, Rohan and Asha", want{intent: Split, paise: 240000, spentFor: "shared", split: []string{"rohan", "asha"}, unsureFree: true}},
		{"600 cash for the auto, split with Rohan", want{intent: Split, paise: 60000, paidWith: "cash", what: "auto", split: []string{"rohan"}, spentFor: "shared", unsureFree: true}},
		{"Rohan ke saath 900 ka dinner split kiya", want{intent: Split, paise: 90000, split: []string{"rohan"}, spentFor: "shared"}},
		// Floats.
		{"gave Mom 5000 cash", want{intent: Float, paise: 500000, paidWith: "cash", person: "mom", unsureFree: true}},
		{"Gave mom ₹5,000 cash for the house", want{intent: Float, paise: 500000, person: "mom", unsureFree: true}},
		{"mummy ko 5k cash diye", want{intent: Float, paise: 500000, person: "mummy", unsureFree: true}},
		{"handed 2 thousand cash to Dad", want{intent: Float, paise: 200000, person: "dad", unsureFree: true}},
		{"gave Papa 3000", want{intent: Float, paise: 300000, person: "papa", unsure: true}},
		// Reminders.
		{"remind me if MakeMyTrip hasn't refunded by Friday", want{intent: Reminder, reminder: "refund", cp: "makemytrip", due: "2026-12-04", unsureFree: true}},
		{"remind me if Zepto hasn't refunded 450 by 10th", want{intent: Reminder, reminder: "refund", cp: "zepto", due: "2026-12-10", paise: 45000, unsureFree: true}},
		{"Amazon ka refund kal tak check karna yaad dilana", want{intent: Reminder, reminder: "refund", cp: "amazon", due: "2026-12-04"}},
		{"remind me to pay the maid on 5 Jan", want{intent: Reminder, reminder: "todo", due: "2027-01-05", unsureFree: true}},
		{"remind me to renew the car insurance", want{intent: Reminder, reminder: "todo", unsure: true}},
		// Questions.
		{"how much this trip so far?", want{intent: Question, scope: "trip", unsureFree: true}},
		{"How much did I spend this month?", want{intent: Question, scope: "month", unsureFree: true}},
		{"how much on food this month", want{intent: Question, scope: "month", qcat: "food", unsureFree: true}},
		{"is mahine groceries pe kitna gaya", want{intent: Question, scope: "month", qcat: "groceries", unsureFree: true}},
		{"aaj kitna kharcha hua", want{intent: Question, scope: "today", unsureFree: true}},
		// Contexts.
		{"in Goa till Sunday with the ACM folks", want{intent: Context, place: "Goa", ends: "2026-12-06", unsureFree: true}},
		{"going to Pune from Friday to Sunday", want{intent: Context, place: "Pune", ends: "2026-12-06"}},
		// Not understood.
		{"hello there", want{intent: Unknown, unsure: true}},
		{"", want{intent: Unknown, unsure: true}},
	}
	for _, c := range cases {
		got := Parse(c.text, now)
		w := c.w
		check := func(field string, g, e any) {
			t.Helper()
			if g != e {
				t.Errorf("%q: %s = %v, want %v (parse %+v)", c.text, field, g, e, got)
			}
		}
		check("intent", got.Intent, w.intent)
		check("amount", got.AmountPaise, w.paise)
		if w.paidWith != "" {
			check("paid_with", got.PaidWith, w.paidWith)
		}
		if w.account != "" && !contains(got.AccountHint, w.account) {
			t.Errorf("%q: account hint %q, want %q", c.text, got.AccountHint, w.account)
		}
		if w.what != "" {
			check("what", got.What, w.what)
		}
		if w.cp != "" {
			check("counterparty", got.Counterparty, w.cp)
		}
		if w.category != "" {
			check("category", got.Category, w.category)
		}
		if w.spentFor != "" {
			check("spent_for", got.SpentFor, w.spentFor)
		}
		if w.split != nil && !slices.Equal(got.SplitWith, w.split) {
			t.Errorf("%q: split with %v, want %v", c.text, got.SplitWith, w.split)
		}
		if w.person != "" {
			check("person", got.Person, w.person)
		}
		if w.reminder != "" {
			check("reminder", got.ReminderKind, w.reminder)
		}
		if w.due != "" {
			check("due", got.DueOn, w.due)
		}
		if w.scope != "" {
			check("scope", got.Scope, w.scope)
		}
		if w.qcat != "" {
			check("question category", got.Category, w.qcat)
		}
		if w.place != "" {
			check("place", got.Place, w.place)
		}
		if w.ends != "" {
			check("ends", got.EndsOn, w.ends)
		}
		if w.unsure && got.Confidence >= Sure {
			t.Errorf("%q: confidence %.2f, want unsure (parse %+v)", c.text, got.Confidence, got)
		}
		if w.unsureFree && got.Confidence < Sure {
			t.Errorf("%q: confidence %.2f (%v), want sure", c.text, got.Confidence, got.Unsure)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestAmounts(t *testing.T) {
	cases := map[string]int64{
		"450":                       45000,
		"₹450":                      45000,
		"rs. 1,23,456.78":           12345678,
		"5k":                        500000,
		"5 k":                       500000,
		"1.2 lakh":                  12000000,
		"2l":                        20000000,
		"1.5 crore":                 1500000000,
		"five hundred":              50000,
		"two thousand five hundred": 250000,
		"paanch sau":                50000,
		"do hazaar":                 200000,
		"dedh lakh":                 15000000,
		"saadhe teen hazaar":        350000,
		"fifty rupees":              5000,
		"on 5th dec":                0,
		"at 5pm":                    0,
		"card ending 4417":          0,
		"do it":                     0,
		"one of them":               0,
	}
	for in, want := range cases {
		got, _, _ := findAmount(normalise(in))
		if got != want {
			t.Errorf("%q: %d, want %d", in, got, want)
		}
	}
}
