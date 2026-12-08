// Package cardpay tells a credit card bill payment apart from other money coming into a card. A
// payment into the card is money moved from one of the household's own accounts (or the card's
// holder paying it off), so it is booked as a transfer, never as income.
//
// It has no dependencies so capture, ingest and settle can all use it.
package cardpay

import (
	"regexp"
	"strings"
	"time"
)

// Window: the same payment can be told twice a day or more apart (HDFC sends "payment received"
// when it is made and "was credited to your card" when it is processed), and the bank's debit can
// land a few days before the card's credit (NEFT, BBPS, cheques).
const Window = 4 * 24 * time.Hour

var (
	// refund: money back from a merchant or the bank, not a payment.
	refund = regexp.MustCompile(`(?i)\b(refund|refunded|reversal|reversed|revers|cash ?back|chargeback|charge back|dispute|waiver|waived|reward|redeem|redemption|emi conversion|surcharge)`)
	// payment: the card being paid. "credit card" alone isn't enough (refund SMS name the card too).
	payment = regexp.MustCompile(`(?i)(payment\s+(of\s+)?(rs\.?|inr|₹)?\s*[\d,.]*\s*(has been\s+|is\s+|was\s+)?(received|credited|realised|realized|posted|successful|accepted)` +
		`|payment\s+received|payment\s+credited|thank\s*you\s*(for\s+(your|the)\s+)?payment|payment\s*[-–—]\s*thank|pymt\s+recd|pmt\s+recd|pymt\s+rcvd|payment\s+rcvd` +
		`|\bbbps\b|bill\s*desk|billdesk|card\s+bill\s+payment|credit\s+card\s+(bill\s+)?payment|cc\s+(bill\s+)?payment|autopay|auto\s*debit|\bsi\s+payment` +
		`|(neft|imps|rtgs|upi|net\s*banking|netbanking|cheque|chq)\s*(payment|pymt|pmt|credit|cr\b|recd|received)` +
		`|payment\s+(by|via|through)\s+(neft|imps|rtgs|upi|net\s*banking|netbanking|cheque|cash)` +
		`|^\s*(payment|pymt|pmt)\b)`)
)

// Looks reports whether the texts (counterparty, SMS or email text, statement narration) of a credit
// on a credit card say it is a payment of the card's bill.
func Looks(texts ...string) bool {
	all := strings.Join(texts, " \n ")
	if strings.TrimSpace(all) == "" {
		return false
	}
	if refund.MatchString(all) {
		return false
	}
	for _, t := range texts {
		if payment.MatchString(t) {
			return true
		}
	}
	return false
}
