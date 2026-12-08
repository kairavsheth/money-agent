// Package dictation turns what a member says into money-agent actions (spec, Dictation): an expense
// (cash or a named account), a cash float handed to another member, a split, a reminder, a question
// about spending, or a context: travel ("in Goa till Sunday") or a budgeted event or project ("wedding
// budget 5 lakh", "start a project for the kitchen renovation, budget 2 lakh").
//
// Deterministic first: Parse reads the common English and Hinglish shapes. Only when it is unsure
// does the router's dictation_intent task read the transcript, and a model's
// reading always comes back to the phone to confirm. Amounts are read from the transcript in code;
// a model only copies the words that say the amount.
package dictation

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/staff"
)

// IST is the household's calendar.
var IST = time.FixedZone("IST", 5*3600+1800)

// Intents.
const (
	Expense  = "expense"
	Split    = "split"
	Float    = "float"
	Reminder = "reminder"
	Question = "question"
	Context  = "context"
	Staff    = "staff"
	Loan     = "loan"
	Gift     = "gift"
	Unknown  = "unknown"
)

// Intent is one reading of a transcript. It is stored on the dictation row and returned to the phone
// as the confirm card; the phone sends edits back in the same shape.
type Intent struct {
	Intent      string `json:"intent"`
	AmountPaise int64  `json:"amount_paise,omitempty"`
	AmountText  string `json:"amount_text,omitempty"` // the words that said the amount

	// Expense and split.
	PaidWith     string   `json:"paid_with,omitempty"`    // cash | account | "" (not said)
	AccountHint  string   `json:"account_hint,omitempty"` // "hdfc card", "4417"
	AccountID    *int64   `json:"account_id,omitempty"`   // registry id: resolved, or chosen on confirm
	What         string   `json:"what,omitempty"`         // "auto", "lunch", "groceries"
	Counterparty string   `json:"counterparty,omitempty"` // merchant or payee
	Category     string   `json:"category,omitempty"`     // expense: a ledger category; question: a word
	SpentFor     string   `json:"spent_for,omitempty"`    // family | shared | member
	SplitWith    []string `json:"split_with,omitempty"`

	// Float: who received the cash.
	Person         string `json:"person,omitempty"`
	PersonMemberID *int64 `json:"person_member_id,omitempty"`

	// Staff: pay or leave for someone who works for the household (Person: a name or a role word).
	StaffKind string  `json:"staff_kind,omitempty"` // salary | advance | bonus | leave | "" (pay: salary when it fits, else asked)
	Days      float64 `json:"days,omitempty"`

	// Loan with a person outside the household (Person): lent | borrowed | repaid_to_me | repaid_by_me,
	// and whether it is from before the app (LoanEarlier: "Ravi owes me 10,000").
	LoanKind    string `json:"loan_kind,omitempty"`
	LoanEarlier bool   `json:"loan_earlier,omitempty"`
	// Gift to or from a person (Person): given | received, at an occasion.
	GiftDir  string `json:"gift_dir,omitempty"`
	Occasion string `json:"occasion,omitempty"`

	// Reminder.
	ReminderKind string `json:"reminder_kind,omitempty"` // refund | todo
	Text         string `json:"text,omitempty"`
	DueOn        string `json:"due_on,omitempty"` // YYYY-MM-DD

	// Question.
	Scope string `json:"scope,omitempty"` // trip | today | week | month | last_month | year

	// Context. A trip has a place; a budgeted event or project has a name, a kind and a budget.
	Place       string `json:"place,omitempty"`
	Name        string `json:"name,omitempty"`
	ContextKind string `json:"context_kind,omitempty"` // trip | event | project | other
	BudgetPaise int64  `json:"budget_paise,omitempty"`
	StartsOn    string `json:"starts_on,omitempty"`
	EndsOn      string `json:"ends_on,omitempty"`

	Confidence float64  `json:"confidence"`
	Unsure     []string `json:"unsure,omitempty"` // why the reading is not sure

	staffDone bool // already routed to staff: an expense, not another staff lookup
}

// Sure is the confidence at or above which a deterministic reading acts without asking.
const Sure = 0.8

func (in *Intent) unsure(why string, conf float64) {
	in.Unsure = append(in.Unsure, why)
	if in.Confidence > conf {
		in.Confidence = conf
	}
}

var (
	spaceRun  = regexp.MustCompile(`\s+`)
	cleanSpan = regexp.MustCompile(`[^\p{L}\p{N}₹.,/?'&@ -]+`)
)

// normalise lowercases and squashes whitespace. Byte offsets of the result index the result only.
func normalise(s string) string {
	s = strings.ReplaceAll(s, "’", "'")
	s = cleanSpan.ReplaceAllString(s, " ")
	return strings.TrimSpace(spaceRun.ReplaceAllString(strings.ToLower(s), " "))
}

// Parse reads a transcript deterministically. now fixes "Friday", "tomorrow" and "this month".
func Parse(transcript string, now time.Time) Intent {
	t := normalise(transcript)
	today := dateOf(now)
	in := Intent{Intent: Unknown, Confidence: 0.9}
	if t == "" {
		in.Confidence = 0
		return in
	}
	amt, amtText, amtCount := findAmount(t)
	in.AmountPaise, in.AmountText = amt, amtText
	if amtCount > 1 {
		in.unsure("more than one amount", 0.6)
	}

	switch {
	case isQuestion(t):
		in.Intent = Question
		parseQuestion(t, &in)
	case isReminder(t):
		in.Intent = Reminder
		parseReminder(t, today, &in)
	case amt > 0 && isBudgetContext(t):
		in.Intent = Context
		parseBudgetContext(t, amtText, today, &in)
	case amt > 0 && isLoan(t):
		in.Intent = Loan
		parseLoan(t, &in)
	case amt > 0 && isGift(t):
		in.Intent = Gift
		parseGift(t, &in)
	case isStaff(t, amt):
		in.Intent = Staff
		in.AmountPaise = parseStaff(t, amt, &in)
	case amt > 0 && isFloat(t):
		in.Intent = Float
		parseFloat(t, &in)
	case amt > 0 && isSplit(t):
		in.Intent = Split
		in.SpentFor = "shared"
		parseSpend(t, &in)
		in.SplitWith = splitWith(t)
		if len(in.SplitWith) == 0 && !strings.Contains(t, "ways") {
			in.unsure("split with whom?", 0.6)
		}
	case amt == 0 && isContext(t):
		in.Intent = Context
		parseContext(t, today, &in)
	case amt > 0:
		in.Intent = Expense
		parseSpend(t, &in)
		if !hasSpendWord(t) && in.What == "" && in.Counterparty == "" {
			in.unsure("not clearly a spend", 0.5)
		}
	default:
		in.Confidence = 0.2
		in.Unsure = append(in.Unsure, "no amount or known phrase")
	}
	if (in.Intent == Expense || in.Intent == Split || in.Intent == Float || in.Intent == Loan || in.Intent == Gift || in.Intent == Staff && in.StaffKind != "leave") && in.AmountPaise <= 0 {
		in.unsure("no amount", 0.3)
	}
	return in
}

// ---------------------------------------------------------------------------
// Amounts

var (
	// digits with an optional currency mark and multiplier: ₹450, rs 1,200.50, 5k, 1.2 lakh, 2l
	amountRe = regexp.MustCompile(`(?:(₹|rs\.?|inr|rupees?)\s*)?(\d[\d,]*(?:\.\d+)?)\s*(k|thousand|hazaa?r|hajaa?r|lakhs?|lacs?|l|crores?|cr)?(?:\s*(rupees?|rupaye|rupay|rs|bucks))?\b`)
	ordinal  = regexp.MustCompile(`^(st|nd|rd|th|am|pm|:|/|-\d|%|x\b)`)
	months   = `(jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec)[a-z]*`
	monthRe  = regexp.MustCompile(`^\s*` + months + `\b`)
	monthEnd = regexp.MustCompile(months + `\s*$`)
	// A bare 20xx is a year only where a year goes ("in 2025", "since 2024", "march 2025"); otherwise
	// "lent Ravi 2000" is ₹2,000.
	yearLead = regexp.MustCompile(`\b(in|since|year|of|till|until|by|fy|ay|before|after|from|during)\s*$`)
	acctLead = regexp.MustCompile(`(ending|ending in|card|a/c|acct|account|xx|no\.?|number|ending with|last)\s*$`)
)

var multipliers = map[string]int64{
	"k": 1000, "thousand": 1000, "hazar": 1000, "hazaar": 1000, "hajar": 1000, "hajaar": 1000,
	"lakh": 100000, "lakhs": 100000, "lac": 100000, "lacs": 100000, "l": 100000,
	"crore": 10000000, "crores": 10000000, "cr": 10000000,
}

type amountHit struct {
	paise  int64
	text   string
	strong bool // a currency mark, multiplier or "rupees" says it is money
}

// findAmount returns the amount the transcript says and how many money-like numbers it holds.
// Digits (with commas and decimals), k / thousand / lakh / crore multipliers and number words in
// English and Hindi are read. Dates, times, ordinals and account digits are not amounts.
func findAmount(t string) (int64, string, int) {
	var hits []amountHit
	for _, m := range amountRe.FindAllStringSubmatchIndex(t, -1) {
		start, end := m[0], m[1]
		numS, numE := m[4], m[5]
		num := t[numS:numE]
		after := t[end:]
		before := t[:start]
		if m[2] < 0 && m[6] < 0 && m[8] < 0 {
			// A bare number: skip dates, times, ordinals and account numbers.
			if ordinal.MatchString(t[numE:]) || monthRe.MatchString(after) || monthEnd.MatchString(before) ||
				acctLead.MatchString(before) || (len(num) == 4 && !strings.ContainsAny(num, ",.") && strings.HasPrefix(num, "20") && yearLead.MatchString(before)) {
				continue
			}
		}
		base, err := money.ParsePaise(strings.TrimRight(num, ".,"))
		if err != nil || base <= 0 {
			continue
		}
		h := amountHit{paise: base, text: strings.TrimSpace(t[start:end]), strong: m[2] >= 0 || m[6] >= 0 || m[8] >= 0}
		if m[6] >= 0 {
			mult := multipliers[t[m[6]:m[7]]]
			if mult == 0 {
				continue
			}
			h.paise = base * mult
		}
		hits = append(hits, h)
	}
	for _, w := range wordAmounts(t) {
		hits = append(hits, w)
	}
	if len(hits) == 0 {
		return 0, "", 0
	}
	best := hits[0]
	for _, h := range hits[1:] {
		if h.strong && !best.strong {
			best = h
		}
	}
	n := 0
	for _, h := range hits {
		if h.paise != best.paise {
			n++
		}
	}
	return best.paise, best.text, n + 1
}

var unitWords = map[string]int64{
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
	"ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15, "sixteen": 16,
	"seventeen": 17, "eighteen": 18, "nineteen": 19, "twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
	"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90,
	// Hindi (Hinglish spellings). "do" (2) only counts before a scale word.
	"ek": 1, "do": 2, "teen": 3, "char": 4, "chaar": 4, "paanch": 5, "panch": 5, "chhe": 6, "chhah": 6,
	"saat": 7, "aath": 8, "nau": 9, "das": 10, "gyarah": 11, "barah": 12, "pandrah": 15, "bees": 20,
	"pachees": 25, "pachchees": 25, "tees": 30, "chalis": 40, "chaalis": 40, "pachaas": 50, "pachas": 50,
	"sattar": 70, "assi": 80, "nabbe": 90, "dedh": -150, "dhai": -250, "sava": -125, "saadhe": -1,
}

var scaleWords = map[string]int64{
	"hundred": 100, "sau": 100, "thousand": 1000, "hazaar": 1000, "hazar": 1000, "hajar": 1000,
	"lakh": 100000, "lakhs": 100000, "lac": 100000, "crore": 10000000,
}

var rupeeWords = map[string]bool{"rupees": true, "rupee": true, "rupaye": true, "rupay": true, "rs": true, "bucks": true}

// wordAmounts reads amounts said in words: "five hundred", "two thousand five hundred", "paanch
// sau", "do hazaar", "dedh lakh" (1.5 lakh), "dhai hazaar" (2.5 thousand). A run must hold a scale
// word or be followed by "rupees", so a stray "one" or "do" is never an amount.
func wordAmounts(t string) []amountHit {
	words := strings.Fields(t)
	var out []amountHit
	for i := 0; i < len(words); {
		j, total, cur := i, int64(0), int64(0)
		frac := int64(0) // dedh / dhai / sava: paise-of-a-unit times 100 (150 = 1.5)
		scaled := false
		for j < len(words) {
			w := words[j]
			if u, ok := unitWords[w]; ok {
				if u < 0 {
					if u == -1 { // saadhe N: N and a half
						frac = 50
					} else {
						frac = -u
					}
				} else {
					cur += u
				}
				j++
				continue
			}
			if s, ok := scaleWords[w]; ok && (cur > 0 || frac > 0) {
				if frac > 0 && cur == 0 {
					total += frac * s / 100
				} else {
					v := cur * s
					if frac == 50 {
						v += s / 2
					}
					if s >= 1000 {
						total += v
					} else {
						total += v
					}
				}
				cur, frac, scaled = 0, 0, true
				j++
				continue
			}
			if w == "and" && (cur > 0 || total > 0) && j+1 < len(words) {
				if _, ok := unitWords[words[j+1]]; ok {
					j++
					continue
				}
			}
			break
		}
		total += cur
		if j > i && total > 0 {
			follows := j < len(words) && rupeeWords[words[j]]
			// "do" alone is the English verb.
			if (scaled || follows) && !(j-i == 1 && words[i] == "do") {
				text := strings.Join(words[i:j], " ")
				if follows {
					text += " " + words[j]
				}
				out = append(out, amountHit{paise: total * 100, text: text, strong: true})
			}
			i = j
			continue
		}
		i++
	}
	return out
}

// ---------------------------------------------------------------------------
// Dates

func dateOf(t time.Time) time.Time {
	l := t.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, IST)
}

var weekdays = map[string]time.Weekday{
	"sunday": time.Sunday, "sun": time.Sunday, "ravivar": time.Sunday, "itvaar": time.Sunday,
	"monday": time.Monday, "mon": time.Monday, "somvar": time.Monday,
	"tuesday": time.Tuesday, "tue": time.Tuesday, "tues": time.Tuesday, "mangalvar": time.Tuesday,
	"wednesday": time.Wednesday, "wed": time.Wednesday, "budhvar": time.Wednesday,
	"thursday": time.Thursday, "thu": time.Thursday, "thurs": time.Thursday, "guruvar": time.Thursday,
	"friday": time.Friday, "fri": time.Friday, "shukravar": time.Friday,
	"saturday": time.Saturday, "sat": time.Saturday, "shanivar": time.Saturday,
}

var monthNums = map[string]time.Month{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7,
	"aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}

var (
	dayMonth  = regexp.MustCompile(`\b(\d{1,2})(?:st|nd|rd|th)?\s+(?:of\s+)?` + months + `\b`)
	monthDay  = regexp.MustCompile(`\b` + months + `\s+(\d{1,2})(?:st|nd|rd|th)?\b`)
	dayOnly   = regexp.MustCompile(`\b(\d{1,2})(st|nd|rd|th)\b`)
	inDays    = regexp.MustCompile(`\bin (\d{1,2}|a|one|two|three|four|five|six|seven) (day|days|week|weeks)\b`)
	numericDt = regexp.MustCompile(`\b(\d{1,2})[/-](\d{1,2})(?:[/-](\d{2,4}))?\b`)
)

var smallNums = map[string]int{"a": 1, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7}

// findDate reads the first date the phrase names, relative to today. ok is false when none.
func findDate(s string, today time.Time) (time.Time, bool) {
	switch {
	case containsWord(s, "today") || containsWord(s, "aaj"):
		return today, true
	case containsWord(s, "tomorrow") || containsWord(s, "tmrw") || strings.Contains(s, "kal tak") || containsWord(s, "kal"):
		return today.AddDate(0, 0, 1), true
	case containsWord(s, "parso") || strings.Contains(s, "day after tomorrow"):
		return today.AddDate(0, 0, 2), true
	case strings.Contains(s, "next week") || strings.Contains(s, "agle hafte"):
		return today.AddDate(0, 0, 7), true
	case strings.Contains(s, "end of the month") || strings.Contains(s, "end of month") || strings.Contains(s, "month end"):
		return time.Date(today.Year(), today.Month()+1, 0, 0, 0, 0, 0, IST), true
	}
	if m := inDays.FindStringSubmatch(s); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			n = smallNums[m[1]]
		}
		if strings.HasPrefix(m[2], "week") {
			n *= 7
		}
		return today.AddDate(0, 0, n), true
	}
	if m := dayMonth.FindStringSubmatch(s); m != nil {
		d, _ := strconv.Atoi(m[1])
		return nextDate(today, monthNums[m[2][:3]], d)
	}
	if m := monthDay.FindStringSubmatch(s); m != nil {
		d, _ := strconv.Atoi(m[2])
		return nextDate(today, monthNums[m[1][:3]], d)
	}
	if m := numericDt.FindStringSubmatch(s); m != nil {
		d, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if m[3] != "" {
			y, _ := strconv.Atoi(m[3])
			if y < 100 {
				y += 2000
			}
			dt := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, IST)
			if dt.Day() == d && mo >= 1 && mo <= 12 {
				return dt, true
			}
		} else if mo >= 1 && mo <= 12 {
			return nextDate(today, time.Month(mo), d)
		}
	}
	for _, w := range strings.Fields(s) {
		if wd, ok := weekdays[w]; ok {
			n := (int(wd) - int(today.Weekday()) + 7) % 7
			if n == 0 {
				n = 7
			}
			return today.AddDate(0, 0, n), true
		}
	}
	if m := dayOnly.FindStringSubmatch(s); m != nil {
		d, _ := strconv.Atoi(m[1])
		if d >= 1 && d <= 31 {
			dt := time.Date(today.Year(), today.Month(), d, 0, 0, 0, 0, IST)
			if dt.Before(today) {
				dt = time.Date(today.Year(), today.Month()+1, d, 0, 0, 0, 0, IST)
			}
			return dt, dt.Day() == d
		}
	}
	return time.Time{}, false
}

// nextDate is day d of month m on or after today (this year, else next).
func nextDate(today time.Time, m time.Month, d int) (time.Time, bool) {
	if m == 0 || d < 1 || d > 31 {
		return time.Time{}, false
	}
	dt := time.Date(today.Year(), m, d, 0, 0, 0, 0, IST)
	if dt.Day() != d {
		return time.Time{}, false
	}
	if dt.Before(today) {
		dt = dt.AddDate(1, 0, 0)
	}
	return dt, true
}

func ymd(t time.Time) string { return t.Format("2006-01-02") }

func containsWord(s, w string) bool {
	for _, f := range strings.Fields(s) {
		if strings.Trim(f, ".,?!") == w {
			return true
		}
	}
	return false
}

func hasAnyWord(s string, ws ...string) bool {
	for _, w := range ws {
		if strings.Contains(w, " ") {
			if strings.Contains(s, w) {
				return true
			}
			continue
		}
		if containsWord(s, w) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Questions

func isQuestion(t string) bool {
	return strings.HasPrefix(t, "how much") || strings.Contains(t, "how much have") || strings.Contains(t, "how much did") ||
		strings.Contains(t, "how much this") || hasAnyWord(t, "kitna", "kitne", "kitni") ||
		strings.HasPrefix(t, "what did i spend") || strings.HasPrefix(t, "what have i spent") ||
		strings.HasPrefix(t, "total spent") || strings.HasPrefix(t, "total spend")
}

var questionCategory = regexp.MustCompile(`\b(?:on|for|in)\s+([a-z][a-z ]*?)(?:\s+(?:this|last|is|so far|today|in|during)\b|\?|$)`)
var hinglishCategory = regexp.MustCompile(`\b([a-z]+)\s+(?:pe|par|pr)\b`)

func parseQuestion(t string, in *Intent) {
	switch {
	case hasAnyWord(t, "trip", "safar", "yatra", "holiday", "vacation"):
		in.Scope = "trip"
	case hasAnyWord(t, "today", "aaj"):
		in.Scope = "today"
	case strings.Contains(t, "last month") || strings.Contains(t, "pichhle mahine") || strings.Contains(t, "pichle mahine"):
		in.Scope = "last_month"
	case strings.Contains(t, "this week") || strings.Contains(t, "is hafte"):
		in.Scope = "week"
	case strings.Contains(t, "this year") || strings.Contains(t, "is saal"):
		in.Scope = "year"
	case strings.Contains(t, "this month") || strings.Contains(t, "is mahine") || strings.Contains(t, "month"):
		in.Scope = "month"
	}
	if in.Scope != "trip" {
		cat := ""
		if m := questionCategory.FindStringSubmatch(t); m != nil {
			cat = strings.TrimSpace(m[1])
		} else if m := hinglishCategory.FindStringSubmatch(t); m != nil {
			cat = m[1]
		}
		switch cat {
		case "", "this", "the", "me", "i", "it", "month", "this month", "week", "year", "today", "total":
		default:
			cat = strings.TrimPrefix(cat, "the ")
			in.Category = cat
		}
	}
	if in.Scope == "" {
		in.Scope = "month"
		if in.Category == "" {
			in.unsure("which period?", 0.7)
		}
	}
	in.AmountPaise, in.AmountText = 0, ""
	in.Unsure = removeUnsure(in.Unsure, "more than one amount")
}

func removeUnsure(list []string, why string) []string {
	var out []string
	for _, w := range list {
		if w != why {
			out = append(out, w)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Reminders

func isReminder(t string) bool {
	return hasAnyWord(t, "remind", "reminder", "yaad") || strings.HasPrefix(t, "don't let me forget") ||
		strings.HasPrefix(t, "follow up") || strings.HasPrefix(t, "check if")
}

var (
	refundIf   = regexp.MustCompile(`\bif\s+(.+?)\s+(?:hasn't|has not|hasnt|haven't|have not|havent|doesn't|does not|didn't|did not|won't|isn't|ne)\b`)
	refundFrom = regexp.MustCompile(`\brefund (?:from|by|of)\s+([a-z0-9&@.' -]+?)(?:\s+(?:by|before|till|until|on|of|for|tak)\b|$)`)
	refundOf   = regexp.MustCompile(`\b([a-z0-9&.'-]+)\s+(?:ka |ke |ki )?refund\b`)
	todoRe     = regexp.MustCompile(`\b(?:remind me to|remind me about|reminder to|reminder for|remind me)\s+(.+)$`)
	dueTail    = regexp.MustCompile(`\s+(?:by|before|on|till|until|tak|next|in|tomorrow|kal|today)\b.*$`)
)

func parseReminder(t string, today time.Time, in *Intent) {
	if d, ok := findDate(t, today); ok {
		in.DueOn = ymd(d)
	}
	if hasAnyWord(t, "refund", "refunded", "refunds", "money back", "paisa wapas", "paise wapas", "wapas") {
		in.ReminderKind = "refund"
		merchant := ""
		if m := refundIf.FindStringSubmatch(t); m != nil {
			merchant = m[1]
		} else if m := refundFrom.FindStringSubmatch(t); m != nil {
			merchant = m[1]
		} else if m := refundOf.FindStringSubmatch(t); m != nil && !hasAnyWord(m[1], "the", "my", "a", "me", "for", "of", "about") {
			merchant = m[1]
		}
		merchant = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(merchant, "the "), "my "))
		in.Counterparty = merchant
		if merchant == "" {
			in.unsure("refund from whom?", 0.6)
		}
		in.Text = "Refund"
		if merchant != "" {
			in.Text = "Refund from " + merchant
		}
	} else {
		in.ReminderKind = "todo"
		text := t
		if m := todoRe.FindStringSubmatch(t); m != nil {
			text = m[1]
		}
		text = strings.TrimSpace(dueTail.ReplaceAllString(text, ""))
		in.Text = text
		if text == "" {
			in.unsure("remind about what?", 0.5)
		}
	}
	if in.DueOn == "" {
		in.unsure("by when?", 0.7)
	}
	// An amount in a reminder is the money expected; it never has to be there.
	in.Unsure = removeUnsure(in.Unsure, "more than one amount")
}

// ---------------------------------------------------------------------------
// Cash floats: "gave Mom 5000 cash", "Mom ko 5000 cash diye", "handed 2k to Dad for the house"

var (
	floatGave   = regexp.MustCompile(`\b(?:gave|given|give|handed|handed over|left)\s+(?:to\s+)?([a-z]+)\s+(?:₹|rs\.?|inr)?\s*(?:\d|[a-z]+\s+(?:hundred|thousand|sau|hazaa?r|lakh))`)
	floatGaveTo = regexp.MustCompile(`\b(?:gave|given|handed|handed over|left)\b.*?\bto\s+([a-z]+)\b`)
	floatKo     = regexp.MustCompile(`\b([a-z]+)\s+ko\b`)
)

func isFloat(t string) bool {
	return floatGave.MatchString(t) || floatGaveTo.MatchString(t) ||
		(floatKo.MatchString(t) && hasAnyWord(t, "diya", "diye", "de", "di", "dia", "diye hai", "diye hain"))
}

var notPeople = map[string]bool{"the": true, "a": true, "an": true, "my": true, "cash": true, "rs": true,
	"rupees": true, "money": true, "him": true, "her": true, "them": true, "it": true, "me": true, "back": true}

func parseFloat(t string, in *Intent) {
	person := ""
	if m := floatGave.FindStringSubmatch(t); m != nil && !notPeople[m[1]] {
		person = m[1]
	} else if m := floatGaveTo.FindStringSubmatch(t); m != nil && !notPeople[m[1]] {
		person = m[1]
	} else if m := floatKo.FindStringSubmatch(t); m != nil && !notPeople[m[1]] {
		person = m[1]
	}
	in.Person = person
	in.PaidWith = "cash"
	if person == "" {
		in.unsure("given to whom?", 0.5)
	}
	if !hasAnyWord(t, "cash", "naqad", "nakad", "nakit", "notes") {
		// Without "cash" it may have been a UPI transfer.
		in.unsure("cash?", 0.7)
	}
	if m := forWhat.FindStringSubmatch(t); m != nil {
		in.What = cleanWhat(m[1])
	}
}

// ---------------------------------------------------------------------------
// Splits

func isSplit(t string) bool {
	return hasAnyWord(t, "split", "splitted", "splitting", "share", "shared", "batwara", "aadha", "half")
}

var (
	splitWithRe = regexp.MustCompile(`\b(?:split|shared?|splitting)\s+(?:it\s+|this\s+|equally\s+)?(?:with|between|among|amongst)\s+(.+?)(?:\s+(?:for|at|on|from|by|using|via|paid|in cash|cash)\b|$)`)
	saathRe     = regexp.MustCompile(`\b([a-z]+(?:\s+(?:aur|and|&)\s+[a-z]+)*)\s+ke\s+saath\b`)
)

func splitWith(t string) []string {
	var raw string
	if m := splitWithRe.FindStringSubmatch(t); m != nil {
		raw = m[1]
	} else if m := saathRe.FindStringSubmatch(t); m != nil {
		raw = m[1]
	}
	if raw == "" {
		return nil
	}
	raw = strings.NewReplacer(" and ", ",", " aur ", ",", " & ", ",", "&", ",").Replace(" " + raw + " ")
	var out []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		p = strings.TrimPrefix(p, "with ")
		if p == "" || p == "me" || p == "myself" || p == "i" || notPeople[p] {
			continue
		}
		out = append(out, p)
	}
	return out
}

// ---------------------------------------------------------------------------
// Contexts: "in Goa till Sunday with the ACM folks", "going to Pune from Friday to Sunday"

var (
	ctxIn    = regexp.MustCompile(`\b(?:in|at|to)\s+([a-z][a-z]+(?:\s+[a-z][a-z]+)?)\s+(?:till|until|untill|from|for|tak|through)\b`)
	ctxTrip  = regexp.MustCompile(`\b(?:trip|travel(?:ling)?|going|jaa rahe|ja rahe)\s+to\s+([a-z][a-z]+)\b`)
	ctxTrip2 = regexp.MustCompile(`\b([a-z][a-z]+)\s+trip\b`)
	ctxUntil = regexp.MustCompile(`^.*\b(?:till|until|untill|tak|to|through)\s+(.+?)$`)
	ctxFrom  = regexp.MustCompile(`\bfrom\s+(.+?)\s+(?:to|till|until)\b`)
)

func isContext(t string) bool {
	return ctxIn.MatchString(t) || ctxTrip.MatchString(t) || ctxTrip2.MatchString(t)
}

func parseContext(t string, today time.Time, in *Intent) {
	place := ""
	if m := ctxIn.FindStringSubmatch(t); m != nil {
		place = m[1]
	} else if m := ctxTrip.FindStringSubmatch(t); m != nil {
		place = m[1]
	} else if m := ctxTrip2.FindStringSubmatch(t); m != nil && !hasAnyWord(m[1], "the", "a", "my", "this", "our", "office", "work") {
		place = m[1]
	}
	in.Place = titleCase(place)
	in.StartsOn = ymd(today)
	if m := ctxFrom.FindStringSubmatch(t); m != nil {
		if d, ok := findDate(m[1], today); ok {
			in.StartsOn = ymd(d)
		}
	}
	if m := ctxUntil.FindStringSubmatch(t); m != nil {
		if d, ok := findDate(m[1], today); ok {
			in.EndsOn = ymd(d)
		}
	}
	in.ContextKind = "trip"
	if in.Place == "" {
		in.unsure("where?", 0.5)
	}
	if in.EndsOn == "" {
		in.unsure("till when?", 0.75)
	}
}

// Budgeted contexts that aren't travel: "wedding budget 5 lakh", "start a project for the kitchen
// renovation, budget 2 lakh", "Diwali party budget 30k", "ganpati puja ka budget 25 hazaar". The
// budget is the amount said; the name is the words around it.
var (
	budgetWord   = regexp.MustCompile(`\bbudget\b`)
	budgetFor    = regexp.MustCompile(`\b(?:project|context|event)\s+(?:for|called|named)\s+(.+?)(?:\s*,|\s+budget\b|$)`)
	budgetUntil  = regexp.MustCompile(`\b(?:till|until|untill|tak)\s+(.+?)$`)
	budgetFrom   = regexp.MustCompile(`\bfrom\s+(.+?)\s+(?:to|till|until)\b`)
	budgetDates  = regexp.MustCompile(`\s+\b(?:from|till|until|untill|tak|starting|by)\b.*$`)
	budgetFiller = map[string]bool{"start": true, "starting": true, "started": true, "new": true, "a": true, "an": true,
		"the": true, "my": true, "our": true, "for": true, "of": true, "set": true, "setting": true, "create": true,
		"make": true, "is": true, "ka": true, "ki": true, "ke": true, "with": true, "up": true, "budget": true,
		"rs": true, "rs.": true, "inr": true, "₹": true, "rupees": true, "and": true, "please": true, "context": true,
		"total": true, "around": true, "about": true, "approx": true, "it": true, "this": true}
	// Spend verbs say the money already went: "spent 5k from the party budget" is an expense.
	budgetSpent = []string{"paid", "spent", "bought", "gave", "diye", "diya", "kharcha", "kharch", "kharida", "liya", "lagaye"}
	eventWords  = []string{"wedding", "weddings", "shaadi", "shadi", "party", "function", "puja", "pooja", "birthday",
		"anniversary", "reception", "sangeet", "engagement", "mehendi", "mehndi", "haldi", "festival"}
	projectWords = []string{"renovation", "renovations", "renovate", "repair", "repairs", "project", "interior", "interiors",
		"remodel", "remodelling", "construction", "painting", "makeover"}
)

func isBudgetContext(t string) bool {
	return budgetWord.MatchString(t) && !hasAnyWord(t, budgetSpent...)
}

// ContextKindFor names the kind of a budgeted context from its words.
func ContextKindFor(s string) string {
	s = normalise(s)
	switch {
	case hasAnyWord(s, eventWords...):
		return "event"
	case hasAnyWord(s, projectWords...):
		return "project"
	}
	return "other"
}

func budgetName(s, amtText string) string {
	if amtText != "" {
		s = strings.Replace(s, amtText, " ", 1)
	}
	s = budgetDates.ReplaceAllString(s, "")
	var ws []string
	for _, w := range strings.Fields(strings.NewReplacer(",", " ", ".", " ").Replace(s)) {
		if !budgetFiller[w] {
			ws = append(ws, w)
		}
	}
	if len(ws) > 6 {
		ws = ws[:6]
	}
	return titleCase(strings.Join(ws, " "))
}

func parseBudgetContext(t, amtText string, today time.Time, in *Intent) {
	in.BudgetPaise = in.AmountPaise
	name := ""
	if m := budgetFor.FindStringSubmatch(t); m != nil {
		name = budgetName(m[1], amtText)
	}
	if name == "" {
		loc := budgetWord.FindStringIndex(t)
		name = budgetName(t[:loc[0]], amtText)
		if name == "" {
			name = budgetName(t[loc[1]:], amtText)
		}
	}
	in.Name = name
	in.ContextKind = ContextKindFor(t)
	in.StartsOn = ymd(today)
	if m := budgetFrom.FindStringSubmatch(t); m != nil {
		if d, ok := findDate(m[1], today); ok {
			in.StartsOn = ymd(d)
		}
	}
	if m := budgetUntil.FindStringSubmatch(t); m != nil {
		if d, ok := findDate(m[1], today); ok {
			in.EndsOn = ymd(d)
		}
	}
	if in.Name == "" {
		in.unsure("what is the budget for?", 0.5)
	}
}

// ---------------------------------------------------------------------------
// Spends

var spendWords = []string{"paid", "pay", "spent", "spend", "bought", "buy", "gave", "kharcha", "kharch", "kharche",
	"diye", "diya", "lagaye", "lage", "laga", "cost", "for", "at", "on", "ke liye", "liya", "liye", "kharida", "kharide"}

func hasSpendWord(t string) bool { return hasAnyWord(t, spendWords...) }

var (
	forWhat    = regexp.MustCompile(`\bfor\s+(?:the\s+|a\s+|an\s+|my\s+)?([a-z][a-z' -]*?)(?:\s*,|\s+(?:at|from|on|via|using|with|split|in cash|cash|by|today|yesterday|and)\b|$)`)
	atWhere    = regexp.MustCompile(`\bat\s+(?:the\s+)?([a-z0-9][a-z0-9&' -]*?)(?:\s*,|\s+(?:for|from|on|via|using|with|split|in cash|cash|by|today|yesterday)\b|$)`)
	keLiye     = regexp.MustCompile(`\b([a-z]+)\s+(?:ke|ki|ka)\s+liye\b`)
	pe         = regexp.MustCompile(`\b([a-z]+)\s+(?:pe|par|mein|me)\s+(?:₹|rs\.?)?\s*\d`)
	leadWhat   = regexp.MustCompile(`^([a-z][a-z ]*?)\s+(?:₹|rs\.?|inr)?\s*\d`)
	fromAcct   = regexp.MustCompile(`\b(?:from|on|via|using|with|by|through|se)\s+(?:my\s+|the\s+)?([a-z0-9][a-z0-9 ]*?\b(?:card|account|a/c|acct|bank|upi|gpay|google pay|phonepe|paytm|wallet|credit card|debit card)\b(?:\s+(?:ending\s+(?:in\s+)?)?\d{4})?)`)
	acctDigits = regexp.MustCompile(`\b(?:card|account|a/c|ending(?: in)?)\s+(\d{4})\b`)
	familyFor  = regexp.MustCompile(`\bfor (?:the |our )?(?:family|home|house|household|ghar)\b|\b(?:family|ghar|ghar ke|home) (?:ke|ka|ki) (?:liye|kharcha)\b|\bfamily ke liye\b|\bghar ke liye\b`)
)

var leadNoise = map[string]bool{"paid": true, "spent": true, "i": true, "i paid": true, "i spent": true, "maine": true,
	"bought": true, "paid rs": true, "spent rs": true, "gave": true, "rs": true, "total": true, "cash": true}

func parseSpend(t string, in *Intent) {
	switch {
	case hasAnyWord(t, "cash", "naqad", "nakad", "nakit", "in cash"):
		in.PaidWith = "cash"
	}
	if m := fromAcct.FindStringSubmatch(t); m != nil && in.PaidWith == "" {
		in.PaidWith, in.AccountHint = "account", strings.TrimSpace(m[1])
	}
	if m := acctDigits.FindStringSubmatch(t); m != nil && in.PaidWith != "cash" {
		in.PaidWith = "account"
		if !strings.Contains(in.AccountHint, m[1]) {
			in.AccountHint = strings.TrimSpace(in.AccountHint + " " + m[1])
		}
	}
	if familyFor.MatchString(t) && in.SpentFor == "" {
		in.SpentFor = "family"
	}
	if m := atWhere.FindStringSubmatch(t); m != nil {
		in.Counterparty = cleanWhat(m[1])
	}
	if m := forWhat.FindStringSubmatch(t); m != nil {
		w := cleanWhat(m[1])
		if !isFamilyWord(w) && !isPeopleWord(w) {
			in.What = w
		}
	}
	if in.What == "" {
		if m := keLiye.FindStringSubmatch(t); m != nil && !isFamilyWord(m[1]) {
			in.What = m[1]
		} else if m := pe.FindStringSubmatch(t); m != nil {
			in.What = m[1]
		} else if m := leadWhat.FindStringSubmatch(t); m != nil && !leadNoise[strings.TrimSpace(m[1])] {
			w := strings.TrimSpace(m[1])
			for _, p := range []string{"paid ", "spent ", "i paid ", "i spent ", "maine "} {
				w = strings.TrimPrefix(w, p)
			}
			if !leadNoise[w] {
				in.What = w
			}
		}
	}
	if in.What == "" && in.Counterparty == "" {
		// "paid 200 cash auto": the words after the amount.
		words := strings.Fields(t)
		for i, w := range words {
			if strings.ContainsAny(w, "0123456789") && i+1 < len(words) {
				rest := []string{}
				for _, x := range words[i+1:] {
					if x == "cash" || x == "rs" || x == "rupees" || x == "in" || x == "k" || x == "for" || x == "diye" || x == "diya" {
						continue
					}
					rest = append(rest, x)
				}
				if len(rest) > 0 && len(rest) <= 3 {
					in.What = strings.Join(rest, " ")
				}
				break
			}
		}
	}
	in.Category = CategoryFor(in.What + " " + in.Counterparty)
	if in.Category == "" {
		in.Category = CategoryFor(t)
	}
}

func isFamilyWord(w string) bool {
	switch w {
	case "family", "the family", "home", "house", "household", "ghar", "our family":
		return true
	}
	return false
}

func isPeopleWord(w string) bool { return notPeople[w] }

func cleanWhat(s string) string {
	s = strings.TrimSpace(s)
	for _, suf := range []string{" today", " yesterday", " just now", " so far", " please"} {
		s = strings.TrimSuffix(s, suf)
	}
	return strings.TrimSpace(s)
}

func titleCase(s string) string {
	ws := strings.Fields(s)
	for i, w := range ws {
		ws[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(ws, " ")
}

// categoryWords map words of a spend to a starter category (ledger.StarterCategories).
var categoryWords = []struct {
	cat   string
	words []string
}{
	{"Expenses:Transport:Cabs", []string{"auto", "rickshaw", "cab", "taxi", "uber", "ola", "rapido"}},
	{"Expenses:Transport:Fuel", []string{"petrol", "diesel", "fuel", "cng"}},
	{"Expenses:Transport:Public", []string{"bus", "metro", "train", "local", "toll", "parking"}},
	{"Expenses:Food:Delivery", []string{"swiggy", "zomato"}},
	{"Expenses:Food:Dining", []string{"lunch", "dinner", "breakfast", "restaurant", "cafe", "coffee", "chai", "tea", "snacks", "nashta", "khana", "ice cream", "icecream", "dessert"}},
	{"Expenses:Food:Groceries", []string{"groceries", "grocery", "sabzi", "sabji", "vegetables", "veggies", "fruits", "market", "kirana", "milk", "doodh", "ration", "bazaar", "mandi"}},
	{"Expenses:Health:Medical", []string{"medicine", "medicines", "doctor", "pharmacy", "chemist", "dawai", "dawa", "hospital", "clinic"}},
	{"Expenses:Home:Staff", []string{"maid", "cook", "bai", "driver", "watchman", "gardener", "staff"}},
	{"Expenses:Home:Maintenance", []string{"plumber", "electrician", "repair", "carpenter", "maintenance", "society"}},
	{"Expenses:Home:Rent", []string{"rent", "kiraya"}},
	{"Expenses:Utilities:Electricity", []string{"electricity", "bijli", "light bill"}},
	{"Expenses:Utilities:Gas", []string{"gas", "cylinder", "lpg"}},
	{"Expenses:Utilities:Mobile-Internet", []string{"recharge", "mobile", "internet", "broadband", "wifi"}},
	{"Expenses:Shopping:Clothes", []string{"clothes", "kapde", "shirt", "saree", "shoes"}},
	{"Expenses:Shopping:Household", []string{"utensils", "household", "cleaning", "detergent"}},
	{"Expenses:Education:Books", []string{"books", "book", "stationery"}},
	{"Expenses:Education:Fees", []string{"fees", "fee", "tuition", "coaching"}},
	{"Expenses:Entertainment:Outings", []string{"movie", "movies", "outing", "picnic"}},
	{"Expenses:Personal:Care", []string{"haircut", "salon", "parlour", "parlor", "barber"}},
	{"Expenses:Gifts", []string{"gift", "gifts", "shagun"}},
	{"Expenses:Donations", []string{"donation", "temple", "mandir", "daan", "gurudwara", "church"}},
}

// CategoryFor maps a spend's words to a starter category, "" when none is clear.
func CategoryFor(s string) string {
	s = normalise(s)
	for _, c := range categoryWords {
		for _, w := range c.words {
			if hasAnyWord(s, w) {
				return c.cat
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Staff: "gave the cook 2000 advance", "driver salary 18000 paid", "maid on leave 2 days",
// "Sunita ko 1000 advance diye", "Diwali bonus 5000 to the driver".

var (
	staffLeave = regexp.MustCompile(`\b(leave|chutti|chhutti|absent|didn'?t come|did not come|nahi aayi|nahi aaya|nahin aayi|nahin aaya)\b`)
	staffPay   = regexp.MustCompile(`\b(advance|udhaar|udhar|bonus|inaam|salary|salaries|pagar|tankha|tankhwah|wages?)\b`)
	staffDays  = regexp.MustCompile(`\b(\d+(?:\.5)?|one|two|three|four|five|ek|do|teen|char|paanch)\s*(?:days?|din)\b`)
	staffDayN  = map[string]float64{"one": 1, "ek": 1, "two": 2, "do": 2, "three": 3, "teen": 3, "four": 4, "char": 4, "five": 5, "paanch": 5}
)

func isStaff(t string, amt int64) bool {
	role := staff.HasRoleWord(t)
	if staffLeave.MatchString(t) {
		// Leave: a role word, or a name before the leave words ("Sunita on leave", "Ramesh didn't come").
		return role || leaveName(t) != ""
	}
	if amt <= 0 {
		return false
	}
	if role {
		return true // "paid the cook 8000", "gave driver 500 for petrol" (the kind is worked out later)
	}
	// A name with pay words: "gave Sunita 2000 advance", "Ramesh ko salary 15000 di".
	return staffPay.MatchString(t) && !strings.Contains(t, "credited") && (floatGave.MatchString(t) || floatKo.MatchString(t) || floatGaveTo.MatchString(t))
}

var leaveNameRe = regexp.MustCompile(`^([a-z]+)\s+(?:is\s+|was\s+|on\s+|ne\s+|ki\s+|ka\s+|took\s+|has\s+taken\s+)*(?:on\s+)?(?:leave|chutti|chhutti|absent|didn|did not|nahi|nahin)`)

func leaveName(t string) string {
	if m := leaveNameRe.FindStringSubmatch(t); m != nil && !notPeople[m[1]] && m[1] != "i" && m[1] != "we" {
		return m[1]
	}
	return ""
}

// parseStaff fills a staff reading and returns the amount (none for leave: "2 days" isn't money).
func parseStaff(t string, amt int64, in *Intent) int64 {
	in.PaidWith = ""
	if hasAnyWord(t, "cash", "naqad", "nakad") {
		in.PaidWith = "cash"
	}
	person := staff.RoleOf(t)
	if person == "" {
		person = leaveName(t)
	}
	if person == "" {
		if m := floatGave.FindStringSubmatch(t); m != nil && !notPeople[m[1]] {
			person = m[1]
		} else if m := floatGaveTo.FindStringSubmatch(t); m != nil && !notPeople[m[1]] {
			person = m[1]
		} else if m := floatKo.FindStringSubmatch(t); m != nil && !notPeople[m[1]] {
			person = m[1]
		}
	}
	in.Person = person
	if person == "" {
		in.unsure("who?", 0.5)
	}
	if staffLeave.MatchString(t) && !staffPay.MatchString(t) {
		in.StaffKind = "leave"
		in.Days = 1
		if m := staffDays.FindStringSubmatch(t); m != nil {
			if n, ok := staffDayN[m[1]]; ok {
				in.Days = n
			} else if f, err := strconv.ParseFloat(m[1], 64); err == nil && f > 0 && f <= 31 {
				in.Days = f
			}
		}
		in.AmountText = ""
		return 0
	}
	switch {
	case hasAnyWord(t, "advance", "udhaar", "udhar"):
		in.StaffKind = "advance"
	case hasAnyWord(t, "bonus", "inaam") || strings.Contains(t, "diwali"):
		in.StaffKind = "bonus"
	case hasAnyWord(t, "salary", "salaries", "pagar", "tankha", "tankhwah", "wage", "wages"):
		in.StaffKind = "salary"
	}
	if m := forWhat.FindStringSubmatch(t); m != nil {
		in.What = cleanWhat(m[1])
	}
	return amt
}

// ---------------------------------------------------------------------------
// Loans and gifts with people outside the household: "lent Ravi 2000 cash", "borrowed 5k from
// Ravi", "Ravi paid me back 2000", "Ravi owes me 10000 from March", "gave Priya 2100 shagun",
// "the Mehtas gave 5100 at the wedding".

var (
	loanRepaidToMe = regexp.MustCompile(`\b([a-z]+)\s+(?:paid|gave|returned|sent)\s+(?:me\s+)?(?:back|(?:.*\bback\b))|\bgot\b.*\bback\s+from\s+([a-z]+)|\b([a-z]+)\s+(?:ne\s+)?(?:.*\s)?(?:wapas|vapas|lauta)\s+(?:kiye|kiya|diye|diya|de diye)`)
	loanRepaidByMe = regexp.MustCompile(`\b(?:paid|gave|returned|sent)\s+([a-z]+)\s+(?:.*\s)?back\b|\b(?:paid|gave|returned)\s+(?:.*\s)?back\s+to\s+([a-z]+)|\breturned\s+(?:.*\s)?to\s+([a-z]+)`)
	loanLent       = regexp.MustCompile(`\blent\s+(?:to\s+)?([a-z]+)|\blend\s+([a-z]+)|\bloan(?:ed)?\s+to\s+([a-z]+)|\b(?:gave|given)\s+([a-z]+)\b.*\b(?:loan|udhaa?r)\b|\b(?:gave|given)\b.*\b(?:loan|udhaa?r)\s+to\s+([a-z]+)|\b([a-z]+)\s+ko\b.*\budhaa?r\s+(?:diya|diye|de diya|di)`)
	loanBorrowed   = regexp.MustCompile(`\bborrowed\b.*\bfrom\s+([a-z]+)|\bloan\s+from\s+([a-z]+)|\b([a-z]+)\s+se\b.*\budhaa?r\s+(?:liya|liye|li|le liya)`)
	loanOwesMe     = regexp.MustCompile(`\b([a-z]+)\s+owes\s+(?:me|us)\b`)
	loanIOwe       = regexp.MustCompile(`\b(?:i|we)\s+owe\s+([a-z]+)\b`)
	giftReceived   = regexp.MustCompile(`\b(?:the\s+)?([a-z]+)\s+(?:gave|sent|gifted)\s+(?:us|me)?\b|\bgot\b.*\bfrom\s+(?:the\s+)?([a-z]+)|\breceived\b.*\bfrom\s+(?:the\s+)?([a-z]+)`)
	giftGiven      = regexp.MustCompile(`\b(?:gave|given|gifted|sent)\s+(?:to\s+)?([a-z]+)\b|\bgift\s+(?:to|for)\s+([a-z]+)|\b([a-z]+)\s+ko\b`)
	giftWord       = regexp.MustCompile(`\b(gift|gifted|shagun|shagan|blessings|envelope|lifafa|eidi|wedding|birthday|anniversary|rakhi|diwali)\b`)
	occasionRe     = regexp.MustCompile(`\b(wedding|marriage|shaadi|engagement|birthday|anniversary|diwali|rakhi|holi|eid|christmas|housewarming|naming ceremony|baby shower|graduation|mundan)\b`)
)

func firstGroup(m []string) string {
	for _, g := range m[1:] {
		if g != "" && !notPeople[g] && g != "i" && g != "we" && g != "you" && g != "back" && g != "loan" {
			return g
		}
	}
	return ""
}

func isLoan(t string) bool {
	return loanLent.MatchString(t) || loanBorrowed.MatchString(t) || loanOwesMe.MatchString(t) || loanIOwe.MatchString(t) ||
		hasAnyWord(t, "back", "wapas", "vapas", "returned") && (loanRepaidToMe.MatchString(t) || loanRepaidByMe.MatchString(t))
}

func parseLoan(t string, in *Intent) {
	switch {
	case loanOwesMe.MatchString(t):
		in.LoanKind, in.LoanEarlier, in.Person = "lent", true, firstGroup(loanOwesMe.FindStringSubmatch(t))
	case loanIOwe.MatchString(t):
		in.LoanKind, in.LoanEarlier, in.Person = "borrowed", true, firstGroup(loanIOwe.FindStringSubmatch(t))
	case loanBorrowed.MatchString(t):
		in.LoanKind, in.Person = "borrowed", firstGroup(loanBorrowed.FindStringSubmatch(t))
	case loanLent.MatchString(t):
		in.LoanKind, in.Person = "lent", firstGroup(loanLent.FindStringSubmatch(t))
	case loanRepaidByMe.MatchString(t) && !strings.Contains(t, " me back") && !strings.Contains(t, "back from"):
		in.LoanKind, in.Person = "repaid_by_me", firstGroup(loanRepaidByMe.FindStringSubmatch(t))
	case loanRepaidToMe.MatchString(t):
		in.LoanKind, in.Person = "repaid_to_me", firstGroup(loanRepaidToMe.FindStringSubmatch(t))
	}
	if in.Person == "" {
		in.unsure("with whom?", 0.5)
	}
	if hasAnyWord(t, "cash", "naqad", "nakad", "notes") {
		in.PaidWith = "cash"
	} else if !in.LoanEarlier {
		// Without "cash" it may be a UPI transfer that shows up from the bank.
		in.unsure("cash?", 0.7)
	}
}

var strongGift = regexp.MustCompile(`\b(gift|gifted|shagun|shagan|blessings|envelope|lifafa|eidi)\b`)

// isGift: a gift word, or an occasion with someone giving ("the Mehtas gave 5100 at the wedding");
// "paid 5000 for the birthday dinner" stays a spend.
func isGift(t string) bool {
	return strongGift.MatchString(t) || giftWord.MatchString(t) && strings.Contains(" "+t+" ", " gave ")
}

func parseGift(t string, in *Intent) {
	switch {
	case giftReceived.MatchString(t) && !strings.HasPrefix(t, "gave") && !strings.HasPrefix(t, "i "):
		in.GiftDir, in.Person = "received", firstGroup(giftReceived.FindStringSubmatch(t))
	case giftGiven.MatchString(t):
		in.GiftDir, in.Person = "given", firstGroup(giftGiven.FindStringSubmatch(t))
	default:
		in.GiftDir = "given"
	}
	if in.Person == "" {
		in.unsure("who was the gift for?", 0.5)
	}
	if m := occasionRe.FindString(t); m != "" {
		if m == "marriage" || m == "shaadi" {
			m = "wedding"
		}
		in.Occasion = m
	}
	if hasAnyWord(t, "cash", "naqad", "nakad", "envelope", "lifafa", "shagun", "shagan") {
		in.PaidWith = "cash"
	}
}

// AmountIn is the amount words say ("6,000", "5k", "paanch hazaar"), read by code; 0 when none.
func AmountIn(text string) int64 {
	p, _, _ := findAmount(normalise(text))
	return p
}
