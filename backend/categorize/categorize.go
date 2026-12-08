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
	if len(parts) > 1 && (parts[0] == "Expenses" || parts[0] == "Income") {
		parts = parts[1:]
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(p, "-", " / ")
	}
	return strings.Join(parts, " · ")
}
