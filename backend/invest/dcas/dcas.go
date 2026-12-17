// Package dcas parses depository consolidated account statements (the monthly eCAS from NSDL or
// CDSL) into demat holdings.
//
// Like package cas it works on the text of `pdftotext -layout` and keys off signals (account
// headers, ISINs, numeric tokens) rather than fixed columns, so layout drift between depositories
// and years does not break it. Quantities stay decimal text and money is integer paise.
package dcas

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

// ErrNotDepositoryCAS is returned when the text is not an NSDL/CDSL consolidated statement.
var ErrNotDepositoryCAS = errors.New("not a depository CAS")

// Statement is one parsed depository CAS.
type Statement struct {
	Depository   string    // "NSDL" or "CDSL" (the one that issued the statement)
	AsOf         time.Time // holdings date: the period end / "as on" date, midnight UTC
	PeriodFrom   time.Time // zero if not printed
	InvestorName string
	PAN          string // first PAN printed (uppercase), "" if none or only masked
	Accounts     []Account
	Warnings     []string
}

// Account is one demat account.
type Account struct {
	Depository string // "NSDL" or "CDSL" for this account
	DPID       string // "IN300123" (NSDL) or the first 8 digits of a CDSL BO ID
	ClientID   string // 8 digits
	BOID       string // DPID+ClientID without spaces
	DPName     string // depository participant (broker) name when printed
	Holdings   []Holding
}

// Holding is one security held in an account.
type Holding struct {
	ISIN       string
	Name       string
	Qty        string // decimal text, commas removed, trailing zeros after the point trimmed
	ValuePaise int64  // market value if printed, else 0
}

// Last4 returns the last 4 digits of the client id.
func (a Account) Last4() string {
	if len(a.ClientID) <= 4 {
		return a.ClientID
	}
	return a.ClientID[len(a.ClientID)-4:]
}

const dateExpr = `\d{1,2}[-/ ](?:[A-Za-z]{3,9}|\d{1,2})[-/ ]\d{4}`

var (
	nsdlMention = regexp.MustCompile(`(?i)\bNSDL\b|National\s+Securities\s+Depository`)
	cdslMention = regexp.MustCompile(`(?i)\bCDSL\b|Central\s+Depository\s+Services`)

	dpClientRE = regexp.MustCompile(`(?i)\bDP\s*ID\s*[:\-]?\s*(IN[A-Z0-9]{6}|\d{8})\b.*?\bClient\s*ID\s*[:\-]?\s*(\d{8})\b`)
	dpOnlyRE   = regexp.MustCompile(`(?i)\bDP\s*ID\s*[:\-]?\s*(IN[A-Z0-9]{6}|\d{8})\b`)
	clientRE   = regexp.MustCompile(`(?i)^\s*Client\s*ID\s*[:\-]?\s*(\d{8})\b`)
	boidRE     = regexp.MustCompile(`(?i)\bBO\s*ID\s*[:\-]?\s*(\d(?:[ ]?\d){15})\b`)
	dpNameRE   = regexp.MustCompile(`(?i)\bDP\s*Name\s*[:\-]\s*(.+)`)

	folioRE = regexp.MustCompile(`(?i)mutual\s+fund\s+folios|\bMF\s+folios|\bFolio\s+No`)
	isinRE  = regexp.MustCompile(`\bIN[A-Z0-9]{9}[0-9]\b`)
	panRE   = regexp.MustCompile(`\b[A-Z]{5}[0-9]{4}[A-Z]\b`)
	numRE   = regexp.MustCompile(`^\(?-?\d[\d,]*(?:\.\d+)?\)?$`)
	totalRE = regexp.MustCompile(`(?i)\btotal\b`)
	wideGap = regexp.MustCompile(`\s{2,}`)

	periodRE = regexp.MustCompile(`(?i)(?:period|from)\s*(?:from\s*)?:?\s*(` + dateExpr + `)\s*(?:to|-|–)\s*(` + dateExpr + `)`)
	asOnRE   = regexp.MustCompile(`(?i)\bas\s+on\s*:?\s*(` + dateExpr + `)`)
	dateRE   = regexp.MustCompile(`^(\d{1,2})[-/ ]([A-Za-z]{3,9}|\d{1,2})[-/ ](\d{4})$`)

	nameLabelRE = regexp.MustCompile(`(?i)^\s*(?:(?:primary|first)\s+holder|(?:investor|account\s+holder|holder)\s+name|name\s+of\s+the\s+(?:account\s+)?holder|name)\s*[:\-]\s*(.+)`)

	// The transaction part of a "_TXN" statement lists each ISIN again with dated debits and credits
	// (and opening/closing balances, transaction ids); only the holding part says what is held.
	txnSectionRE  = regexp.MustCompile(`(?i)statement\s+of\s+transactions?|transactions?\s+(?:details|statement)|transactions?\s+for\s+the\s+period`)
	holdSectionRE = regexp.MustCompile(`(?i)holding\s+statement|statement\s+of\s+holdings?|holdings?\s+(?:as\s+on|details|summary)|balance\s+as\s+on`)
	rowDateRE     = regexp.MustCompile(`(?i)\b\d{1,2}[-/](?:\d{1,2}|[a-z]{3})[-/]\d{2,4}\b`)
	txnWordRE     = regexp.MustCompile(`(?i)\b(?:opening|closing)\s+balance\b|\b(?:by|to)\s+(?:cdsl|nsdl)\b|\btxn\b|\bsettlement\b|\bpay[\s-]?(?:in|out)\b`)

	noHoldingRE = regexp.MustCompile(`(?i)\b(?:no|nil)\s+holdings?\b|\bsummary\b|holding\s+statement`)
	furnitureRE = regexp.MustCompile(`(?i)\bpage\s+\d|\bstatement\b|\bportfolio\b|\bISIN\b|\bfolio\b|\bDP\s*(?:id|name)\b|\bBO\s*ID\b|\bclient\b|\bmutual\s+fund\b|\bPAN\b|^\s*\*`)
)

var months = map[string]time.Month{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

func parseDate(s string) (time.Time, bool) {
	m := dateRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return time.Time{}, false
	}
	var day, year, mon int
	fmt.Sscanf(m[1], "%d", &day)
	fmt.Sscanf(m[3], "%d", &year)
	if n, ok := months[strings.ToLower(m[2])[:min(3, len(m[2]))]]; ok && !isDigits(m[2]) {
		mon = int(n)
	} else if isDigits(m[2]) {
		fmt.Sscanf(m[2], "%d", &mon)
	}
	if mon < 1 || mon > 12 || day < 1 || day > 31 {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(mon), day, 0, 0, 0, 0, time.UTC)
	if t.Day() != day {
		return time.Time{}, false
	}
	return t, true
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

type header struct {
	line int
	acct Account
	used int // extra line consumed by a header split across two lines (0 or 1)
}

// matchHeader recognises an account header on lines[i].
func matchHeader(lines []string, i int) (header, bool) {
	l := lines[i]
	var dp, cl string
	used := 0
	if m := dpClientRE.FindStringSubmatch(l); m != nil {
		dp, cl = m[1], m[2]
	} else if m := dpOnlyRE.FindStringSubmatch(l); m != nil && i+1 < len(lines) {
		if c := clientRE.FindStringSubmatch(lines[i+1]); c != nil {
			dp, cl, used = m[1], c[1], 1
		}
	}
	if dp != "" {
		dp = strings.ToUpper(dp)
		a := Account{DPID: dp, ClientID: cl, BOID: dp + cl}
		if strings.HasPrefix(dp, "IN") {
			a.Depository = "NSDL"
		} else {
			a.Depository = "CDSL"
		}
		return header{line: i, acct: a, used: used}, true
	}
	if m := boidRE.FindStringSubmatch(l); m != nil {
		bo := strings.ReplaceAll(m[1], " ", "")
		return header{line: i, acct: Account{Depository: "CDSL", DPID: bo[:8], ClientID: bo[8:], BOID: bo}}, true
	}
	return header{}, false
}

// Parse parses the text of a depository CAS.
func Parse(text []byte) (*Statement, error) {
	raw := strings.Split(strings.ReplaceAll(string(text), "\r", ""), "\n")
	lines := raw
	full := string(text)

	st := &Statement{}

	// Account headers.
	var heads []header
	headAt := map[int]int{} // line -> index in heads (including consumed continuation lines)
	for i := 0; i < len(lines); i++ {
		if h, ok := matchHeader(lines, i); ok {
			headAt[i] = len(heads)
			if h.used == 1 {
				headAt[i+1] = len(heads)
			}
			heads = append(heads, h)
			i += h.used
		}
	}

	// Depository of the statement.
	st.Depository = issuer(lines, full)
	hasFolio := folioRE.MatchString(full)
	if len(heads) == 0 && (st.Depository == "" || hasFolio) {
		return nil, ErrNotDepositoryCAS
	}

	// Dates.
	if m := periodRE.FindStringSubmatch(full); m != nil {
		from, ok1 := parseDate(m[1])
		to, ok2 := parseDate(m[2])
		if ok1 && ok2 {
			st.PeriodFrom, st.AsOf = from, to
		}
	}
	if st.AsOf.IsZero() {
		for _, m := range asOnRE.FindAllStringSubmatch(full, -1) {
			if t, ok := parseDate(m[1]); ok {
				st.AsOf = t
				break
			}
		}
	}
	if st.AsOf.IsZero() {
		return nil, errors.New("no statement date")
	}

	st.PAN = panRE.FindString(full)
	for _, l := range lines {
		if m := nameLabelRE.FindStringSubmatch(l); m != nil {
			if n := strings.TrimSpace(wideGap.Split(strings.TrimSpace(m[1]), 2)[0]); n != "" {
				st.InvestorName = n
				break
			}
		}
	}

	// DP names: each goes to the nearest header within 3 lines.
	dpNames := make([]string, len(heads))
	for i, l := range lines {
		m := dpNameRE.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		name := strings.TrimSpace(wideGap.Split(strings.TrimSpace(m[1]), 2)[0])
		best, bestD := -1, 4
		for hi, h := range heads {
			d := h.line - i
			if d < 0 {
				d = -d
			}
			if d < bestD {
				best, bestD = hi, d
			}
		}
		if best >= 0 && dpNames[best] == "" {
			dpNames[best] = name
		}
	}

	// Walk lines attaching holdings.
	acctIdx := map[string]int{} // BOID -> index in st.Accounts
	cur := -1
	inMF, inTxn := false, false
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if hi, ok := headAt[i]; ok {
			h := heads[hi]
			if i == h.line {
				inMF = false
				if idx, seen := acctIdx[h.acct.BOID]; seen {
					cur = idx
					if st.Accounts[cur].DPName == "" {
						st.Accounts[cur].DPName = dpNames[hi]
					}
				} else {
					a := h.acct
					a.DPName = dpNames[hi]
					st.Accounts = append(st.Accounts, a)
					cur = len(st.Accounts) - 1
					acctIdx[a.BOID] = cur
				}
			}
			continue
		}
		if folioRE.MatchString(l) {
			inMF = true
			continue
		}
		if txnSectionRE.MatchString(l) && !isinRE.MatchString(l) {
			inTxn = true
			continue
		}
		if holdSectionRE.MatchString(l) && !isinRE.MatchString(l) {
			inTxn = false
			continue
		}
		if cur < 0 || inMF || inTxn || totalRE.MatchString(l) {
			continue
		}
		loc := isinRE.FindStringIndex(l)
		if loc == nil {
			continue
		}
		// A dated row or one that names a balance or a transfer is a transaction, never a holding
		// (prod 2026-12-16: CDSL _TXN statements gave HDFC Bank 6,76,262 units).
		if rowDateRE.MatchString(l) || txnWordRE.MatchString(l) {
			continue
		}
		hd, ok := parseHolding(l, loc)
		if !ok {
			continue
		}
		// Wrapped name continuation.
		for k := 0; k < 2 && i+1 < len(lines); k++ {
			nx := lines[i+1]
			if !isContinuation(nx) {
				break
			}
			if _, isHead := headAt[i+1]; isHead {
				break
			}
			hd.Name = strings.TrimSpace(hd.Name + " " + strings.Join(strings.Fields(nx), " "))
			i++
		}
		addHolding(st, &st.Accounts[cur], hd)
	}
	return st, nil
}

func isContinuation(l string) bool {
	t := strings.TrimSpace(l)
	if t == "" || len(t) > 60 {
		return false
	}
	if isinRE.MatchString(t) || totalRE.MatchString(t) || noHoldingRE.MatchString(t) ||
		furnitureRE.MatchString(t) || dpNameRE.MatchString(t) || folioRE.MatchString(t) {
		return false
	}
	for _, f := range strings.Fields(t) {
		if numRE.MatchString(f) {
			return false
		}
	}
	return true
}

func issuer(lines []string, full string) string {
	seen := 0
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		seen++
		if seen > 15 {
			break
		}
		n, c := nsdlMention.FindStringIndex(l), cdslMention.FindStringIndex(l)
		switch {
		case n != nil && (c == nil || n[0] < c[0]):
			return "NSDL"
		case c != nil:
			return "CDSL"
		}
	}
	n, c := nsdlMention.FindStringIndex(full), cdslMention.FindStringIndex(full)
	switch {
	case n != nil && (c == nil || n[0] < c[0]):
		return "NSDL"
	case c != nil:
		return "CDSL"
	}
	return ""
}

func parseHolding(l string, loc []int) (Holding, bool) {
	h := Holding{ISIN: l[loc[0]:loc[1]]}
	var nameToks, nums []string
	for _, f := range strings.Fields(l[loc[1]:]) {
		if numRE.MatchString(f) {
			nums = append(nums, f)
		} else if len(nums) == 0 {
			nameToks = append(nameToks, f)
		}
	}
	if len(nums) == 0 {
		return h, false
	}
	h.Name = strings.Join(nameToks, " ")
	if h.Name == "" { // name printed before the ISIN
		var pre []string
		for _, f := range strings.Fields(l[:loc[0]]) {
			if !numRE.MatchString(f) {
				pre = append(pre, f)
			}
		}
		h.Name = strings.Join(pre, " ")
	}
	qty, ok := normQty(nums[0])
	if !ok {
		return h, false
	}
	h.Qty = qty
	if len(nums) >= 3 {
		h.ValuePaise = parsePaise(nums[len(nums)-1])
		// Units × price = value: the column that satisfies it is the balance, whatever comes first
		// (a serial number, a transaction id). A valued row none satisfies is not read.
		price, value := ratOf(nums[len(nums)-2]), ratOf(nums[len(nums)-1])
		if price != nil && value != nil && price.Sign() > 0 && value.Sign() > 0 {
			best := ""
			for _, n := range nums[:len(nums)-2] {
				q := ratOf(n)
				if q == nil || q.Sign() < 0 {
					continue
				}
				if near(new(big.Rat).Mul(q, price), value) {
					best = n
					break
				}
			}
			if best == "" {
				return h, false
			}
			h.Qty, _ = normQty(best)
		}
	}
	// Shares and bonds (ISIN INE…) are held in whole units; a fraction there is a price or an
	// amount read as the quantity.
	if strings.HasPrefix(h.ISIN, "INE") {
		if q := ratOf(h.Qty); q == nil || !q.IsInt() {
			return h, false
		}
	}
	return h, true
}

func ratOf(s string) *big.Rat {
	s = strings.ReplaceAll(s, ",", "")
	if strings.ContainsAny(s, "()-") {
		return nil
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil
	}
	return r
}

// near: within 1% (prices print rounded) or one rupee.
func near(a, b *big.Rat) bool {
	d := new(big.Rat).Sub(a, b)
	d.Abs(d)
	if d.Cmp(big.NewRat(1, 1)) <= 0 {
		return true
	}
	return d.Mul(d, big.NewRat(100, 1)).Cmp(b) <= 0
}

func normQty(s string) (string, bool) {
	s = strings.ReplaceAll(s, ",", "")
	if strings.ContainsAny(s, "()-") {
		return "", false
	}
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimSuffix(s, ".")
	}
	if s == "" {
		s = "0"
	}
	return s, true
}

func parsePaise(s string) int64 {
	s = strings.ReplaceAll(s, ",", "")
	if strings.ContainsAny(s, "()-") {
		return 0
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0
	}
	r.Mul(r, big.NewRat(100, 1))
	// round half up
	r.Add(r, big.NewRat(1, 2))
	n := new(big.Int).Quo(r.Num(), r.Denom())
	if !n.IsInt64() {
		return 0
	}
	return n.Int64()
}

func addHolding(st *Statement, a *Account, h Holding) {
	for i := range a.Holdings {
		e := &a.Holdings[i]
		if e.ISIN != h.ISIN {
			continue
		}
		// One line with a market value is the holding; one without is something else that names the
		// ISIN (a pledge, a transaction): keep the valued one rather than add them up.
		if (e.ValuePaise > 0) != (h.ValuePaise > 0) {
			if h.ValuePaise > 0 {
				*e = h
			}
			st.Warnings = append(st.Warnings, fmt.Sprintf("account %s: ISIN %s listed more than once; kept the line with a value", a.BOID, h.ISIN))
			return
		}
		x, _ := new(big.Rat).SetString(e.Qty)
		y, _ := new(big.Rat).SetString(h.Qty)
		x.Add(x, y)
		e.Qty, _ = normQty(x.FloatString(6))
		e.ValuePaise += h.ValuePaise
		st.Warnings = append(st.Warnings, fmt.Sprintf("account %s: ISIN %s listed more than once; quantities summed", a.BOID, h.ISIN))
		return
	}
	a.Holdings = append(a.Holdings, h)
}

// Read extracts text from a PDF (or takes plain text as is) and parses it. The returned string is
// the PDF password that worked, if any.
func Read(ctx context.Context, data []byte, passwords []string, tools statement.PDFTools) (*Statement, string, error) {
	text, pw := data, ""
	if statement.IsPDF(data) {
		var err error
		if text, pw, err = tools.PDFText(ctx, data, passwords); err != nil {
			return nil, "", err
		}
	}
	st, err := Parse(text)
	if err != nil {
		return nil, pw, err
	}
	return st, pw, nil
}
