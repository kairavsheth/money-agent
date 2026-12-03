// Package cas parses Indian mutual-fund Consolidated Account Statements (CAS).
//
// CAS PDFs arrive by email, locked with a password (CAMS/KFintech: the one the investor chose, or
// their PAN). The text layer is extracted with poppler's `pdftotext -layout` (see
// statement.PDFTools), which keeps the statement's rows as lines of column-aligned text. This
// package works on that text: it never sees the PDF, so a fixture or an email-body paste parses the
// same way.
//
// The layout is the CAMS/KFintech "detailed" statement: a header (period, investor), then per AMC
// its folios, per folio its schemes, and per scheme an opening balance, dated transaction rows and a
// closing balance with NAV, cost and market value. The row shapes follow what the open-source
// casparser project documents (its header, folio, scheme, "Opening/Closing Unit Balance" and
// transaction regexes); the code here is written from scratch.
//
// Units are held as int64 ×10000 and NAVs as rupees ×10000 (the statement prints 3 or 4 decimals), so
// no float ever touches a quantity or an amount; money is integer paise.
package cas

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

// ErrNotCAS is returned (wrapped) when the text has none of a CAS's landmarks.
var ErrNotCAS = errors.New("not a mutual-fund consolidated account statement")

// Statement kinds.
const KindCAMSDetailed = "cams_detailed"

// Transaction kinds.
const (
	KindPurchase         = "purchase"
	KindPurchaseSIP      = "purchase_sip"
	KindRedemption       = "redemption"
	KindSwitchIn         = "switch_in"
	KindSwitchOut        = "switch_out"
	KindDividendPayout   = "dividend_payout"
	KindDividendReinvest = "dividend_reinvest"
	KindSegregation      = "segregation"
	KindStampDuty        = "stamp_duty"
	KindSTT              = "stt"
	KindTDS              = "tds"
	KindReversal         = "reversal"
	KindMisc             = "misc"
)

// Statement is one parsed CAS.
type Statement struct {
	Kind                 string // "cams_detailed"
	PeriodFrom, PeriodTo time.Time
	InvestorName, Email  string
	PAN                  string // the investor's PAN: the first folio's, since the header does not print it
	Folios               []Folio
	Warnings             []string
}

// Folio is an investor's account with one AMC.
type Folio struct {
	AMC     string
	FolioNo string // "1234567/89": the statement prints "1234567 / 89"; spaces around the slash are dropped
	PAN     string
	Schemes []Scheme
}

// Scheme is one scheme held in a folio, with its transactions in the statement period.
type Scheme struct {
	Name     string
	ISIN     string
	AMFICode string // only when the statement prints one ("AMFI Code: 120503"); usually empty
	// SchemeCode is the registrar's scheme code printed before the name ("128TSDGG-...").
	SchemeCode string
	RTA        string // "CAMS" or "KFINTECH"
	Advisor    string // "DIRECT" or an ARN
	Opening    int64  // units ×10000
	Closing    int64  // units ×10000
	CloseNAV   int64  // rupees ×10000, 0 if absent
	// CostValuePaise and MarketValuePaise are 0 if absent.
	CostValuePaise, MarketValuePaise int64
	// CloseDate is the date the closing NAV and market value are quoted for.
	CloseDate    time.Time
	Transactions []Txn
}

// Txn is one printed transaction row.
type Txn struct {
	Date        time.Time
	Description string
	// Kind is one of the Kind* constants, classified from the description and the signs.
	Kind        string
	AmountPaise int64 // signed as printed (purchases +, redemptions -)
	Units       int64 // ×10000, signed (+in, -out), 0 for tax lines
	NAV         int64 // ×10000, 0 for tax lines
	Balance     int64 // units ×10000 after this line, 0 for tax lines
	HasBalance  bool
}

// IsTax reports whether the row is a duty/tax line (stamp duty, STT, TDS) rather than a unit movement.
func (t Txn) IsTax() bool {
	return t.Kind == KindStampDuty || t.Kind == KindSTT || t.Kind == KindTDS
}

var (
	reDate     = `\d{2}-[A-Za-z]{3}-\d{4}`
	rePeriod   = regexp.MustCompile(`(` + reDate + `)\s+To\s+(` + reDate + `)`)
	reEmail    = regexp.MustCompile(`(?i)e-?mail(?:\s+id)?\s*:\s*(\S+@\S+)`)
	reFolio    = regexp.MustCompile(`^Folio\s+No\s*:\s*(.+?)(?:\s{2,}|\s+PAN\s*:|$)`)
	rePANField = regexp.MustCompile(`PAN\s*:\s*([A-Z]{5}[0-9]{4}[A-Z])`)
	reScheme   = regexp.MustCompile(`^([A-Za-z0-9]+)\s*-\s*(.+?)\s*-\s*ISIN\s*:\s*([A-Z0-9]{12})\s*(?:\(\s*Advisor\s*:\s*([^)]*)\))?\s*(?:Registrar\s*:\s*(\S+))?`)
	reAMFI     = regexp.MustCompile(`(?i)AMFI(?:\s*Code)?\s*:?\s*(\d{5,6})`)
	reOpening  = regexp.MustCompile(`(?i)^Opening\s+Unit\s+Balance\s*:\s*(\(?-?[\d,]+(?:\.\d+)?\)?)`)
	reClosing  = regexp.MustCompile(`(?i)^Closing\s+Unit\s+Balance\s*:\s*(\(?-?[\d,]+(?:\.\d+)?\)?)`)
	reCloseNAV = regexp.MustCompile(`(?i)NAV\s+on\s+(` + reDate + `)\s*:\s*INR\s*([\d,]+(?:\.\d+)?)`)
	reCost     = regexp.MustCompile(`(?i)Total\s+Cost\s+Value\s*:\s*(?:INR\s*)?([\d,]+(?:\.\d+)?)`)
	reMarket   = regexp.MustCompile(`(?i)Market\s+Value\s+on\s+(` + reDate + `)\s*:\s*INR\s*([\d,]+(?:\.\d+)?)`)
	reTxnDate  = regexp.MustCompile(`^(` + reDate + `)\s+(.*)$`)
	rePage     = regexp.MustCompile(`(?i)^Page\s+\d+(\s+of\s+\d+)?$`)
	reNumber   = regexp.MustCompile(`^\(?-?\d[\d,]*\.\d+\)?$`)
	reAMC      = regexp.MustCompile(`(?i)(Mutual\s+Fund|\bMF)$`)
	rePAN      = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)
	reEnd      = regexp.MustCompile(`(?i)^\*+\s*End\s+of\s+Statement`)
)

// furniture are the words of the repeated column-header block ("Date Transaction Amount Units
// Price Unit (INR) Balance"). A line made only of them is page furniture.
var furniture = map[string]bool{
	"date": true, "transaction": true, "amount": true, "units": true, "price": true, "unit": true,
	"balance": true, "(inr)": true, "(units)": true, "(rs.)": true, "(rs)": true, "nav": true,
}

func isFurniture(line string) bool {
	if rePage.MatchString(line) || reEnd.MatchString(line) {
		return true
	}
	words := strings.Fields(strings.ToLower(line))
	if len(words) == 0 {
		return true
	}
	for _, w := range words {
		if !furniture[w] {
			return false
		}
	}
	return true
}

// Parse reads the layout text of a CAMS/KFintech detailed CAS. It errors when the text has neither
// a statement period nor any folio; anything it cannot place inside a scheme becomes a warning
// rather than a failure, because the figures are cross-checked by Check afterwards.
func Parse(text []byte) (*Statement, error) {
	p := &parser{st: &Statement{Kind: KindCAMSDetailed}}
	lines := joinWrapped(strings.Split(strings.ReplaceAll(string(text), "\r\n", "\n"), "\n"))
	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		if strings.Contains(raw, "\f") {
			// pdftotext puts a form feed at every page break; what follows is the repeated page
			// header until the next real row, so a continuation line cannot be mistaken for it.
			p.pageHead = true
			raw = strings.ReplaceAll(raw, "\f", "")
		}
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		// The closing line's NAV / cost / market value wrap onto following lines.
		if reClosing.MatchString(line) {
			for i+1 < len(lines) && len(strings.TrimSpace(lines[i+1])) > 0 && p.isClosingTail(strings.TrimSpace(lines[i+1])) {
				i++
				line += "   " + strings.TrimSpace(lines[i])
			}
		}
		p.line(line)
	}
	p.flushFolio()
	st := p.st
	if st.PeriodFrom.IsZero() && len(st.Folios) == 0 {
		return nil, fmt.Errorf("%w: no statement period or folio found", ErrNotCAS)
	}
	if len(st.Folios) == 0 {
		return nil, fmt.Errorf("%w: no folios found", ErrNotCAS)
	}
	if st.PAN == "" {
		for _, f := range st.Folios {
			if f.PAN != "" {
				st.PAN = f.PAN
				break
			}
		}
	}
	return st, nil
}

type parser struct {
	st       *Statement
	amc      string
	folio    *Folio
	scheme   *Scheme
	last     *Txn // the transaction a continuation line extends
	pageHead bool
	nameNext bool
	// pending numbers: a transaction row whose figures wrapped onto the next line.
}

func (p *parser) warn(format string, a ...any) {
	p.st.Warnings = append(p.st.Warnings, fmt.Sprintf(format, a...))
}

func (p *parser) isClosingTail(s string) bool {
	return reCloseNAV.MatchString(s) || reCost.MatchString(s) || reMarket.MatchString(s)
}

func (p *parser) flushScheme() {
	if p.scheme == nil {
		return
	}
	if p.folio != nil {
		p.folio.Schemes = append(p.folio.Schemes, *p.scheme)
	}
	p.scheme, p.last = nil, nil
}

func (p *parser) flushFolio() {
	p.flushScheme()
	if p.folio != nil {
		p.st.Folios = append(p.st.Folios, *p.folio)
		p.folio = nil
	}
}

func (p *parser) line(line string) {
	st := p.st
	if rePage.MatchString(line) {
		p.pageHead = true
		return
	}
	if m := rePeriod.FindStringSubmatch(line); m != nil && !strings.ContainsAny(rePeriod.ReplaceAllString(line, ""), "0123456789") {
		// The period line also heads every page; it starts with a date, so it must be caught before
		// it can be read as a transaction row.
		if st.PeriodFrom.IsZero() {
			st.PeriodFrom, _ = parseDate(m[1])
			st.PeriodTo, _ = parseDate(m[2])
		}
		return
	}
	if st.Email == "" && p.folio == nil {
		if m := reEmail.FindStringSubmatch(line); m != nil {
			st.Email = strings.TrimRight(m[1], ".,;")
			p.nameNext = true
			return
		}
	}
	if p.nameNext {
		p.nameNext = false
		st.InvestorName = line
		return
	}
	if m := reFolio.FindStringSubmatch(line); m != nil {
		p.flushFolio()
		f := &Folio{AMC: p.amc, FolioNo: normaliseFolio(m[1])}
		if pm := rePANField.FindStringSubmatch(line); pm != nil {
			f.PAN = pm[1]
		}
		p.folio = f
		p.pageHead = false
		return
	}
	if m := reScheme.FindStringSubmatch(line); m != nil && p.folio != nil {
		p.flushScheme()
		s := &Scheme{SchemeCode: m[1], Name: strings.Join(strings.Fields(m[2]), " "), ISIN: m[3], Advisor: strings.TrimSpace(m[4]), RTA: m[5]}
		if am := reAMFI.FindStringSubmatch(line); am != nil {
			s.AMFICode = am[1]
		}
		p.scheme = s
		p.pageHead = false
		return
	}
	if m := reOpening.FindStringSubmatch(line); m != nil && p.scheme != nil {
		v, err := parseDecimal(m[1], 4)
		if err != nil {
			p.warn("%s: opening balance %q: %v", p.scheme.Name, m[1], err)
		}
		p.scheme.Opening = v
		p.pageHead = false
		return
	}
	if m := reClosing.FindStringSubmatch(line); m != nil && p.scheme != nil {
		p.closing(m[1], line)
		return
	}
	if m := reTxnDate.FindStringSubmatch(line); m != nil && p.scheme != nil {
		p.pageHead = false
		p.txn(m[1], m[2])
		return
	}
	// An AMC heading sits between a scheme's closing line and the next folio.
	if p.scheme == nil && reAMC.MatchString(line) && !strings.ContainsAny(line, "0123456789:") {
		p.flushFolio()
		p.amc = strings.Join(strings.Fields(line), " ")
		return
	}
	// Anything else inside a scheme is the wrapped tail of the last description, unless it is the
	// repeated page header.
	if p.scheme != nil && p.last != nil && !p.pageHead && !isFurniture(line) {
		p.continuation(line)
	}
}

func (p *parser) closing(units, line string) {
	s := p.scheme
	v, err := parseDecimal(units, 4)
	if err != nil {
		p.warn("%s: closing balance %q: %v", s.Name, units, err)
	}
	s.Closing = v
	if m := reCloseNAV.FindStringSubmatch(line); m != nil {
		s.CloseDate, _ = parseDate(m[1])
		s.CloseNAV, _ = parseDecimal(m[2], 4)
	}
	if m := reCost.FindStringSubmatch(line); m != nil {
		s.CostValuePaise, _ = parseDecimal(m[1], 2)
	}
	if m := reMarket.FindStringSubmatch(line); m != nil {
		s.MarketValuePaise, _ = parseDecimal(m[2], 2)
		if s.CloseDate.IsZero() {
			s.CloseDate, _ = parseDate(m[1])
		}
	}
	p.flushScheme()
}

// numericTail splits trailing number tokens (at most 4) off a row and returns the leading text.
func numericTail(s string) (text string, nums []string) {
	f := strings.Fields(s)
	end := len(f)
	for end > 0 && len(nums) < 4 && (reNumber.MatchString(f[end-1]) || f[end-1] == "--") {
		nums = append([]string{f[end-1]}, nums...)
		end--
	}
	return strings.Join(f[:end], " "), nums
}

func (p *parser) txn(dateStr, rest string) {
	d, err := parseDate(dateStr)
	if err != nil {
		p.warn("bad date %q", dateStr)
		return
	}
	desc, nums := numericTail(rest)
	t := Txn{Date: d, Description: desc}
	p.assign(&t, nums)
	t.Kind = classify(t)
	p.scheme.Transactions = append(p.scheme.Transactions, t)
	p.last = &p.scheme.Transactions[len(p.scheme.Transactions)-1]
}

// assign maps a row's trailing figures onto the columns: amount, units, NAV, balance. A tax line
// carries the amount alone; a four-figure row is the usual case; three figures are units, NAV and
// balance (a bonus or segregation row has no amount).
func (p *parser) assign(t *Txn, nums []string) {
	if len(nums) == 0 {
		return
	}
	get := func(s string, scale int) int64 {
		if s == "--" {
			return 0
		}
		v, err := parseDecimal(s, scale)
		if err != nil {
			p.warn("%s: figure %q: %v", t.Date.Format("02-Jan-2006"), s, err)
		}
		return v
	}
	switch len(nums) {
	case 1:
		t.AmountPaise = get(nums[0], 2)
	case 3:
		t.Units, t.NAV, t.Balance, t.HasBalance = get(nums[0], 4), get(nums[1], 4), get(nums[2], 4), true
	case 4:
		t.AmountPaise, t.Units, t.NAV, t.Balance, t.HasBalance = get(nums[0], 2), get(nums[1], 4), get(nums[2], 4), get(nums[3], 4), true
	default:
		p.warn("%s %q: %d figures where 1, 3 or 4 were expected; figures ignored", t.Date.Format("02-Jan-2006"), t.Description, len(nums))
	}
}

// continuation appends a wrapped description line, and takes the figures too when the row's
// numbers wrapped with it.
func (p *parser) continuation(line string) {
	text, nums := numericTail(line)
	t := p.last
	if len(nums) > 0 && !t.HasBalance && t.AmountPaise == 0 && t.Units == 0 {
		p.assign(t, nums)
	} else if len(nums) > 0 {
		text = line // numbers inside prose are part of the description
	}
	if text != "" {
		t.Description = strings.TrimSpace(t.Description + " " + text)
	}
	t.Kind = classify(*t)
}

// classify names a row from its description and the signs of its figures. The vocabulary follows
// casparser's transaction types; the tax rows are matched first because their descriptions are the
// "*** Stamp Duty ***" banners.
func classify(t Txn) string {
	d := strings.ToLower(t.Description)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(d, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("stamp duty"):
		return KindStampDuty
	case has("stt paid", "securities transaction tax", "*** stt"):
		return KindSTT
	case has("tds"):
		return KindTDS
	case has("reversal", "rejection", "cancelled", "cancellation"):
		return KindReversal
	case has("segregat"):
		return KindSegregation
	case has("dividend", "idcw", "income distribution"):
		if has("reinvest") || (t.Units > 0 && !has("payout", "paid")) {
			return KindDividendReinvest
		}
		return KindDividendPayout
	case has("switch", "lateral shift"):
		if has("switch out", "switch-out", "switchout", "shift out", "switched out") || (t.Units < 0 && !has("switch in", "switch-in", "shift in")) {
			return KindSwitchOut
		}
		return KindSwitchIn
	case t.Units < 0:
		return KindRedemption
	case has("redemption", "redeem", "withdrawal"):
		return KindRedemption
	case has("systematic", "sip"):
		return KindPurchaseSIP
	case has("purchase", "subscription", "nfo", "new investment", "investment"):
		return KindPurchase
	case t.Units > 0 && t.AmountPaise > 0:
		return KindPurchase
	}
	return KindMisc
}

func normaliseFolio(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, " / ", "/")
	s = strings.ReplaceAll(s, "/ ", "/")
	return strings.ReplaceAll(s, " /", "/")
}

// joinWrapped glues a scheme name that wrapped onto a second line back together: a line with no
// "ISIN:" followed by a line that has one and does not itself start a new "CODE-name" scheme row.
func joinWrapped(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); i++ {
		cur := lines[i]
		t := strings.TrimSpace(cur)
		if i+1 < len(lines) && t != "" && !strings.Contains(t, "ISIN") && looksLikeSchemeStart(t) {
			next := strings.TrimSpace(strings.ReplaceAll(lines[i+1], "\f", ""))
			if strings.Contains(next, "ISIN") && !reScheme.MatchString(next) {
				out = append(out, strings.TrimSpace(strings.ReplaceAll(cur, "\f", ""))+" "+next)
				if strings.Contains(cur, "\f") || strings.Contains(lines[i+1], "\f") {
					out[len(out)-1] = "\f" + out[len(out)-1]
				}
				i++
				continue
			}
		}
		out = append(out, cur)
	}
	return out
}

var reSchemeStart = regexp.MustCompile(`^[A-Za-z0-9]+\s*-\s*\S`)

func looksLikeSchemeStart(t string) bool {
	return reSchemeStart.MatchString(t) && !reTxnDate.MatchString(t) && !strings.HasPrefix(strings.ToLower(t), "folio")
}

// Read parses a CAS from a PDF (locked or not; passwords are tried in order) or from layout text. It
// returns the password that opened the PDF ("" when none was needed) and appends Check's findings to
// the statement's warnings, so the caller sees a misread layout without calling Check itself.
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
	st.Warnings = append(st.Warnings, Check(st)...)
	return st, pw, nil
}
