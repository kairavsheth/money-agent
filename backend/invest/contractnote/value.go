package contractnote

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// Cell-value parsing shared by the parsers: Indian-format money to integer paise, per-unit rates to
// 1e-4 rupees, whole-unit quantities, and the date formats broker documents actually print.
//
// The Rust original went through f64; here the decimal text is scaled with integer arithmetic so no
// float ever touches a money figure. Excess fractional digits round half away from zero, as before.

// ParsePaise parses a decimal money string ("1,23,456.78", "₹ 500", "(500.00)", "-803") into signed
// paise. It reports false for non-numeric text ("NA", "").
func ParsePaise(s string) (int64, bool) { return parseScaled(s, 2) }

// ParseRate parses a per-unit price into 1e-4 rupees, which keeps a 4-decimal WAP exact.
func ParseRate(s string) (int64, bool) { return parseScaled(s, 4) }

// ParseQty parses a quantity into whole units. Fractions round; brokers print whole units for
// equity. The sign is preserved.
func ParseQty(s string) (int64, bool) { return parseScaled(s, 0) }

// ParsePaiseDrCr parses a money string that may carry a trailing Cr/Dr marker into signed paise.
// CR/C is positive (receivable), DR/D negative (payable); the marker overrides any numeric sign.
// Without a marker it is exactly ParsePaise. NJ prints its obligation table as "35910.00 CR".
func ParsePaiseDrCr(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	for _, m := range []struct {
		suffix string
		sign   int64
	}{{" cr", 1}, {" dr", -1}, {" c", 1}, {" d", -1}} {
		if len(t) >= len(m.suffix) && strings.EqualFold(t[len(t)-len(m.suffix):], m.suffix) {
			v, ok := ParsePaise(t[:len(t)-len(m.suffix)])
			if !ok {
				return 0, false
			}
			if v < 0 {
				v = -v
			}
			return m.sign * v, true
		}
	}
	return ParsePaise(t)
}

func parseScaled(s string, digits int) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	neg := false
	// Parenthesized negatives: (500.00).
	if strings.HasPrefix(t, "(") && strings.HasSuffix(t, ")") {
		neg = true
		t = t[1 : len(t)-1]
	}
	t = strings.Map(func(r rune) rune {
		switch r {
		case ',', '₹', ' ', ' ':
			return -1
		}
		return r
	}, t)
	t = strings.TrimLeft(t, "+")
	if strings.HasPrefix(t, "-") {
		neg = !neg
		t = t[1:]
	}
	whole, frac, _ := strings.Cut(t, ".")
	if whole == "" && frac == "" || !allDigits(whole) || !allDigits(frac) {
		return 0, false
	}
	var v uint64
	if whole != "" {
		var err error
		if v, err = strconv.ParseUint(whole, 10, 64); err != nil {
			return 0, false
		}
	}
	scale := uint64(math.Pow10(digits))
	if v > math.MaxInt64/scale {
		return 0, false
	}
	v *= scale
	if digits > 0 {
		kept := frac
		if len(kept) > digits {
			kept = kept[:digits]
		}
		kept += strings.Repeat("0", digits-len(kept))
		f, _ := strconv.ParseUint(kept, 10, 64)
		v += f
	}
	if len(frac) > digits && frac[digits] >= '5' {
		v++
	}
	if v > math.MaxInt64 {
		return 0, false
	}
	if neg {
		return -int64(v), true
	}
	return int64(v), true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// dateLayouts are the formats these documents print: dd-mm-yyyy, dd/mm/yyyy, ISO yyyy-mm-dd (what
// the workbook reader emits for date cells) and the two month-name forms. Go's non-padded "2" and
// "1" also accept two digits.
var dateLayouts = []string{"2-1-2006", "2/1/2006", "2006-1-2", "2-Jan-2006", "2 Jan 2006"}

// ParseDate parses the date formats broker documents print. The result is midnight UTC.
func ParseDate(s string) (time.Time, bool) {
	t := strings.TrimSpace(s)
	for _, l := range dateLayouts {
		if d, err := time.Parse(l, t); err == nil {
			return d, true
		}
	}
	return time.Time{}, false
}
