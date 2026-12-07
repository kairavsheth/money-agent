package oblig

import (
	"regexp"
	"strings"
	"time"
)

// Signal is what a bank SMS or app notification says about money still to move.
type Signal struct {
	Kind         string     // SignalFailed | SignalRefund | SignalMandate
	AmountPaise  int64      // 0: not stated
	Counterparty string     // merchant or payee, as written
	Reference    string     // UTR / RRN / transaction id
	Recurrence   string     // mandate: monthly | yearly
	NextDate     *time.Time // mandate: the next (or first) debit date, when stated
}

const (
	// SignalFailed: a payment failed or was declined after money left the account; a refund is due.
	SignalFailed = "failed_payment"
	// SignalRefund: a merchant or the bank says a refund or reversal has been initiated.
	SignalRefund = "refund_initiated"
	// SignalMandate: an e-mandate, UPI AutoPay or standing instruction was set up or charged.
	SignalMandate = "mandate"
)

var (
	// The refund already arrived: nothing is owed any more (the credit closes any open refund).
	doneRe = regexp.MustCompile(`(?i)\b(?:has been|have been|is|was|successfully|got)\s+(?:credited|reversed|refunded)\b`)
	// A recurring debit was registered or charged.
	mandateRe = regexp.MustCompile(`(?i)\b(?:e-?mandate|auto\s?pay|standing\s+instruction|nach\s+mandate|si\s+(?:registered|set\s?up|created)|recurring\s+(?:payment|mandate|debit))\b`)
	// Words that mean the mandate is not (or no longer) running.
	mandateOffRe = regexp.MustCompile(`(?i)\b(?:revoked|cancelled|canceled|paused|declined|failed|rejected|unsuccessful|expired|deactivated)\b`)
	failedRe     = regexp.MustCompile(`(?i)\b(?:failed|unsuccessful|declined|not\s+successful|could\s+not\s+be\s+(?:processed|completed))\b`)
	// A failed payment owes a refund only when money left the account (or a refund is promised): a
	// card declined at the counter moved nothing.
	moneyLeftRe = regexp.MustCompile(`(?i)\b(?:debited|deducted|will\s+be\s+(?:refunded|reversed|credited)|be\s+(?:refunded|reversed))\b`)
	initiatedRe = regexp.MustCompile(`(?i)\b(?:refund|reversal)\b.{0,80}?\b(?:initiated|processed|raised|issued)\b|\bwill\s+be\s+(?:refunded|reversed|credited\s+back)\b|\binitiated\s+(?:a|the|your)?\s*(?:[a-z]+\s+)?(?:refund|reversal)\b`)

	amountRe = regexp.MustCompile(`(?i)(?:rs\.?|inr|₹)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	refRe    = regexp.MustCompile(`(?i)\b(?:ref(?:erence)?|utr|rrn|txn|transaction)\s*(?:no\.?|number|id|#)?\s*[:.#-]?\s*([A-Za-z0-9]*[0-9][A-Za-z0-9]{5,})`)
	partyRe  = regexp.MustCompile(`(?i)\b(?:to|at|towards|for|from|by|on)\s+(?:vpa\s+)?`)
	yearlyRe = regexp.MustCompile(`(?i)\b(?:yearly|annual(?:ly)?|every\s+year|per\s+year|per\s+annum)\b`)
	nextRe   = regexp.MustCompile(`(?i)\b(?:next\s+(?:debit|payment|charge|due)(?:\s+date)?|will\s+be\s+debited|starting|start\s+date|first\s+debit(?:\s+date)?)\s*(?:on|from|date|is)?\s*:?\s*(\d{1,2}[-/.]\d{1,2}[-/.]\d{2,4}|\d{1,2}[- ]?[A-Za-z]{3,9}[- ,]*\d{2,4})`)
)

// partyStop ends a counterparty name (or, as its first word, rejects the phrase).
var partyStop = map[string]bool{
	"on": true, "has": true, "have": true, "is": true, "was": true, "of": true, "for": true, "via": true,
	"ref": true, "txn": true, "with": true, "will": true, "due": true, "failed": true, "declined": true,
	"could": true, "your": true, "a/c": true, "ac": true, "account": true, "card": true, "rs": true, "rs.": true,
	"inr": true, "upi": true, "the": true, "been": true, "mandate": true, "autopay": true, "successfully": true,
	"dated": true, "using": true, "from": true, "to": true, "and": true, "is.": true, "in": true, "within": true,
	"by": true, "at": true, "e-mandate": true, "emandate": true, "towards": true, "if": true, "amount": true,
	"bank": true, "refund": true, "reversal": true, "payment": true, "transaction": true, "txn.": true, "a": true,
	"an": true, "debit": true, "credit": true, "net": true, "banking": true, "order": true, "you": true,
	"working": true, "days": true, "max": true, "maximum": true, "frequency": true, "auto": true, "pay": true,
	"standing": true, "instruction": true, "registered": true, "debited": true, "credited": true, "monthly": true,
	"yearly": true, "please": true, "contact": true, "info": true, "not": true, "be": true, "can": true, "starting": true, "start": true, "plan": true,
	"booking": true, "id": true, "source": true, "created": true, "activated": true,
}

// Detect reads a redacted bank SMS or notification for a failed payment owed back, a refund
// initiated, or a mandate set up. It is deterministic: keywords and patterns only.
func Detect(text string) (Signal, bool) {
	var s Signal
	switch {
	case mandateRe.MatchString(text) && !mandateOffRe.MatchString(text):
		s.Kind = SignalMandate
		s.Recurrence = "monthly"
		if yearlyRe.MatchString(text) {
			s.Recurrence = "yearly"
		}
		if m := nextRe.FindStringSubmatch(text); m != nil {
			if d, ok := parseDay(m[1]); ok {
				s.NextDate = &d
			}
		}
	case doneRe.MatchString(text) && !strings.Contains(strings.ToLower(text), "will be"):
		return s, false
	case failedRe.MatchString(text) && moneyLeftRe.MatchString(text):
		s.Kind = SignalFailed
	case initiatedRe.MatchString(text):
		s.Kind = SignalRefund
	default:
		return s, false
	}
	if m := amountRe.FindStringSubmatch(text); m != nil {
		s.AmountPaise, _ = parsePaise(m[1])
	}
	if m := refRe.FindStringSubmatch(text); m != nil {
		s.Reference = strings.ToUpper(m[1])
	}
	s.Counterparty = counterpartyOf(text)
	return s, true
}

// counterpartyOf is the first "to X" / "at X" / "towards X" / "for X" / "from X" phrase whose first
// word is a name, cut at the first word that isn't part of one.
func counterpartyOf(text string) string {
	for _, loc := range partyRe.FindAllStringIndex(text, -1) {
		var words []string
		for i, w := range strings.Fields(text[loc[1]:]) {
			if i == 5 {
				break
			}
			lw := strings.ToLower(strings.TrimRight(w, ".,;:"))
			if partyStop[lw] || strings.ContainsAny(lw, "0123456789") && !strings.Contains(lw, "@") {
				break
			}
			words = append(words, strings.TrimRight(w, ".,;:"))
		}
		if len(words) > 0 {
			return strings.Join(words, " ")
		}
	}
	return ""
}

// parsePaise reads "1,23,456.5" as paise.
func parsePaise(s string) (int64, bool) {
	s = strings.ReplaceAll(s, ",", "")
	whole, frac, _ := strings.Cut(s, ".")
	var v int64
	for _, c := range whole {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	v *= 100
	switch len(frac) {
	case 0:
	case 1:
		v += int64(frac[0]-'0') * 10
	default:
		v += int64(frac[0]-'0')*10 + int64(frac[1]-'0')
	}
	return v, v > 0
}

var dayLayouts = []string{"02-01-2006", "2-1-2006", "02/01/2006", "2/1/2006", "02.01.2006", "02-01-06", "2-1-06",
	"02/01/06", "2/1/06", "02-Jan-2006", "2-Jan-2006", "02 Jan 2006", "2 Jan 2006", "02Jan2006", "02-Jan-06",
	"02 Jan 06", "02Jan06", "2 January 2006", "02 January 2006", "2 Jan, 2006", "02 Jan, 2006"}

func parseDay(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, l := range dayLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// AddWorkingDays adds n days that are not Saturday or Sunday (bank holidays are not known).
func AddWorkingDays(d time.Time, n int) time.Time {
	for n > 0 {
		d = d.AddDate(0, 0, 1)
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return d
}
