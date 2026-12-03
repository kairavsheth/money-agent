// Package upi builds upi://pay deep links. The app hands the link to the member's UPI app, where
// they check the details and enter their PIN; nothing here moves money.
package upi

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// vpaShape is a UPI ID: a handle of letters, digits, dots, hyphens and underscores, then @ and a
// PSP name that starts with a letter.
var vpaShape = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,99}@[a-zA-Z][a-zA-Z0-9-]+(\.[a-zA-Z0-9-]+)*$`)

// ValidVPA reports whether s looks like a UPI ID (e.g. priya.s@okhdfc).
func ValidVPA(s string) bool { return len(s) <= 160 && vpaShape.MatchString(s) }

// NormalizeVPA trims and lowercases a UPI ID; UPI IDs are case-insensitive.
func NormalizeVPA(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// MaxNote is the longest note (tn) put in a link; several UPI apps reject longer ones.
const MaxNote = 50

// Link builds upi://pay?pa=...&pn=...&am=...&cu=INR&tn=... for paying payeeVPA.
//
//   - amountPaise 0 leaves the amount out, so the payer types it (the fallback for apps that
//     refuse a prefilled person-to-person amount).
//   - An empty name or note is left out; a note is cut to MaxNote characters.
//   - Values are percent-encoded with spaces as %20, never +.
//
// It returns "" when the VPA isn't a UPI ID or the amount is negative.
func Link(payeeVPA, payeeName string, amountPaise int64, note string) string {
	vpa := NormalizeVPA(payeeVPA)
	if !ValidVPA(vpa) || amountPaise < 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("upi://pay?pa=")
	b.WriteString(escape(vpa))
	if n := strings.TrimSpace(payeeName); n != "" {
		b.WriteString("&pn=")
		b.WriteString(escape(n))
	}
	if amountPaise > 0 {
		fmt.Fprintf(&b, "&am=%d.%02d", amountPaise/100, amountPaise%100)
	}
	b.WriteString("&cu=INR")
	if n := strings.TrimSpace(note); n != "" {
		if utf8.RuneCountInString(n) > MaxNote {
			n = strings.TrimSpace(string([]rune(n)[:MaxNote]))
		}
		b.WriteString("&tn=")
		b.WriteString(escape(n))
	}
	return b.String()
}

// escape percent-encodes everything but RFC 3986 unreserved characters and @ (legal in a query and
// expected unescaped in pa by some UPI apps).
func escape(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~', c == '@':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}
