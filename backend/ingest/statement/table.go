package statement

import (
	"regexp"
	"strings"
	"time"
)

// region is the transaction table: rows [start, end) of the dominant width, plus its header row.
type region struct {
	start, end, width int
	header            int // -1 when none
}

// findRegion spans the first to the last transaction-shaped row of the dominant width. It reaches
// across page breaks on purpose: repeated page headers, rulers and "Continue" markers are not
// transaction-shaped and are dropped by the caller's body filter.
func findRegion(rows [][]string) (region, bool) {
	freq := map[int]int{}
	for _, r := range rows {
		if transactionLike(r) {
			freq[len(r)]++
		}
	}
	width, best := 0, 0
	for w, n := range freq {
		if n > best || (n == best && w > width) {
			width, best = w, n
		}
	}
	if best == 0 {
		return region{}, false
	}
	start, last := -1, -1
	for i, r := range rows {
		if len(r) == width && transactionLike(r) {
			if start < 0 {
				start = i
			}
			last = i
		}
	}
	header := -1
	for i := start - 1; i >= max(0, start-6); i-- {
		if len(rows[i]) == width && headerLike(rows[i]) {
			header = i
			break
		}
	}
	if header < 0 {
		for i := start - 1; i >= max(0, start-6); i-- {
			if headerLike(rows[i]) {
				header = i
				break
			}
		}
	}
	return region{start: start, end: last + 1, width: width, header: header}, true
}

// transactionLike: at least 3 columns, something date-like and something amount-like.
func transactionLike(row []string) bool {
	if len(row) < 3 {
		return false
	}
	hasDate, hasAmount := false, false
	for _, f := range row {
		d := dateLike(f)
		hasDate = hasDate || d
		hasAmount = hasAmount || (!d && amountLike(f))
	}
	return hasDate && hasAmount
}

var headerWords = []string{"date", "narration", "description", "particular", "detail", "remark", "debit", "credit",
	"withdrawal", "deposit", "amount", "balance", "chq", "cheque", "ref", "type", "mode", "utr"}

// headerLike: two or more banking keywords and no dates.
func headerLike(row []string) bool {
	hits := 0
	for _, f := range row {
		if dateLike(f) {
			return false
		}
		n := normalize(f)
		if n == "" {
			continue
		}
		for _, w := range headerWords {
			if strings.Contains(n, w) {
				hits++
				break
			}
		}
	}
	return hits >= 2
}

var dateRes = []*regexp.Regexp{
	// 01-01-26, 01/01/2026, 1.1.2026, optionally with a time ("18/09/2026 / 18:30", "18/09/2026, 18:30")
	regexp.MustCompile(`(?i)^\d{1,2}[-/.]\d{1,2}[-/.]\d{2,4}((\s+|\s*[/,|-]\s*)\d{1,2}:\d{2}(:\d{2})?(\s*[ap]m)?)?$`),
	// 2026-01-01, optionally with a time
	regexp.MustCompile(`^\d{4}[-/]\d{1,2}[-/]\d{1,2}(\s+\d{1,2}:\d{2}(:\d{2})?)?$`),
	// 01-Jan-2026, 1 January 26
	regexp.MustCompile(`(?i)^\d{1,2}[-/ ][a-z]{3,9}[-/ ]\d{2,4}$`),
}

func dateLike(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, re := range dateRes {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

var amountRe = regexp.MustCompile(`(?i)^[-+]?\(?\s*(?:₹|rs\.?|inr)?\s*\d[\d,]*(?:\.\d+)?\s*\)?\s*(?:cr|dr)?\.?$`)

func amountLike(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && amountRe.MatchString(s)
}

// Day-first formats come first (Indian banks). Go's "2" and "1" accept one or two digits, and "06"
// windows two-digit years to 1969-2068.
var dateFormats = []string{
	"2-1-2006", "2/1/2006", "2.1.2006", "2006-1-2", "2006/1/2", "2-Jan-2006", "2/Jan/2006",
	"2 Jan 2006", "2 January 2006", "2-1-06", "2/1/06", "2.1.06", "2-Jan-06", "2 Jan 06",
}

// parseDate reads a statement date, retrying without a trailing time.
func parseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	try := func(v string) (time.Time, bool) {
		for _, f := range dateFormats {
			if t, err := time.Parse(f, v); err == nil {
				return t, true
			}
		}
		return time.Time{}, false
	}
	if t, ok := try(s); ok {
		return t, true
	}
	if i := strings.IndexFunc(s, func(r rune) bool { return r == ' ' || r == '\t' }); i > 0 {
		return try(s[:i])
	}
	return time.Time{}, false
}
