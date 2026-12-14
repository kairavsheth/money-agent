// Package categorize names categories for people. Guessing a category from a merchant's name lives
// in one place, capture's known-merchant list, and runs only on merchant names, never on what a
// member said (short words like "best" or "tea" misfire in a sentence).
package categorize

import "strings"

// Label is a category for people: "Expenses:Food:Delivery" → "Food · Delivery".
// Pickable: a category a member may file a payment under. The ledger's holding accounts are not:
// Uncategorized, and Splitwise's (shares other people paid wait there until they are categorised).
func Pickable(name string) bool {
	if strings.HasSuffix(name, ":Uncategorized") || name == "Expenses:Uncategorized" {
		return false
	}
	if IsLoan(name) {
		return false // offered only for a payment with that person (backend/people)
	}
	return name != "Expenses:Splitwise" && !strings.HasPrefix(name, "Expenses:Splitwise:")
}

// IsLoan: a member's loan account with one person (Assets:Loans:<member>:<person>, or Liabilities:
// for money borrowed).
func IsLoan(name string) bool {
	return (strings.HasPrefix(name, "Assets:Loans:") || strings.HasPrefix(name, "Liabilities:Loans:")) && strings.Count(name, ":") == 3
}

func Label(name string) string {
	if IsLoan(name) {
		person := strings.ReplaceAll(name[strings.LastIndex(name, ":")+1:], "-", " ")
		if strings.HasPrefix(name, "Liabilities:") {
			return "Borrowed from " + person
		}
		return "Loan to " + person
	}
	parts := strings.Split(name, ":")
	if IsInvesting(name) {
		parts = append([]string{"Investments"}, parts[2:]...)
	} else if len(parts) > 1 && (parts[0] == "Expenses" || parts[0] == "Income") {
		parts = parts[1:]
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	for i, p := range parts {
		parts[i] = Words(p)
	}
	return strings.Join(parts, " · ")
}

// Words is one account component for people: "-" reads as "or" ("Mobile-Internet" → "Mobile /
// Internet") and a word joined in capitals is split ("PocketMoney" → "Pocket Money", as the phone
// writes a typed "pocket money"); runs of capitals stay ("PPF-NPS").
func Words(c string) string {
	var b strings.Builder
	r := []rune(c)
	for i, ch := range r {
		if i > 0 && ch >= 'A' && ch <= 'Z' && r[i-1] >= 'a' && r[i-1] <= 'z' {
			b.WriteRune(' ')
		}
		b.WriteRune(ch)
	}
	return strings.ReplaceAll(b.String(), "-", " / ")
}

// Component turns a name a member typed ("eating out", "Mobile / internet") into one account
// component the way the phone does ("EatingOut", "Mobile-Internet"); "" when nothing is left.
func Component(text string) string {
	text = strings.ReplaceAll(text, "/", "-")
	var out strings.Builder
	for _, w := range strings.Fields(text) {
		r := []rune(w)
		if r[0] >= 'a' && r[0] <= 'z' {
			r[0] -= 'a' - 'A'
		}
		for _, ch := range r {
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
				out.WriteRune(ch)
			}
		}
	}
	return strings.Trim(strings.ReplaceAll(out.String(), "--", "-"), "-")
}

// IsInvesting: money put into an investment (Assets:Investing:*, ledger.StandardAdditions). It is a
// category a member files a payment under, but the money stays the family's: not an expense.
func IsInvesting(name string) bool { return strings.HasPrefix(name, "Assets:Investing:") }
