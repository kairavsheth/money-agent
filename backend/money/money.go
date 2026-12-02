// Package money converts between rupee strings and integer paise. Money never touches a float.
package money

import (
	"fmt"
	"strings"
)

// ParsePaise parses a rupee amount such as "1,23,456.78", "-12.5", "₹ 40" or "(500.00)" into paise.
// More than two decimal places is an error, never a rounding.
func ParsePaise(s string) (int64, error) {
	orig := s
	s = strings.TrimSpace(s)
	for _, p := range []string{"₹", "INR", "Rs.", "Rs", "rs."} {
		s = strings.TrimSpace(strings.TrimPrefix(s, p))
	}
	neg := false
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg, s = true, s[1:len(s)-1]
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "-") {
		neg, s = !neg, strings.TrimSpace(s[1:])
	} else if strings.HasPrefix(s, "+") {
		s = strings.TrimSpace(s[1:])
	}
	for _, suf := range []string{" Cr", " CR", " Dr", " DR"} {
		if strings.HasSuffix(s, suf) {
			return 0, fmt.Errorf("amount %q carries a Dr/Cr marker; map it with a direction column", orig)
		}
	}
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, fmt.Errorf("empty amount")
	}
	whole, frac, hasDot := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	if hasDot && len(frac) > 2 {
		if strings.Trim(frac[2:], "0") != "" {
			return 0, fmt.Errorf("amount %q has more than 2 decimal places", orig)
		}
		frac = frac[:2]
	}
	for len(frac) < 2 {
		frac += "0"
	}
	var v int64
	for _, c := range whole + frac {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid amount %q", orig)
		}
		if v > (1<<62)/10 {
			return 0, fmt.Errorf("amount %q is too large", orig)
		}
		v = v*10 + int64(c-'0')
	}
	if neg {
		v = -v
	}
	return v, nil
}

// Format renders paise as a plain decimal rupee string: -123456 -> "-1234.56".
func Format(p int64) string {
	sign := ""
	u := uint64(p)
	if p < 0 {
		sign, u = "-", uint64(-p)
	}
	return fmt.Sprintf("%s%d.%02d", sign, u/100, u%100)
}
