// Package ingest turns statements and other sources into raw events and ledger entries.
package ingest

import (
	"regexp"
	"strings"
)

var (
	// 8 or more digits, optionally grouped by spaces or dashes: account and card numbers.
	longNumber = regexp.MustCompile(`\d(?:[ -]?\d){7,}`)
	// A day-month-year date written with dashes, which longNumber would otherwise take for a number.
	// Year first too ("2026-06-27", Zerodha's statements and NSE's trade confirmations).
	dashedDate = regexp.MustCompile(`^(?:(?:0?[1-9]|[12]\d|3[01])-(?:0?[1-9]|1[0-2])-(?:19|20)\d\d|(?:19|20)\d\d-(?:0?[1-9]|1[0-2])-(?:0?[1-9]|[12]\d|3[01]))$`)
	// Already-masked numbers such as XXXX1234 or ****1234 keep their last 4 only.
	isin         = regexp.MustCompile(`\b[A-Z]{2}[A-Z0-9]{9}[0-9]\b`)
	maskedNumber = regexp.MustCompile(`(?i)[x*]{2,}[ -]?(\d{4})\b`)
	otp          = regexp.MustCompile(`(?i)\b(otp|one[- ]time password|verification code)\b([^0-9]{0,30})\d{4,8}`)
	// "OTP for txn of Rs 500 is 9921": an amount sits between the word and the code.
	otpIs   = regexp.MustCompile(`(?i)\b(otp|one[- ]time password|verification code)\b([^\n]{0,60}?\b(?:is|:)\s*)\d{4,8}\b`)
	balance = regexp.MustCompile(`(?i)\b(avl\.? ?bal(?:ance)?|available balance|avail(?:able)? bal|bal(?:ance)?)\b\s*(?:is|:|-)?\s*(?:rs\.?|inr|₹)?\s*-?[\d,]+(?:\.\d+)?`)
)

// Redact strips what may not leave the phone or reach a model: account and card numbers down to
// their last 4 digits, OTPs, and balances.
func Redact(s string) string {
	s = otpIs.ReplaceAllString(s, "$1$2[OTP]")
	s = otp.ReplaceAllString(s, "$1$2[OTP]")
	s = balance.ReplaceAllString(s, "[BALANCE]")
	s = longNumber.ReplaceAllStringFunc(s, func(m string) string {
		if dashedDate.MatchString(m) {
			return m // 20-12-2026 is a date (a due date), not an account number
		}
		d := strings.NewReplacer(" ", "", "-", "").Replace(m)
		return "XX" + d[len(d)-4:]
	})
	s = maskedNumber.ReplaceAllString(s, "XX$1")
	return s
}

// RedactNumbers masks account and card numbers down to their last 4 digits and removes OTPs, but
// keeps balances. It is for a statement read for import, where the opening, running and closing
// balances are what checks the reading (Kairav allowed this for statement tables only).
func RedactNumbers(s string) string {
	// ISINs (INE154A01025) name securities, not accounts: a contract note can't be read without them.
	isins := isin.FindAllString(s, -1)
	s = isin.ReplaceAllString(s, "\x00ISIN\x00")
	s = redactNumbers(s)
	for _, v := range isins {
		s = strings.Replace(s, "\x00ISIN\x00", v, 1)
	}
	return s
}

func redactNumbers(s string) string {
	s = otpIs.ReplaceAllString(s, "$1$2[OTP]")
	s = otp.ReplaceAllString(s, "$1$2[OTP]")
	s = longNumber.ReplaceAllStringFunc(s, func(m string) string {
		if dashedDate.MatchString(m) {
			return m
		}
		d := strings.NewReplacer(" ", "", "-", "").Replace(m)
		return "XX" + d[len(d)-4:]
	})
	return maskedNumber.ReplaceAllString(s, "XX$1")
}
