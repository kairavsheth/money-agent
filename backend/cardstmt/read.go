// Package cardstmt reads credit card statements and reward points from the bank's own alerts: the
// "statement generated" or "payment due" SMS or email that states the total due, the minimum due and
// the due date, and the "reward points expiring" reminder. Scan keeps what it reads (migrations
// 082–083) for the obligations pass, which opens the card bill and warns before only the minimum is
// paid, and opens a card before points lapse. Reading is plain patterns: nothing leaves the server.
package cardstmt

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

// Notice is what one message says about a card. Either part may be empty.
type Notice struct {
	Institution string
	Last4       string
	Statement   *Dues
	Points      *Points
}

// Dues is a statement's (or due reminder's) ask: the total, the minimum and the date.
type Dues struct {
	StatementDate *time.Time
	DueDate       *time.Time
	TotalPaise    *int64
	MinimumPaise  *int64
}

// Points is the reward points a message states.
type Points struct {
	Balance   *int64
	Expiring  *int64
	ExpiresOn *time.Time
}

const date = `(\d{4}-\d{1,2}-\d{1,2}|\d{1,2}(?:st|nd|rd|th)?[-/.\s]+(?:\d{1,2}|[a-z]{3,9})[-/.,\s]+\d{2,4})`

const money = `(?:rs\.?|inr|₹)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`

var (
	// Card notices: a credit card, or a card's masked number, named in the message.
	cardRe  = regexp.MustCompile(`(?i)\bcredit\s*card\b|\bcard\s+(?:ending|no\.?|number|xx|\*)|\bcard\s*(?:xx|\*{2,})\d{4}|\bcard\s+a/?c\b`)
	last4Re = regexp.MustCompile(`(?i)(?:ending(?:\s+(?:with|in))?|xx+|\*{2,}|card\s+no\.?)\s*:?\s*(\d{4})\b`)

	totalRe = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\btotal\s+(?:amt\.?|amount)?\s*(?:due|dues|outstanding|payable)\s*(?:is|of|:|-)?\s*` + money),
		regexp.MustCompile(`(?i)\b(?:amt\.?|amount)\s+due\s*(?:is|of|:|-)?\s*` + money),
		regexp.MustCompile(`(?i)\bpayment\s+of\s+` + money + `[^.]{0,80}?\bis\s+due\b`),
		regexp.MustCompile(`(?i)\b(?:bill|statement)\s+(?:amount|amt\.?)\s*(?:is|of|:|-)?\s*` + money),
	}
	minBeforeRe = regexp.MustCompile(`(?i)\bmin(?:imum|\.)?\s*$`)
	minRe       = regexp.MustCompile(`(?i)\bmin(?:imum|\.)?\s+(?:amt\.?\s+|amount\s+)?(?:due|payable)\s*(?:is|of|:|-)?\s*` + money)
	dueRe       = regexp.MustCompile(`(?i)\b(?:(?:payment\s+)?due\s+(?:date|on|by|before)|pay(?:ment)?\s+(?:by|before|on\s+or\s+before)|payable\s+by|is\s+due\s+(?:on|by))\s*(?:is|:|-)?\s*` + date)
	stmtDateRe  = regexp.MustCompile(`(?i)\bstatement\s+(?:dated|date[d]?|generated\s+on|as\s+on|for\s+the\s+period\s+ending)\s*(?:is|:|-)?\s*` + date)
	// A payment the bank confirms, not one it asks for.
	receivedRe = regexp.MustCompile(`(?i)\b(?:received|has\s+been\s+credited|thank\s+you\s+for\s+(?:the|your)\s+payment)\b`)
	// A spend alert also names the card; it isn't a notice unless it states a due.
	spendRe = regexp.MustCompile(`(?i)\b(?:spent|debited|used\s+for|txn\s+of|transaction\s+of)\b`)

	pointsWord   = `(?:reward\s+points?|rewards?|points|pts|neucoins|edge\s+(?:reward\s+)?points|cashpoints|miles)`
	expiringRe   = regexp.MustCompile(`(?i)([0-9][0-9,]*)\s+` + pointsWord + `\b[^.\n]{0,80}?\b(?:expir\w*|lapse\w*)\s+(?:on|by|before)?\s*` + date)
	expiringByRe = regexp.MustCompile(`(?i)` + pointsWord + `\s+(?:expir\w*|lapsing)\s+(?:on|by|before)\s+` + date + `\s*(?:is|are|:|-)?\s*([0-9][0-9,]*)`)
	balanceRe    = []*regexp.Regexp{
		regexp.MustCompile(`(?i)` + pointsWord + `\s+balance\s*(?:is|of|:|-)?\s*([0-9][0-9,]*)`),
		regexp.MustCompile(`(?i)\bbalance\s+(?:is|of|:)?\s*([0-9][0-9,]*)\s+` + pointsWord + `\b`),
	}

	banks = []struct {
		re   *regexp.Regexp
		name string
	}{
		{regexp.MustCompile(`(?i)\bhdfc`), "HDFC Bank"},
		{regexp.MustCompile(`(?i)\bicici`), "ICICI Bank"},
		{regexp.MustCompile(`(?i)\bsbi\s*card|\bsbicrd|\bsbi\b`), "SBI Card"},
		{regexp.MustCompile(`(?i)\baxis`), "Axis Bank"},
		{regexp.MustCompile(`(?i)\bkotak`), "Kotak"},
		{regexp.MustCompile(`(?i)\bamex\b|american\s+express`), "American Express"},
		{regexp.MustCompile(`(?i)\bidfc`), "IDFC FIRST Bank"},
		{regexp.MustCompile(`(?i)\bindusind`), "IndusInd Bank"},
		{regexp.MustCompile(`(?i)\brbl\b`), "RBL Bank"},
		{regexp.MustCompile(`(?i)\byes\s*bank|\byesbnk`), "Yes Bank"},
		{regexp.MustCompile(`(?i)\bau\s+(?:small\s+finance\s+)?bank`), "AU Bank"},
		{regexp.MustCompile(`(?i)\bhsbc`), "HSBC"},
		{regexp.MustCompile(`(?i)standard\s+chartered|\bscb\b`), "Standard Chartered"},
		{regexp.MustCompile(`(?i)\bciti`), "Citi"},
		{regexp.MustCompile(`(?i)\bonecard`), "OneCard"},
		{regexp.MustCompile(`(?i)bank\s+of\s+baroda|\bbobcard`), "Bank of Baroda"},
		{regexp.MustCompile(`(?i)\bfederal\s+bank|\bscapia`), "Federal Bank"},
	}
)

// IsNotice reports whether a message is a card statement, due or reward points notice: one the phone
// sends up even though it is not a payment, and that capture keeps without proposing a transaction.
func IsNotice(text string, received time.Time) bool {
	_, ok := Read(text, "", received)
	return ok
}

// Read reads one message (redacted text; sender is the SMS header or email From). received bounds
// the dates it accepts: a due date within 75 days either side, points expiring within a year.
func Read(text, sender string, received time.Time) (Notice, bool) {
	var n Notice
	flat := strings.Join(strings.Fields(text), " ")
	isCard := cardRe.MatchString(flat)
	if m := last4Re.FindStringSubmatch(flat); m != nil {
		n.Last4 = m[1]
	}
	n.Institution = institution(flat + " " + sender)

	if isCard && !receivedRe.MatchString(flat) {
		var d Dues
		for _, re := range totalRe {
			if v := totalMatch(re, flat); v != nil {
				d.TotalPaise = v
				break
			}
		}
		if m := minRe.FindStringSubmatch(flat); m != nil {
			d.MinimumPaise = amount(m[1])
		}
		if m := dueRe.FindStringSubmatch(flat); m != nil {
			if t, ok := parseDate(m[1], received); ok && within(t, received, 75) {
				d.DueDate = &t
			}
		}
		if m := stmtDateRe.FindStringSubmatch(flat); m != nil {
			if t, ok := parseDate(m[1], received); ok && within(t, received, 75) {
				d.StatementDate = &t
			}
		}
		// A due with no date or no amount is a nudge, not a statement; a spend alert only counts when
		// it states both.
		if d.DueDate != nil && (d.TotalPaise != nil || d.MinimumPaise != nil) &&
			(!spendRe.MatchString(flat) || (d.TotalPaise != nil && d.MinimumPaise != nil)) {
			n.Statement = &d
		}
	}

	if isCard || n.Institution != "" {
		var p Points
		if m := expiringRe.FindStringSubmatch(flat); m != nil {
			if t, ok := parseDate(m[2], received); ok && within(t, received, 365) {
				p.Expiring, p.ExpiresOn = count(m[1]), &t
			}
		} else if m := expiringByRe.FindStringSubmatch(flat); m != nil {
			if t, ok := parseDate(m[1], received); ok && within(t, received, 365) {
				p.Expiring, p.ExpiresOn = count(m[2]), &t
			}
		}
		for _, re := range balanceRe {
			if m := re.FindStringSubmatch(flat); m != nil {
				p.Balance = count(m[1])
				break
			}
		}
		if p.Expiring != nil || p.Balance != nil {
			n.Points = &p
		}
	}
	return n, n.Statement != nil || n.Points != nil
}

// totalMatch is the first amount re finds that isn't the minimum ("Minimum amount due" also reads
// as "amount due").
func totalMatch(re *regexp.Regexp, s string) *int64 {
	for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
		if minBeforeRe.MatchString(s[max(0, m[0]-12):m[0]]) {
			continue
		}
		return amount(s[m[2]:m[3]])
	}
	return nil
}

func institution(s string) string {
	for _, b := range banks {
		if b.re.MatchString(s) {
			return b.name
		}
	}
	return ""
}

func amount(s string) *int64 {
	v, _, ok := statement.ParseAmount(s)
	if !ok || v < 0 {
		return nil
	}
	return &v
}

func count(s string) *int64 {
	v, err := strconv.ParseInt(strings.ReplaceAll(s, ",", ""), 10, 64)
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

var (
	ordinalRe = regexp.MustCompile(`(?i)^(\d{1,2})(?:st|nd|rd|th)`)
	sepRe     = regexp.MustCompile(`[-/.,\s]+`)
	layouts   = []string{"2006-1-2", "2-1-2006", "2-1-06", "2-Jan-2006", "2-Jan-06", "2-January-2006", "2-January-06"}
)

// parseDate reads 05-Jan-2027, 05/01/2027, 5 January, 2027, 05-JAN-27, 2027-01-05 (days first).
func parseDate(s string, _ time.Time) (time.Time, bool) {
	s = ordinalRe.ReplaceAllString(strings.TrimSpace(s), "$1")
	s = strings.Trim(sepRe.ReplaceAllString(s, "-"), "-")
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func within(t, ref time.Time, days int) bool {
	d := t.Sub(time.Date(ref.Year(), ref.Month(), ref.Day(), 0, 0, 0, 0, time.UTC)).Hours() / 24
	return d >= -float64(days) && d <= float64(days)
}
