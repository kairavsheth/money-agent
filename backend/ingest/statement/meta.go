package statement

import (
	"regexp"
	"strings"
	"time"
)

var (
	entityLabelRe = regexp.MustCompile(`(?i)\b(?:account|a/?c|card|demat|folio|client|customer|ucc|cif|crn)\b\s*(?:no|number|num|id)?\.?\b`)
	mdRuleRe      = regexp.MustCompile(`^\s*\|?(?:\s*:?-{3,}:?\s*\|)+\s*:?-*:?\s*$`)
	weakLabelRe   = regexp.MustCompile(`(?i)^(?:customer|cif|crn)\b`)
	entityTokenRe = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9*\-]{3,}[A-Za-z0-9]`)
	// Space- or dash-grouped numbers, possibly masked: "4375 46XX XXXX 5774".
	entityGroupedRe = regexp.MustCompile(`(?:[0-9Xx*]{2,6}[ \-]){2,}[0-9Xx*]{2,6}`)
	entityDigitsRe  = regexp.MustCompile(`\b\d{9,18}\b`)
)

// extractEntity finds the account, card, demat or client number in the metadata lines above the
// table ("Account No : 50100123456789", "Card No: 4111XXXXXXXX1111").
func extractEntity(meta []string) string {
	// An account, card or client number wins over a customer ID (HDFC prints "Customer ID" above
	// "Account Number"; the customer ID is no account's number).
	for _, weak := range []bool{false, true} {
		for _, line := range meta {
			for _, m := range entityLabelRe.FindAllStringIndex(line, -1) {
				if weakLabelRe.MatchString(line[m[0]:m[1]]) != weak {
					continue
				}
				tail := line[m[1]:]
				if n := entityLabelRe.FindStringIndex(tail); n != nil {
					tail = tail[:n[0]] // stop at the next label on the line
				}
				for _, g := range entityGroupedRe.FindAllString(tail, -1) {
					if idChars(g) >= 8 && !dateLike(g) {
						return g
					}
				}
				for _, tok := range entityTokenRe.FindAllString(tail, -1) {
					if idChars(tok) >= 4 && !dateLike(tok) {
						return tok
					}
				}
			}
		}
	}
	// Any standalone long digit run (a bare account number).
	for _, line := range meta {
		if m := entityDigitsRe.FindString(line); m != "" {
			return m
		}
	}
	return ""
}

func idChars(tok string) int {
	n := 0
	for _, c := range tok {
		if (c >= '0' && c <= '9') || c == 'x' || c == 'X' || c == '*' {
			n++
		}
	}
	return n
}

var (
	periodLabelRe = regexp.MustCompile(`(?i)\b(?:period|statement\s+from|from\s+date|date\s+from|from)\b`)
	periodDateRe  = regexp.MustCompile(`(?i)\b\d{4}-\d{2}-\d{2}\b|\b\d{1,2}[-/.]\d{1,2}[-/.]\d{2,4}\b|\b\d{1,2}[-\s/][a-z]{3,9}[-\s/]\d{2,4}\b`)
)

// extractPeriod reads the first metadata line that labels a period and carries two dates
// ("Statement Period : 01/04/2026 to 30/04/2026", "Statement From : 01/05/2026  To: 31/05/2026").
func extractPeriod(meta []string) (from, to time.Time, ok bool) {
	for _, line := range meta {
		m := periodLabelRe.FindStringIndex(line)
		if m == nil {
			continue
		}
		var dates []time.Time
		for _, s := range periodDateRe.FindAllString(line[m[0]:], -1) {
			if d, ok := parseDate(s); ok {
				dates = append(dates, d)
				if len(dates) == 2 {
					break
				}
			}
		}
		if len(dates) < 2 {
			continue
		}
		if dates[0].After(dates[1]) {
			return time.Time{}, time.Time{}, false
		}
		return dates[0], dates[1], true
	}
	return time.Time{}, time.Time{}, false
}

// Balances are the figures a statement's summary block declares, in paise as printed.
type Balances struct {
	Opening      *int64 `json:"opening_paise,omitempty"`
	Closing      *int64 `json:"closing_paise,omitempty"`
	TotalDebits  *int64 `json:"total_debits_paise,omitempty"`
	TotalCredits *int64 `json:"total_credits_paise,omitempty"`
	DebitCount   *int64 `json:"debit_count,omitempty"`
	CreditCount  *int64 `json:"credit_count,omitempty"`
}

// extractBalances finds summary blocks: a label row ("Opening Balance  Debits  Credits  Closing Bal")
// followed by a row of values, split by the delimiter or, for fixed-width files (delim ""), by runs of
// two or more spaces.
func extractBalances(lines []string, delim string) Balances {
	var b Balances
	for i, line := range lines {
		labels := segments(line, delim)
		anchor := false
		for _, l := range labels {
			n := strings.ToLower(l)
			if strings.Contains(n, "opening") || strings.Contains(n, "closing") || strings.Contains(n, "count") {
				anchor = true
				break
			}
		}
		if !anchor {
			continue
		}
		// "Reward Points Summary" blocks reuse opening/closing labels for points, not money.
		k := i - 1
		for k >= 0 && strings.TrimSpace(lines[k]) == "" {
			k--
		}
		if k >= 0 {
			h := strings.ToLower(lines[k])
			if strings.Contains(h, "reward") || strings.Contains(h, "points summary") {
				continue
			}
		}
		j := i + 1
		for j < len(lines) && (strings.TrimSpace(lines[j]) == "" || mdRuleRe.MatchString(lines[j])) {
			j++ // blank lines, and a Markdown table's |---| rule
		}
		if j >= len(lines) {
			continue
		}
		values := segments(lines[j], delim)
		if !isValueRow(values) {
			continue
		}
		assignBalances(&b, labels, values)
	}
	return b
}

func segments(line, delim string) []string {
	var segs []string
	if delim != "" {
		for _, s := range splitLine(line, delim) {
			if s = strings.TrimSpace(s); s != "" {
				segs = append(segs, s)
			}
		}
	} else {
		segs = splitOnWideGaps(line)
	}
	// A card summary written as a sum ("Opening Bal - Payment + Purchases = Total Dues"): the operators
	// are not labels.
	out := segs[:0]
	for _, s := range segs {
		switch s {
		case "-", "+", "=", "−", "–":
		default:
			out = append(out, s)
		}
	}
	return out
}

func splitOnWideGaps(line string) []string {
	var segs []string
	var cur strings.Builder
	gap := 0
	for _, ch := range line {
		if ch == ' ' || ch == '\t' {
			gap++
			continue
		}
		if gap >= 2 && cur.Len() > 0 {
			segs = append(segs, cur.String())
			cur.Reset()
		} else if gap >= 1 && cur.Len() > 0 {
			cur.WriteByte(' ')
		}
		gap = 0
		cur.WriteRune(ch)
	}
	if cur.Len() > 0 {
		segs = append(segs, cur.String())
	}
	return segs
}

func isValueRow(values []string) bool {
	if len(values) == 0 {
		return false
	}
	amounts := 0
	for _, v := range values {
		if dateLike(v) {
			return false
		}
		if amountLike(v) {
			amounts++
		}
	}
	return amounts >= 1 && amounts*2 >= len(values)
}

func assignBalances(b *Balances, labels, values []string) {
	for i := 0; i < len(labels) && i < len(values); i++ {
		n := strings.ToLower(labels[i])
		var slot **int64
		var v int64
		var ok bool
		if strings.Contains(n, "count") {
			switch {
			case strings.Contains(n, "dr") || strings.Contains(n, "debit"):
				slot = &b.DebitCount
			case strings.Contains(n, "cr") || strings.Contains(n, "credit"):
				slot = &b.CreditCount
			default:
				continue
			}
			v, ok = parseCount(values[i])
		} else {
			switch {
			case strings.Contains(n, "opening"):
				slot = &b.Opening
			case strings.Contains(n, "closing") || strings.Contains(n, "total due"):
				slot = &b.Closing
			case strings.Contains(n, "debit"):
				slot = &b.TotalDebits
			case strings.Contains(n, "credit"):
				slot = &b.TotalCredits
			default:
				continue
			}
			v, _, ok = ParseAmount(values[i])
		}
		if ok && *slot == nil {
			*slot = &v
		}
	}
}

func parseCount(s string) (int64, bool) {
	var n int64
	seen := false
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n = n*10 + int64(c-'0')
			seen = true
		}
	}
	return n, seen
}

// Dues are what a card statement asks to be paid: by when, the minimum and the total. Any may be
// missing.
type Dues struct {
	DueDate    *time.Time
	MinimumDue *int64 // paise
	TotalDue   *int64 // paise
}

var (
	dueDateLabelRe  = regexp.MustCompile(`(?i)\b(?:payment\s+)?due\s+(?:date|by)\b`)
	minDueLabelRe   = regexp.MustCompile(`(?i)\bmin(?:imum|\.)?\s*(?:amount\s+|amt\.?\s+|payment\s+)?(?:due|payable)\b`)
	totalDueLabelRe = regexp.MustCompile(`(?i)\btotal\s+(?:amount\s+|amt\.?\s+)?(?:due|dues|payable)\b`)
	// What may sit between a label and its value on one line: separators, then a currency.
	dueGapRe    = regexp.MustCompile(`^[^A-Za-z0-9₹]{0,8}(?:(?i:rs\.?|inr|₹)\s*)?`)
	dueAmountRe = regexp.MustCompile(`^[0-9][0-9,]*(?:\.[0-9]{1,2})?`)
)

// extractDues reads a card statement's payment due date, minimum due and total due: written as
// "Payment Due Date : 05/06/2026" on one line (any separator, or the file's delimiter, between label
// and value), or as a label row with the values in the same positions on the next non-empty row.
func extractDues(lines []string, delim string) Dues {
	var d Dues
	setDate := func(s string) {
		if d.DueDate != nil {
			return
		}
		if loc := periodDateRe.FindStringIndex(s); loc != nil && loc[0] == 0 {
			if t, ok := parseDate(s[:loc[1]]); ok {
				d.DueDate = &t
			}
		}
	}
	setAmount := func(slot **int64, s string) {
		if *slot != nil {
			return
		}
		if m := dueAmountRe.FindString(s); m != "" {
			if v, _, ok := ParseAmount(m); ok && v >= 0 {
				*slot = &v
			}
		}
	}
	value := func(s string) string { return s[len(dueGapRe.FindString(s)):] }
	after := func(re *regexp.Regexp, line string) (string, bool) {
		loc := re.FindStringIndex(line)
		if loc == nil {
			return "", false
		}
		return value(line[loc[1]:]), true
	}
	for i, line := range lines {
		// One line: label, then value.
		if rest, ok := after(dueDateLabelRe, line); ok {
			setDate(rest)
		}
		if rest, ok := after(minDueLabelRe, line); ok {
			setAmount(&d.MinimumDue, rest)
		}
		if rest, ok := after(totalDueLabelRe, line); ok {
			setAmount(&d.TotalDue, rest)
		}
		// A label row: the values sit in the same positions on the next non-empty row.
		labels := segments(line, delim)
		has := false
		for _, l := range labels {
			if dueDateLabelRe.MatchString(l) || minDueLabelRe.MatchString(l) || totalDueLabelRe.MatchString(l) {
				has = true
				break
			}
		}
		if !has || len(labels) < 2 {
			continue
		}
		j := i + 1
		for j < len(lines) && (strings.TrimSpace(lines[j]) == "" || mdRuleRe.MatchString(lines[j])) {
			j++ // blank lines, and a Markdown table's |---| rule
		}
		if j >= len(lines) {
			continue
		}
		values := segments(lines[j], delim)
		if len(values) != len(labels) {
			continue
		}
		for k, l := range labels {
			v := value(strings.TrimSpace(values[k]))
			switch {
			case dueDateLabelRe.MatchString(l):
				setDate(v)
			case minDueLabelRe.MatchString(l):
				setAmount(&d.MinimumDue, v)
			case totalDueLabelRe.MatchString(l):
				setAmount(&d.TotalDue, v)
			}
		}
	}
	return d
}
