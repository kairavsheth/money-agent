package settle

import (
	"regexp"
	"strings"
)

// Purpose is one answer to "what was it?" for money moved between two members' accounts (Kairav
// 2026-12-16: a transfer from Dad can be a gift, pocket money, a loan and many other things).
// Counts is what it means for who owes whom (migration 410).
type Purpose struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Counts string `json:"counts"`
	// Done is the line the phone shows once answered; %[1]s is the receiver, %[2]s the sender,
	// %[3]s the amount.
	Done string `json:"-"`
}

// What each answer means for the balances.
const (
	CountsFamily = "family" // money to run the house: the sender funded the pool, the receiver holds it
	CountsNone   = "none"   // counts nowhere: their own money, or something else
)

// Purposes in the order the full list shows them.
var Purposes = []Purpose{
	{Key: "loan", Label: "Loan", Counts: CountsOwed, Done: "Counted: %[1]s owes %[2]s %[3]s"},
	{Key: "paying_back", Label: "Paying back", Counts: CountsOwed, Done: "Counted as paying back %[3]s"},
	{Key: "pocket_money", Label: "Pocket money", Counts: CountsSupport, Done: "Noted as pocket money, nobody owes it"},
	{Key: "gift", Label: "Gift", Counts: CountsSupport, Done: "Noted as a gift, nobody owes it"},
	{Key: "support", Label: "Support", Counts: CountsSupport, Done: "Noted as support, nobody owes it"},
	{Key: "family", Label: "For family expenses", Counts: CountsFamily, Done: "Counted as family money %[1]s holds"},
	{Key: "own_money", Label: "Their own money", Counts: CountsNone, Done: "Noted as %[1]s's own money, nobody owes it"},
	{Key: "other", Label: "Something else", Counts: CountsNone, Done: "Noted, nobody owes it"},
}

// PurposeOf finds a purpose by key, or by the old answers "owed" (loan or paying back, kept without
// a purpose) and "support".
func PurposeOf(key string) (Purpose, bool) {
	if key == CountsOwed {
		return Purpose{Key: "", Label: "Loan or paying back", Counts: CountsOwed, Done: "Counted as a loan or paying back"}, true
	}
	for _, p := range Purposes {
		if p.Key == key {
			return p, true
		}
	}
	return Purpose{}, false
}

// purposeWords: what a member's words say a transfer was, most specific first ("paying back the
// loan" is paying back, "he'll return it" a loan).
var purposeWords = []struct {
	key string
	re  *regexp.Regexp
}{
	{CountsNotTransfer, regexp.MustCompile(`\bnot (a |an )?(transfer|family|between us)\b|\b(a )?purchase\b|\bbought something\b`)},
	{"loan", regexp.MustCompile(`\b(will|'ll|to) (return|repay|pay (it |me |him |her )?back)|\bpay(s)? (it |me )?back later\b|\bto be returned\b`)},
	{"paying_back", regexp.MustCompile(`\b(pay(ing|s)?|paid) (it |him |her |them |me |you )?back\b|\brepa(y|id|ying|yment)\b|\breturn(ed|ing)?\b|\bsettl(e|ed|ing)\b|\breimburs|\bowed\b|\bhis share\b|\bher share\b|\bmy share\b`)},
	{"loan", regexp.MustCompile(`\bloan\b|\blen[dt]\b|\blending\b|\bborrow|\budh?aa?r\b|\badvance\b`)},
	{"pocket_money", regexp.MustCompile(`\bpocket\b|\ballowance\b|\bkharch|\bmonthly money\b`)},
	{"gift", regexp.MustCompile(`\bgift|\bbirthday\b|\bbday\b|\bdiwali\b|\brakhi\b|\bshagun\b|\banniversary\b|\bpresent\b|\bblessing|\bwedding\b`)},
	{"family", regexp.MustCompile(`\bhouse(hold)?\b|\bhome\b|\bghar\b|\bfamily (expense|spend|cost|money)|\bgrocer|\bmaid\b|\bbills?\b`)},
	{"own_money", regexp.MustCompile(`\b(my|his|her|their|your) own\b|\bown money\b|\b(my|his|her|their|your) money\b|\bfd\b|\bmaturity\b|\bsalary\b`)},
	{"support", regexp.MustCompile(`\bsupport|\bhelp|\bfees?\b|\btuition\b|\bcollege\b|\bschool\b|\bmedical\b|\bexpenses?\b|\brent\b|\btrip\b`)},
}

// ParsePurpose reads a member's own words: the purpose's key (or "not_transfer"), and a note kept
// with it. Words that name nothing are "other", the words themselves the note.
func ParsePurpose(text string) (key, note string) {
	note = strings.TrimSpace(text)
	t := " " + strings.ToLower(strings.Join(strings.Fields(note), " ")) + " "
	t = strings.NewReplacer("’", "'", "‘", "'").Replace(t)
	for _, w := range purposeWords {
		if w.re.MatchString(t) {
			return w.key, note
		}
	}
	return "other", note
}

// SuggestPurposes orders the answers to offer first for money moved from one member to another:
// what this pair's earlier transfers were (most often first), then paying back when the sender
// owes the receiver, then loan, pocket money, gift and support.
func SuggestPurposes(history []string, senderOwesReceiver bool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(k string) {
		if k != "" && k != "other" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	n := map[string]int{}
	for _, k := range history {
		n[k]++
	}
	for len(n) > 0 {
		best, bn := "", 0
		for _, p := range Purposes { // ties in list order
			if n[p.Key] > bn {
				best, bn = p.Key, n[p.Key]
			}
		}
		if best == "" {
			break
		}
		add(best)
		delete(n, best)
	}
	if senderOwesReceiver {
		add("paying_back")
	}
	for _, k := range []string{"loan", "pocket_money", "gift", "support"} {
		add(k)
	}
	return out
}
