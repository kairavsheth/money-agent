// Package brokermail reads emails from Indian stock brokers about the client's funds
// ("running account") with the broker: payout notices and funds / ledger statements.
//
// It is pure: text in, structured values out. Money is integer paise.
package brokermail

import (
	"errors"
	"net/mail"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Errors returned by the parsers.
var (
	// ErrNotPayout means the email is not a broker payout notice.
	ErrNotPayout = errors.New("not a payout email")
	// ErrUnreadable means a payout mail was recognised but no amount could be read.
	ErrUnreadable = errors.New("payout email unreadable")
	// ErrNotFunds means no closing balance (or no date for it) was found in a funds statement.
	ErrNotFunds = errors.New("not a funds statement")
)

// Payout is a broker's mail saying it sent the client's funds to their bank account.
type Payout struct {
	Broker      string    // broker slug (contractnote.BrokerSlug of the sender's display name or domain, else of a broker named in the text); "" when unknown
	AmountPaise int64     // > 0
	PaidOn      time.Time // UTC midnight of the date the mail says the money was sent/credited; zero when not printed
	BankLast4   string    // last 4 digits of the bank account named; "" when absent
	ClientCode  string    // e.g. "ZZ1234" when printed after "Client Code", "Client ID", "UCC"; "" otherwise
	Template    string    // which template read it: "zerodha", "groww", "generic"
}

// Funds is a broker's funds / ledger / running-account statement: the client's money with the broker on a date.
type Funds struct {
	AsOf         time.Time // closing date (UTC midnight)
	ClosingPaise int64     // + = broker holds client money (Cr), - = client owes broker (Dr, minus, parentheses)
	ClientCode   string
	Broker       string // slug when the text names a broker, else ""
}

// ---------------------------------------------------------------------------
// Shared helpers: dates, amounts, client codes, brokers.

const monthAlt = `(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?`

var (
	reISO     = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
	reNumDate = regexp.MustCompile(`\b(\d{1,2})[/\-.](\d{1,2})[/\-.](\d{4}|\d{2})\b`)
	reDMonY   = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)?[ \-/.]*` + monthAlt + `[ ,\-/.]*(\d{4}|\d{2})\b`)
	reMonDY   = regexp.MustCompile(`(?i)\b` + monthAlt + `[ ]*(\d{1,2})(?:st|nd|rd|th)?,?[ ]+(\d{4})\b`)

	// reAmount reads one amount: optional sign / parenthesis / currency, digits, optional Cr/Dr.
	reAmount = regexp.MustCompile(`(?i)([-−–])?(\()?\s*(?:₹|\brs\.?|\binr)?\s*([-−–])?([0-9][0-9,]*(?:\.[0-9]{1,2})?)\s*(\))?(?:[\s,|;]*(cr|dr)\b\.?)?`)
	// reCurrency reads an amount that carries a currency marker.
	reCurrency = regexp.MustCompile(`(?i)(?:₹|\brs\.?|\binr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)

	reClientCode = regexp.MustCompile(`(?i)\b(?:client\s*(?:code|id)|client\s*a/c(?:\s*code)?|ucc)\s*[:\-=]?\s*([A-Za-z]{0,3}\d{3,10}[A-Za-z0-9]*)`)
	reDearClient = regexp.MustCompile(`(?i)\bdear\s+client\s*\(\s*([A-Za-z]{1,3}\d{3,10})\s*\)`)

	reBrokerWord = regexp.MustCompile(`(?i)\b(zerodha|groww|upstox|angel|kotak securities|icici securities|icicidirect|hdfc securities|5paisa|dhan|motilal oswal|sharekhan|paytm money)`)
	reBrokerType = regexp.MustCompile(`(?i)broking|stock broker|securities`)
)

var monthNum = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March, "apr": time.April,
	"may": time.May, "jun": time.June, "jul": time.July, "aug": time.August,
	"sep": time.September, "oct": time.October, "nov": time.November, "dec": time.December,
}

type dateHit struct {
	start, end int
	t          time.Time
}

func mkDate(y, m, d int) (time.Time, bool) {
	if y < 100 {
		y += 2000
	}
	if m < 1 || m > 12 || d < 1 || d > 31 || y < 1990 || y > 2100 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

// findDates returns every date in s in order of appearance. Numeric dates are day-first.
func findDates(s string) []dateHit {
	var hits []dateHit
	add := func(loc []int, t time.Time, ok bool) {
		if ok {
			hits = append(hits, dateHit{loc[0], loc[1], t})
		}
	}
	atoi := func(x string) int { n, _ := strconv.Atoi(x); return n }
	for _, m := range reISO.FindAllStringSubmatchIndex(s, -1) {
		t, ok := mkDate(atoi(s[m[2]:m[3]]), atoi(s[m[4]:m[5]]), atoi(s[m[6]:m[7]]))
		add(m, t, ok)
	}
	for _, m := range reNumDate.FindAllStringSubmatchIndex(s, -1) {
		t, ok := mkDate(atoi(s[m[6]:m[7]]), atoi(s[m[4]:m[5]]), atoi(s[m[2]:m[3]]))
		add(m, t, ok)
	}
	for _, m := range reDMonY.FindAllStringSubmatchIndex(s, -1) {
		t, ok := mkDate(atoi(s[m[6]:m[7]]), int(monthNum[strings.ToLower(s[m[4]:m[5]])]), atoi(s[m[2]:m[3]]))
		add(m, t, ok)
	}
	for _, m := range reMonDY.FindAllStringSubmatchIndex(s, -1) {
		t, ok := mkDate(atoi(s[m[6]:m[7]]), int(monthNum[strings.ToLower(s[m[2]:m[3]])]), atoi(s[m[4]:m[5]]))
		add(m, t, ok)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].start < hits[j].start })
	var out []dateHit
	for _, h := range hits {
		if len(out) > 0 && h.start < out[len(out)-1].end {
			continue
		}
		out = append(out, h)
	}
	return out
}

// blankDates replaces every date in s with spaces (same length) so digits in dates are not read as amounts.
func blankDates(s string) string {
	b := []byte(s)
	for _, h := range findDates(s) {
		for i := h.start; i < h.end; i++ {
			b[i] = ' '
		}
	}
	return string(b)
}

// lastAmount returns the last amount in s as signed paise. Dr / a leading minus / parentheses make it
// negative, Cr or a plain number positive.
func lastAmount(s string) (int64, bool) {
	var (
		best int64
		ok   bool
	)
	for _, m := range reAmount.FindAllStringSubmatch(s, -1) {
		p, err := money.ParsePaise(strings.TrimRight(m[4], ","))
		if err != nil {
			continue
		}
		neg := m[1] != "" || m[3] != "" || (m[2] != "" && m[5] != "")
		switch strings.ToLower(m[6]) {
		case "dr":
			neg = true
		}
		if neg {
			p = -p
		}
		best, ok = p, true
	}
	return best, ok
}

// clientCode reads a client code from text; "" when absent.
func clientCode(text string) string {
	if m := reClientCode.FindStringSubmatch(text); m != nil {
		return strings.ToUpper(m[1])
	}
	if m := reDearClient.FindStringSubmatch(text); m != nil {
		return strings.ToUpper(m[1])
	}
	return ""
}

// brokerFromText returns the slug of the first known broker named in text, "" if none.
func brokerFromText(text string) string {
	if m := reBrokerWord.FindString(text); m != "" {
		return contractnote.BrokerSlug(m)
	}
	return ""
}

// ---------------------------------------------------------------------------
// Payouts.

var (
	reMasked   = regexp.MustCompile(`(?:^|[^A-Za-z0-9])[xX*•]{2,}[\s-]*(\d{4})\b`)
	reEnding   = regexp.MustCompile(`(?i)\bending\s+(?:with\s+|in\s+)?(\d{4})\b`)
	reFullAcct = regexp.MustCompile(`(?i)(?:a/c|account)\s*(?:no\.?|number)?\s*:?\s*(\d{5,})`)

	reAmountOf = regexp.MustCompile(`(?i)\b(?:amount|sum)(?:\s+of)?\s*:?\s*([0-9][0-9,]*\.[0-9]{2})\b`)

	rePayoutWords = regexp.MustCompile(`(?i)pay-?out|withdrawal|withdrawn|funds (?:have been |has been |was |were |is |are )?transferred|have been transferred|transferred to your bank|running account|settlement of (?:your )?funds|credited to your bank account`)

	// per-broker amount templates, tried before the generic reader.
	reZerodhaAmount = regexp.MustCompile(`(?i)withdrawal request of\s*(?:₹|\brs\.?|\binr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	reGrowwAmount   = regexp.MustCompile(`(?i)withdrawal of\s*(?:₹|\brs\.?|\binr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
)

var paidWords = []string{"credited", "transferred", "paid", "settled", "sent", "processed", "remitted"}

// splitSender returns the display name and the lowercase domain of a From header.
func splitSender(from string) (name, domain string) {
	if a, err := mail.ParseAddress(from); err == nil {
		name = a.Name
		if i := strings.LastIndex(a.Address, "@"); i >= 0 {
			domain = a.Address[i+1:]
		}
	} else {
		name = strings.TrimSpace(from)
		if i := strings.Index(from, "<"); i >= 0 {
			name = strings.TrimSpace(from[:i])
		}
		if i := strings.LastIndex(from, "@"); i >= 0 {
			domain = strings.Trim(from[i+1:], "<> ")
		}
	}
	return strings.Trim(name, `" `), strings.ToLower(domain)
}

func isBankSender(from string) bool {
	l := strings.ToLower(from)
	for _, w := range []string{"bank", "sbi.co", "@sbi.", "kotak.com"} {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

func senderIsBroker(from string) bool {
	return reBrokerWord.MatchString(from) || reBrokerType.MatchString(from)
}

// IsPayout says whether an email looks like a payout / withdrawal / running-account-settlement notice
// from a broker. It needs a payout phrase AND a broker signal; a bank sender (HDFC Bank alerts ...)
// vetoes unless the sender itself looks like a broker.
func IsPayout(from, subject, body string) bool {
	text := subject + "\n" + body
	if !rePayoutWords.MatchString(text) {
		return false
	}
	sb := senderIsBroker(from)
	if isBankSender(from) && !sb {
		return false
	}
	return sb || reBrokerWord.MatchString(text) || reBrokerType.MatchString(text)
}

// senderBroker is the slug of the sender's display name, else of its domain, else "".
func senderBroker(from string) string {
	name, domain := splitSender(from)
	if name != "" {
		return contractnote.BrokerSlug(name)
	}
	if domain == "" {
		return ""
	}
	if s := brokerFromText(domain); s != "" {
		return s
	}
	labels := strings.Split(domain, ".")
	for len(labels) > 1 {
		switch labels[len(labels)-1] {
		case "com", "in", "co", "net", "org", "example", "io", "app":
			labels = labels[:len(labels)-1]
			continue
		}
		break
	}
	return contractnote.BrokerSlug(labels[len(labels)-1])
}

// paidOn picks the date the money moved: the first date shortly after a "credited / transferred / ..."
// word, else the first date in the text.
func paidOn(text string) time.Time {
	hits := findDates(text)
	if len(hits) == 0 {
		return time.Time{}
	}
	for _, h := range hits {
		lo := max(0, h.start-60)
		win := strings.ToLower(text[lo:h.start])
		for _, w := range paidWords {
			if strings.Contains(win, w) {
				return h.t
			}
		}
	}
	return hits[0].t
}

func bankLast4(text string) string {
	if m := reMasked.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	if m := reEnding.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	if m := reFullAcct.FindStringSubmatch(text); m != nil {
		return m[1][len(m[1])-4:]
	}
	return ""
}

func payoutAmount(re *regexp.Regexp, text string) (int64, bool) {
	m := re.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	p, err := money.ParsePaise(strings.TrimRight(m[1], ","))
	return p, err == nil && p > 0
}

// payoutNear: how far from a payout word an amount may be for the generic reader.
const payoutNear = 160

// nearPayoutWords is payoutAmount for the generic reader: the first amount within payoutNear
// characters of a payout word. A broker's newsletter that says "withdrawal" somewhere and prints share
// prices elsewhere is not a payout (Groww Digest, 2026-12-02: Trent at "Rs 3,450.00" became a payout).
func nearPayoutWords(re *regexp.Regexp, text string) (int64, bool) {
	words := rePayoutWords.FindAllStringIndex(text, -1)
	for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
		near := false
		for _, w := range words {
			if w[0] < m[1]+payoutNear && m[0] < w[1]+payoutNear {
				near = true
				break
			}
		}
		if !near {
			continue
		}
		p, err := money.ParsePaise(strings.TrimRight(text[m[2]:m[3]], ","))
		if err == nil && p > 0 {
			return p, true
		}
	}
	return 0, false
}

// ParsePayout reads amount, date, bank last four and client code with a per-broker template (zerodha,
// groww) and then a generic one. from is the From header, text the subject plus body. It returns
// ErrNotPayout when the mail is not a payout and an error wrapping ErrUnreadable when no amount can be
// read. A date that cannot be read leaves PaidOn zero.
func ParsePayout(from, text string) (*Payout, error) {
	if !IsPayout(from, "", text) {
		return nil, ErrNotPayout
	}
	return parsePayout(from, text)
}

// HasPayoutWords says whether text speaks of a payout, a withdrawal or a running-account settlement.
func HasPayoutWords(text string) bool { return rePayoutWords.MatchString(text) }

// ParseKnownPayout is ParsePayout for a mail the caller already knows is from a broker (its sender
// names one the household has an account with): only the payout words are required.
func ParseKnownPayout(from, text string) (*Payout, error) {
	if !HasPayoutWords(text) {
		return nil, ErrNotPayout
	}
	return parsePayout(from, text)
}

func parsePayout(from, text string) (*Payout, error) {
	p := &Payout{Broker: senderBroker(from)}
	if p.Broker == "" {
		p.Broker = brokerFromText(text)
	}

	var amt int64
	var ok bool
	switch p.Broker {
	case "zerodha":
		if amt, ok = payoutAmount(reZerodhaAmount, text); ok {
			p.Template = "zerodha"
		}
	case "groww":
		if amt, ok = payoutAmount(reGrowwAmount, text); ok {
			p.Template = "groww"
		}
	}
	if !ok {
		p.Template = "generic"
		if amt, ok = nearPayoutWords(reCurrency, text); !ok {
			amt, ok = nearPayoutWords(reAmountOf, text)
		}
	}
	if !ok {
		return nil, errors.Join(ErrUnreadable, errors.New("no amount found"))
	}
	p.AmountPaise = amt
	p.PaidOn = paidOn(text)
	p.BankLast4 = bankLast4(text)
	p.ClientCode = clientCode(text)
	return p, nil
}

// ---------------------------------------------------------------------------
// Funds statements.

var (
	reFundsName = regexp.MustCompile(`(?i)funds? statement|ledger statement|client ledger|running account|quarterly settlement|retention statement|statement of funds|funds balance`)
	reNotFunds  = regexp.MustCompile(`(?i)contract note|\bcas\b|consolidated account statement`)

	reClosing = regexp.MustCompile(`(?i)\b(?:closing\s+bal(?:ance)?|net\s+balance|funds\s+available|balance\s+as\s+(?:on|of|at))\b`)
	rePeriod  = regexp.MustCompile(`(?i)\b(?:period|from|between)\b`)
	reAsOn    = regexp.MustCompile(`(?i)\bas\s+(?:on|of|at)\b`)
)

// IsFundsStatement says whether an attachment (by file name and the email's subject) is a funds statement.
// Contract notes and CAS files (by file name) are never funds statements; bank "statement of account"
// files match nothing here.
func IsFundsStatement(fileName, subject string) bool {
	norm := func(s string) string {
		return strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(s)), " ")
	}
	file := norm(fileName)
	if reNotFunds.MatchString(file) {
		return false
	}
	return reFundsName.MatchString(file) || reFundsName.MatchString(norm(subject))
}

// fundsBroker names the broker of a statement: a known broker word, else the first line that says
// broking / securities (trailing Ltd / Limited removed).
func fundsBroker(text string) string {
	if s := brokerFromText(text); s != "" {
		return s
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || len(line) > 60 || !reBrokerType.MatchString(line) {
			continue
		}
		low := strings.ToLower(line)
		for _, suf := range []string{" private limited", " pvt. ltd.", " pvt ltd", " limited", " ltd."} {
			low = strings.TrimSuffix(low, suf)
		}
		low = strings.TrimSuffix(low, " ltd")
		return contractnote.BrokerSlug(low)
	}
	return ""
}

// ParseFunds reads the closing balance and its date from a funds statement's text (PDF text layer or
// CSV / TSV). The last "Closing Balance / Net Balance / Funds available / Balance as on" line with an
// amount wins. The date is that line's own date, else the end of the statement period, else an "as on"
// date, else the last dated row. ErrNotFunds when either the balance or the date is missing.
func ParseFunds(text string) (*Funds, error) {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n", " ", " ").Replace(text)
	lines := strings.Split(text, "\n")

	var (
		closing  int64
		found    bool
		lineDate time.Time
	)
	for _, line := range lines {
		if strings.Contains(strings.ToLower(line), "opening") {
			continue
		}
		loc := reClosing.FindStringIndex(line)
		if loc == nil {
			continue
		}
		p, ok := lastAmount(blankDates(line)[loc[1]:])
		if !ok {
			continue
		}
		closing, found = p, true
		lineDate = time.Time{}
		if d := findDates(line); len(d) > 0 {
			lineDate = d[0].t
		}
	}
	if !found {
		return nil, ErrNotFunds
	}

	asOf := lineDate
	if asOf.IsZero() {
		for _, line := range lines {
			if rePeriod.MatchString(line) {
				if d := findDates(line); len(d) >= 2 {
					asOf = d[len(d)-1].t
				}
			}
		}
	}
	if asOf.IsZero() {
		for _, line := range lines {
			if strings.Contains(strings.ToLower(line), "opening") {
				continue
			}
			if loc := reAsOn.FindStringIndex(line); loc != nil {
				if d := findDates(line[loc[1]:]); len(d) > 0 {
					asOf = d[0].t
				}
			}
		}
	}
	if asOf.IsZero() {
		for _, line := range lines {
			l := strings.Trim(strings.TrimSpace(line), `"'`)
			if d := findDates(l); len(d) > 0 && d[0].start == 0 {
				asOf = d[0].t
			}
		}
	}
	if asOf.IsZero() {
		return nil, ErrNotFunds
	}
	return &Funds{AsOf: asOf, ClosingPaise: closing, ClientCode: clientCode(text), Broker: fundsBroker(text)}, nil
}
