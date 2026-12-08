package people

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Answer is what a member's words on a loan card mean. Amounts and dates come from the words in
// code, never a model.
type Answer struct {
	Action      string // paid (in cash) | forgive | later | "" (not understood)
	AmountPaise int64  // paid: how much (0: all that's open)
	Days        int    // later: how long to wait
}

var (
	forgiveWords = regexp.MustCompile(`(?i)\b(let it go|let go|forget it|forget about it|forgive|forgiven|write it off|leave it|chhod do|chod do|jaane do|jane do|it'?s a gift|was a gift|keep it)\b`)
	laterWords   = regexp.MustCompile(`(?i)\b(later|next month|next week|remind|ask (me )?(again|in|after|next)|not now|baad mein|in \d+ (days?|weeks?|months?))\b`)
	cashPaid     = regexp.MustCompile(`(?i)\b(paid|gave|given|returned|got|received|settled|cleared)\b`)
	inSpan       = regexp.MustCompile(`(?i)\bin (\d+|a|one|two|three|six) (day|days|week|weeks|month|months)\b`)
	monthName    = regexp.MustCompile(`(?i)\b(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\b`)
	amountWords  = regexp.MustCompile(`(?i)(?:₹|rs\.?|inr)?\s*([0-9][0-9,]*)(?:\.([0-9]{1,2}))?\s*(k|thousand|lakh|lac)?\b`)
)

// ParseAnswer reads words on a loan reminder ("he paid 2000 in cash", "let it go", "ask in March").
func ParseAnswer(text string, now time.Time) Answer {
	t := strings.TrimSpace(text)
	switch {
	case forgiveWords.MatchString(t):
		return Answer{Action: "forgive"}
	case laterWords.MatchString(t) || (monthName.MatchString(t) && !cashPaid.MatchString(t)):
		return Answer{Action: "later", Days: laterDays(t, now)}
	case cashPaid.MatchString(t):
		return Answer{Action: "paid", AmountPaise: AmountIn(t)}
	}
	return Answer{}
}

func laterDays(t string, now time.Time) int {
	low := strings.ToLower(t)
	if m := inSpan.FindStringSubmatch(low); m != nil {
		n := map[string]int{"a": 1, "one": 1, "two": 2, "three": 3, "six": 6}[m[1]]
		if v, err := strconv.Atoi(m[1]); err == nil {
			n = v
		}
		unit := map[string]int{"day": 1, "days": 1, "week": 7, "weeks": 7, "month": 30, "months": 30}[m[2]]
		if d := n * unit; d > 0 && d <= 365 {
			return d
		}
	}
	switch {
	case strings.Contains(low, "next week"):
		return 7
	case strings.Contains(low, "next month"):
		return 30
	}
	if m := monthName.FindStringSubmatch(low); m != nil {
		months := []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
		today := Today(now)
		for i, mo := range months {
			if strings.HasPrefix(strings.ToLower(m[1]), mo) {
				y := today.Year()
				target := time.Date(y, time.Month(i+1), 1, 0, 0, 0, 0, time.UTC)
				if !target.After(today) {
					target = target.AddDate(1, 0, 0)
				}
				return int(target.Sub(today).Hours() / 24)
			}
		}
	}
	return ReminderAfter
}

// AmountIn reads the first amount in words ("2000", "2k", "₹2,500", "1.5 lakh"); 0 when none (a
// number under ₹10 is a count, not an amount).
func AmountIn(t string) int64 {
	for _, m := range amountWords.FindAllStringSubmatch(t, -1) {
		whole, err := strconv.ParseInt(strings.ReplaceAll(m[1], ",", ""), 10, 64)
		if err != nil || whole <= 0 {
			continue
		}
		p := whole * 100
		if m[2] != "" {
			f := m[2]
			if len(f) == 1 {
				f += "0"
			}
			frac, _ := strconv.ParseInt(f, 10, 64)
			p += frac
		}
		switch strings.ToLower(m[3]) {
		case "k", "thousand":
			p *= 1000
		case "lakh", "lac":
			p *= 100000
		}
		if p >= 1000 && p <= 1e11 {
			return p
		}
	}
	return 0
}

// Words is what a member's words on a payment card say about a person: lent, borrowed, repaid
// (either way, by direction), gift, or "".
func Words(text string) string {
	low := strings.ToLower(text)
	switch {
	case regexp.MustCompile(`\b(paid (me |him |her |them )?back|paying (me )?back|returned|repaid|repayment|gave (it )?back|wapas|vapas|lauta)`).MatchString(low):
		return "repaid"
	case regexp.MustCompile(`\b(lent|lend|loan to|loaned|gave .* loan|udhaa?r (diya|de)|as a loan)\b`).MatchString(low):
		return "lent"
	case regexp.MustCompile(`\b(borrowed|borrow|loan from|took a loan|udhaa?r (liya|li|le))\b`).MatchString(low):
		return "borrowed"
	case regexp.MustCompile(`\bloan\b|\budhaa?r\b`).MatchString(low):
		return "loan"
	case giftWords.MatchString(low):
		return "gift"
	}
	return ""
}

// WordsLabel is the toast for what words picked ("loan to Ravi", "Ravi paid back", "gift").
func WordsLabel(cat, person string, debit bool) string {
	first := strings.Fields(person + " ")[0]
	switch {
	case cat == GiftsExpense:
		return "gift to " + first
	case cat == GiftsIncome:
		return "gift from " + first
	}
	dir, _, _, _ := ParseLoanName(cat)
	switch {
	case dir == DirLent && debit:
		return "lent to " + first
	case dir == DirLent:
		return first + " paid back"
	case debit:
		return "paid " + first + " back"
	}
	return "borrowed from " + first
}
