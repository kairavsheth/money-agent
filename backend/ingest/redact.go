// Package ingest turns statements and other sources into raw events and ledger entries.
package ingest

import (
	"regexp"
	"strings"
)

var (
	// 8 or more digits, optionally grouped by spaces or dashes: account and card numbers.
	longNumber = regexp.MustCompile(`\d(?:[ -]?\d){7,}`)
	// Already-masked numbers such as XXXX1234 or ****1234 keep their last 4 only.
	maskedNumber = regexp.MustCompile(`(?i)[x*]{2,}[ -]?(\d{4})\b`)
	otp          = regexp.MustCompile(`(?i)\b(otp|one[- ]time password|verification code)\b([^0-9]{0,30})\d{4,8}`)
	// "OTP for txn of Rs 500 is 9921": an amount sits between the word and the code.
	otpIs = regexp.MustCompile(`(?i)\b(otp|one[- ]time password|verification code)\b([^\n]{0,60}?\b(?:is|:)\s*)\d{4,8}\b`)
	// A date written with dashes ("12-12-2026", "2026-12-12") is 8 digits too, but no account number:
	// due dates on bills must survive.
	dashDate = regexp.MustCompile(`^(?:(?:0?[1-9]|[12]\d|3[01])-(?:0?[1-9]|1[0-2])-(?:\d{2}|(?:19|20)\d{2})|(?:19|20)\d{2}-(?:0[1-9]|1[0-2])-(?:0[1-9]|[12]\d|3[01]))$`)
	balance  = regexp.MustCompile(`(?i)\b(avl\.? ?bal(?:ance)?|available balance|avail(?:able)? bal|bal(?:ance)?)\b\s*(?:is|:|-)?\s*(?:rs\.?|inr|₹)?\s*-?[\d,]+(?:\.\d+)?`)
)

// Redact strips what may not leave the phone or reach a model: account and card numbers down to
// their last 4 digits, OTPs, and balances.
func Redact(s string) string {
	s = otpIs.ReplaceAllString(s, "$1$2[OTP]")
	s = otp.ReplaceAllString(s, "$1$2[OTP]")
	s = balance.ReplaceAllString(s, "[BALANCE]")
	s = longNumber.ReplaceAllStringFunc(s, func(m string) string {
		if dashDate.MatchString(m) {
			return m
		}
		d := strings.NewReplacer(" ", "", "-", "").Replace(m)
		return "XX" + d[len(d)-4:]
	})
	s = maskedNumber.ReplaceAllString(s, "XX$1")
	return s
}
