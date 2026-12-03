package cas

import (
	"fmt"
	"strings"
	"time"
)

// parseDecimal reads a printed figure ("1,23,456.78", "(5,000.00)", "-3.5") into an integer scaled
// by 10^scale. Digits beyond the scale are rounded half away from zero. Parentheses and a leading
// minus both mean negative. No float is involved.
func parseDecimal(s string, scale int) (int64, error) {
	orig := s
	s = strings.TrimSpace(s)
	neg := false
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg, s = true, s[1:len(s)-1]
	}
	if strings.HasPrefix(s, "-") {
		neg, s = !neg, s[1:]
	}
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, fmt.Errorf("empty figure %q", orig)
	}
	whole, frac, _ := strings.Cut(s, ".")
	var v int64
	for _, c := range whole {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("bad figure %q", orig)
		}
		if v > (1<<62)/10 {
			return 0, fmt.Errorf("figure %q too large", orig)
		}
		v = v*10 + int64(c-'0')
	}
	round := false
	for i := 0; i < len(frac); i++ {
		c := frac[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("bad figure %q", orig)
		}
		if i == scale {
			round = c >= '5'
		}
	}
	for i := 0; i < scale; i++ {
		v *= 10
		if i < len(frac) {
			v += int64(frac[i] - '0')
		}
	}
	if round {
		v++
	}
	if neg {
		v = -v
	}
	return v, nil
}

// parseDate reads "02-Jan-2006" (any letter case) as midnight UTC.
func parseDate(s string) (time.Time, error) {
	if len(s) == 11 {
		s = s[:3] + strings.ToUpper(s[3:4]) + strings.ToLower(s[4:6]) + s[6:]
	}
	return time.Parse("02-Jan-2006", s)
}
