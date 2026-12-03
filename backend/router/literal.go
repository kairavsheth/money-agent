package router

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Literal checks: every amount, date and reference a model extracts must appear in the input text.
// A model may reformat a value but never invent one:
//
//   - text: the value must be a substring of the input, ignoring case and runs of whitespace.
//   - amount: the value, with currency marks, sign and grouping commas removed, must equal a number
//     written in the input ("1,234.50" in the input supports 1234.5 or "1234.50"; "234.5" does not,
//     because numbers are compared whole, not as substrings).
//   - date: the value must appear literally, or be the same calendar date as a date written in the
//     input with a year (day-first, as Indian banks write them: 03-12-26, 03/12/2026, 03-Dec-26,
//     3 December 2026, Dec 3, 2026, 2026-12-03). A date written without a year supports nothing: the
//     year would be the model's guess.

var (
	numberToken = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)
	spaceRun    = regexp.MustCompile(`\s+`)
	monthNames  = `(jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec)[a-z]*`
	dateNumeric = regexp.MustCompile(`\b(\d{1,2})[-/.](\d{1,2})[-/.](\d{4}|\d{2})\b`)
	dateISO     = regexp.MustCompile(`\b(\d{4})-(\d{1,2})-(\d{1,2})\b`)
	dateDMonY   = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)?[-/ ]?` + monthNames + `[-/, ]*(\d{4}|\d{2})\b`)
	dateMonDY   = regexp.MustCompile(`(?i)\b` + monthNames + `[ .]+(\d{1,2})(?:st|nd|rd|th)?,? +(\d{4})\b`)
)

func checkLiterals(input string, lits []literalField) error {
	for _, l := range lits {
		var ok bool
		switch l.kind {
		case "text":
			ok = textAppears(input, valueString(l.value))
		case "amount":
			ok = amountAppears(input, valueString(l.value))
		case "date":
			ok = dateAppears(input, valueString(l.value))
		}
		if !ok {
			return fmt.Errorf("%s: %s %q does not appear in the input", l.path, l.kind, valueString(l.value))
		}
	}
	return nil
}

func valueString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return fmt.Sprint(v)
}

func normText(s string) string {
	return strings.ToLower(spaceRun.ReplaceAllString(strings.TrimSpace(s), " "))
}

func textAppears(input, v string) bool {
	n := normText(v)
	return n != "" && strings.Contains(normText(input), n)
}

// canonNumber turns "1,23,456.50" into "123456.5". It reports false for anything that isn't a plain
// decimal number.
func canonNumber(s string) (string, bool) {
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return "", false
	}
	whole, frac, hasFrac := strings.Cut(s, ".")
	for _, part := range []string{whole, frac} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return "", false
			}
		}
	}
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	if hasFrac {
		frac = strings.TrimRight(frac, "0")
	}
	if frac == "" {
		return whole, true
	}
	return whole + "." + frac, true
}

func amountAppears(input, v string) bool {
	v = strings.TrimSpace(v)
	low := strings.ToLower(v)
	for _, p := range []string{"inr", "rs.", "rs", "₹"} {
		low = strings.TrimSpace(strings.TrimPrefix(low, p))
	}
	low = strings.TrimSpace(strings.TrimLeft(low, "+-"))
	want, ok := canonNumber(low)
	if !ok {
		return false
	}
	for _, tok := range numberToken.FindAllString(input, -1) {
		if got, ok := canonNumber(strings.TrimRight(tok, ",")); ok && got == want {
			return true
		}
	}
	return false
}

func dateAppears(input, v string) bool {
	if textAppears(input, v) {
		return true
	}
	want, ok := parseOneDate(strings.TrimSpace(v))
	if !ok {
		return false
	}
	for _, d := range datesIn(input) {
		if d.Equal(want) {
			return true
		}
	}
	return false
}

// parseOneDate reads a value the model returned: ISO first, then the formats banks write.
func parseOneDate(v string) (time.Time, bool) {
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t, true
	}
	ds := datesIn(v)
	if len(ds) == 1 {
		return ds[0], true
	}
	return time.Time{}, false
}

func datesIn(s string) []time.Time {
	var out []time.Time
	add := func(y, m, d int) {
		if y < 100 {
			y += 2000
		}
		if m < 1 || m > 12 || d < 1 || d > 31 {
			return
		}
		t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
		if t.Day() != d { // 31-02 rolls over: not a date
			return
		}
		out = append(out, t)
	}
	for _, m := range dateISO.FindAllStringSubmatch(s, -1) {
		add(atoi(m[1]), atoi(m[2]), atoi(m[3]))
	}
	for _, m := range dateNumeric.FindAllStringSubmatch(s, -1) {
		add(atoi(m[3]), atoi(m[2]), atoi(m[1]))
	}
	for _, m := range dateDMonY.FindAllStringSubmatch(s, -1) {
		add(atoi(m[3]), monthNum(m[2]), atoi(m[1]))
	}
	for _, m := range dateMonDY.FindAllStringSubmatch(s, -1) {
		add(atoi(m[3]), monthNum(m[1]), atoi(m[2]))
	}
	return out
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func monthNum(s string) int {
	s = strings.ToLower(s)
	for i, p := range []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"} {
		if strings.HasPrefix(s, p) {
			return i + 1
		}
	}
	return 0
}
