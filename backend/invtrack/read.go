// Package invtrack follows the household's investment money that no contract note or CAS covers
// on time (package N3): SIPs and their monthly instalments, dividends (announced, paid, credited),
// and IPO bids with the money they block, debit or release. Everything is found from sources first:
// fund-house, registrar, depository and bank SMS and mail (read here in code, never a model), the
// bank lines in the books, and SIP purchases in an imported CAS. Cards ask only when the sources
// don't settle it.
package invtrack

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/found"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Notice kinds.
const (
	SIPPaid       = "sip_paid"
	SIPFailed     = "sip_failed"
	SIPRegistered = "sip_registered"
	SIPUpcoming   = "sip_upcoming"
	SIPStopped    = "sip_stopped"

	DividendPaid     = "dividend_paid"     // a registrar's or company's payment advice, or a credit alert naming a dividend
	DividendDeclared = "dividend_declared" // announced: record date and rupees per share

	IPOApplied     = "ipo_applied"
	IPOAllotted    = "ipo_allotted"
	IPONotAllotted = "ipo_not_allotted"
	IPOReleased    = "ipo_released"
	IPODebited     = "ipo_debited"
)

// Notice is what one message says about an investment.
type Notice struct {
	Kind string
	// Name: the scheme (SIP) or the company (dividend, IPO), as the message names it; "" when it
	// names none (a SIP SMS that gives only the folio).
	Name       string
	FolioRef   string // last 4 of the folio
	AccountRef string // last 4 of the bank account
	Paise      int64  // SIP instalment, dividend net (or gross when no net is given), IPO amount blocked/debited/allotted
	GrossPaise int64
	TDSPaise   int64
	PerShare   string // dividend rupees per share, as printed ("13.70")
	Shares     int    // IPO shares allotted
	Date       *time.Time
	RecordDate *time.Time
	DayOfMonth int    // SIP date ("7th of every month")
	Reason     string // why a SIP instalment failed
}

var (
	sipRe = regexp.MustCompile(`(?i)\bsip\b|systematic investment`)
	// A SIP message must come from investment wording, not a bank's "SIP" product name alone.
	sipPaidRe    = regexp.MustCompile(`(?i)(?:has|have) been (?:processed|executed|successful)|processed successfully|successfully processed|units? (?:have been |were |are )?allot|allotted units|was successful|purchase (?:confirmation|confirmed)|been invested`)
	sipFailRe    = regexp.MustCompile(`(?i)(?:could not|couldn't|cannot|can ?not) be (?:processed|executed)|\bfailed\b|\bunsuccessful\b|\brejected\b|\bbounced?\b|not (?:been )?processed|insufficient (?:funds|balance)|dishono(?:u)?red|returned unpaid`)
	sipRegRe     = regexp.MustCompile(`(?i)registration[^.]{0,140}(?:successful|confirmed|accepted|complete)|(?:has|have) been registered|successfully registered|registered successfully`)
	sipStopRe    = regexp.MustCompile(`(?i)\b(?:cancell?ed|ceased|stopped|terminated|discontinued)\b|cancell?ation[^.]{0,40}(?:processed|successful|confirmed)`)
	sipUpRe      = regexp.MustCompile(`(?i)will be (?:debited|presented|processed|deducted)|is due on|next (?:sip|instal?ment)`)
	everyMonthRe = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)?\s+(?:of\s+)?(?:every|each)\s+month|sip date\s*:?\s*(\d{1,2})\b|monthly on (?:the )?(\d{1,2})(?:st|nd|rd|th)?\b`)

	divRe      = regexp.MustCompile(`(?i)\bdividends?\b|\bdiv\b|\bfinal div|\binterim div|\bint div`)
	divDeclRe  = regexp.MustCompile(`(?i)record date|declared|recommended|announced|entitlement`)
	perShareRe = regexp.MustCompile(`(?i)(?:₹|rs\.?|inr)\s*([0-9]+(?:\.[0-9]{1,4})?)\s*(?:/-)?\s*(?:per|/)\s*(?:equity\s+)?share|([0-9]+(?:\.[0-9]{1,4})?)\s*(?:₹|rs\.?|inr)?\s*per (?:equity )?share`)
	divPaidRe  = regexp.MustCompile(`(?i)credited|has been paid|have been paid|been (?:transferred|remitted|disbursed)|payment (?:advice|intimation)|paid (?:to|into) your|net (?:dividend )?amount|dividend (?:of|amount)`)
	grossRe    = regexp.MustCompile(`(?i)gross (?:dividend|amount)(?: \(rs\.?\))?\s*[:\-]?\s*(?:₹|rs\.?|inr)?\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	tdsRe      = regexp.MustCompile(`(?i)\btds\b(?: deducted| amount)?(?: \(rs\.?\))?\s*[:\-]?\s*(?:of\s+)?(?:₹|rs\.?|inr)?\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	netRe      = regexp.MustCompile(`(?i)net (?:dividend |amount |payable |paid )*(?:\(rs\.?\) ?)?(?:credited |paid )?\s*[:\-]?\s*(?:of\s+)?(?:₹|rs\.?|inr)?\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)

	ipoRe        = regexp.MustCompile(`(?i)\bipo\b|\basba\b|initial public offer|public issue|\bissue\b[^.]{0,30}\bbid`)
	ipoNotRe     = regexp.MustCompile(`(?i)not (?:been )?allotted|no allotment|non[- ]?allotment|unallotted|not successful in (?:the )?allotment|did not get (?:any )?(?:shares|allotment)|allotment[^.]{0,20}: ?nil|\bnil allotment`)
	ipoAllotRe   = regexp.MustCompile(`(?i)(?:allotted|allocated)\s+(\d[\d,]*)\s+(?:equity\s+)?(?:shares|units|securities)|(\d[\d,]*)\s+(?:equity\s+)?(?:shares|securities)\s+(?:have been |were |are )?(?:allotted|credited)|shares allotted\s*[:\-]?\s*(\d[\d,]*)`)
	ipoReleaseRe = regexp.MustCompile(`(?i)unblock|released|mandate[^.]{0,30}(?:revoked|cancell?ed|expired)|block[^.]{0,20}(?:removed|lifted|revoked)|funds? (?:have been |has been )?released`)
	ipoDebitRe   = regexp.MustCompile(`(?i)debited|deducted|block[^.]{0,20}(?:executed|debited)|amount paid for allot`)
	ipoBlockRe   = regexp.MustCompile(`(?i)\bblock(?:ed)?\b|mandate.{0,80}?(?:created|accepted|approved|successful|received)|\bbid\b.{0,80}?(?:placed|submitted|received|successful)|application.{0,80}?(?:placed|submitted|received|successful|accepted)|applied`)
	// Names: capitalised words (case matters here), "Ltd"/"Limited" kept.
	nameRun        = `[A-Z][A-Za-z0-9&.'’]*(?:[ \t]+(?:&[ \t]+)?[A-Z0-9][A-Za-z0-9&.'’]*)*`
	ipoOfRe        = regexp.MustCompile(`(?:IPO|Ipo|ipo|[Ii]ssue|[Oo]ffer) of[ \t]+(?:(?:M/s\.?|the)[ \t]+)?(` + nameRun + `)`)
	ipoNamedRe     = regexp.MustCompile(`(` + nameRun + `)[ \t]*[-–]?[ \t]*(?:IPO|Ipo)\b`)
	labelCompanyRe = regexp.MustCompile(`(?i)(?:company|issuer)(?: name)?[ \t]*[:\-][ \t]*([^\n,;]+)`)
	capsLtdRe      = regexp.MustCompile(`\b([A-Z][A-Z0-9&.']*(?:[ \t]+[A-Z0-9&.']+)*?[ \t]+(?:LTD|LIMITED))\b`)
	titleLtdRe     = regexp.MustCompile(`\b(` + nameRun + `[ \t]+(?:Ltd|Limited))\b`)
	fromCompanyRe  = regexp.MustCompile(`(?:from|by)[ \t]+(` + nameRun + `)`)
	schemeRe       = regexp.MustCompile(`(?i)\bin\s+(?:the\s+)?(?:scheme\s+)?([A-Z][A-Za-z0-9&.'()+ -]{3,120}?)\s*(?:\(\s*folio|,|\bfolio\b|\bfor\b|\bhas\b|\bhave\b|\bis\b|\bwas\b|\bon\b|\bcould\b|\bwill\b|\bvia\b|\bunder\b|\bat\b|\.\s|\.$|$)`)
	schemeLabelRe  = regexp.MustCompile(`(?i)scheme(?: name)?\s*:\s*([A-Z][A-Za-z0-9&.'()+ -]{3,120}?)\s*(?:\n|,|\bfolio\b|$)`)
	fundWordRe     = regexp.MustCompile(`(?i)\bfund\b|\bplan\b|\bgrowth\b|\betf\b|\bfof\b|\bidcw\b|\bindex\b|\bscheme\b`)
	folioRe        = regexp.MustCompile(`(?i)\bfolio\s*(?:no\.?|number|#)?\s*[:.\-]?\s*(?:xx|\*+)?[a-z]{0,3}\d*?(\d{4})(?:\s*/\s*\d+)?\b`)
	acctRe         = regexp.MustCompile(`(?i)\b(?:a/c|ac|acct|account|bank a/c|bank account)\.?\s*(?:no\.?|number)?\s*(?:ending(?: with| in)?\s*)?[:\-]?\s*(?:xx+|\*+|x+)?(\d{4})\b`)
	rupeeRe        = regexp.MustCompile(`(?i)(?:₹|rs\.?|inr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	amountLabelRe  = regexp.MustCompile(`(?i)(?:sip|instal?ment|purchase|investment|amount|blocked|block|mandate|bid|application|dividend|debit(?:ed)?)\s*(?:amount)?\s*(?:of|:|-|for)?\s*(?:₹|rs\.?|inr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	reasonRe       = regexp.MustCompile(`(?i)(insufficient (?:funds|balance)|mandate (?:not registered|expired|rejected|cancell?ed)|account (?:closed|frozen|dormant)|technical reasons?|bank rejection)`)
	recordDateRe   = regexp.MustCompile(`(?i)record date\s*(?:is|of|:|-)?\s*(?:the\s+)?`)
	payDateLabelRe = regexp.MustCompile(`(?i)(?:payment date|date of payment|paid on|credited on|payable on|pay(?:ment)? (?:on or )?(?:before|by)|credit date|allotment date|date of allotment|basis of allotment on|processed on|executed on|on|dated|date)\s*(?:is|:|-)?\s*(?:the\s+)?`)
	marketingRe    = regexp.MustCompile(`(?i)\bstart (?:a|your) sip\b|\binvest now\b|\bapply now\b|\bupcoming ipo\b|\bopens? (?:on|today|tomorrow)\b|\bsubscribe now\b|\bnfo\b|\bnew fund offer\b|\bclick here to (?:invest|apply)\b`)
)

func paise(s string) int64 {
	p, err := money.ParsePaise(s)
	if err != nil || p <= 0 {
		return 0
	}
	return p
}

// firstRupees is the amount a label names, else the first rupee amount in the text.
func firstRupees(text string) int64 {
	if m := amountLabelRe.FindStringSubmatch(text); m != nil {
		if p := paise(m[1]); p > 0 {
			return p
		}
	}
	if m := rupeeRe.FindStringSubmatch(text); m != nil {
		return paise(m[1])
	}
	return 0
}

// dateAfter reads the first date that follows a match of label in text.
func dateAfter(label *regexp.Regexp, text string) *time.Time {
	for _, loc := range label.FindAllStringIndex(text, -1) {
		if t, ok := found.ParseDate(text[loc[1]:]); ok {
			return &t
		}
	}
	return nil
}

// anyDate is the first date anywhere in text.
func anyDate(text string) *time.Time {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c >= '0' && c <= '9') && (i == 0 || !isAlnum(text[i-1])) {
			if t, ok := found.ParseDate(text[i:]); ok {
				return &t
			}
		}
	}
	return nil
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func clean(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, " -–,.:;")
}

// scheme is the fund the text names: a "Scheme:" label, else "in <name>" ending in fund words.
func scheme(text string) string {
	if m := schemeLabelRe.FindStringSubmatch(text); m != nil {
		return clean(m[1])
	}
	for _, m := range schemeRe.FindAllStringSubmatch(text, -1) {
		s := clean(m[1])
		if fundWordRe.MatchString(s) && !strings.HasPrefix(strings.ToLower(s), "your ") {
			return s
		}
	}
	return ""
}

// nameNoise: words a bank or registrar puts before a name ("ACH CR ITC LIMITED").
var nameNoise = map[string]bool{"ach": true, "nach": true, "cr": true, "dr": true, "neft": true, "ecs": true, "by": true,
	"credit": true, "credited": true, "upi": true, "imps": true, "rtgs": true, "div": true, "final": true, "interim": true,
	"your": true, "dear": true, "the": true, "asba": true, "ipo": true, "m/s": true, "m/s.": true, "mandate": true,
	"allotment": true, "status": true, "investor": true, "dividend": true, "rs": true, "inr": true}

// tidyName drops noise words in front of a name and reports whether a name is left.
func tidyName(s string) string {
	f := strings.Fields(clean(s))
	for len(f) > 0 && nameNoise[strings.ToLower(f[0])] {
		f = f[1:]
	}
	for len(f) > 0 && nameNoise[strings.ToLower(f[len(f)-1])] {
		f = f[:len(f)-1]
	}
	out := strings.Join(f, " ")
	if len(Key(out)) < 2 {
		return ""
	}
	return out
}

// Company names in an IPO or dividend message.
func ipoCompany(text string) string {
	for _, re := range []*regexp.Regexp{ipoOfRe, ipoNamedRe} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if c := tidyName(m[1]); c != "" {
				return c
			}
		}
	}
	return ""
}

func divCompany(text string) string {
	for _, re := range []*regexp.Regexp{labelCompanyRe, capsLtdRe, titleLtdRe, fromCompanyRe} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if c := tidyName(m[1]); c != "" {
				return c
			}
		}
	}
	return ""
}

// Key normalises a company or scheme name for matching: lowercase words without "limited" and the like.
func Key(name string) string {
	s := strings.ToLower(name)
	s = regexp.MustCompile(`[^a-z0-9 ]+`).ReplaceAllString(s, " ")
	var out []string
	for _, w := range strings.Fields(s) {
		switch w {
		case "ltd", "limited", "pvt", "private", "the", "co", "company", "corp", "corporation", "inc", "ipo", "div", "dividend",
			"final", "interim", "direct", "regular", "plan", "growth", "option", "fund", "mf", "scheme", "of", "and", "india":
			continue
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

func intOf(s string) int {
	n, _ := strconv.Atoi(strings.ReplaceAll(s, ",", ""))
	return n
}

// Read says what an SMS, notification or email tells about the member's investments. Marketing
// ("start a SIP", "upcoming IPO") is never a notice.
func Read(from, text string, sent time.Time) (Notice, bool) {
	if marketingRe.MatchString(text) {
		return Notice{}, false
	}
	switch {
	case ipoRe.MatchString(text):
		return readIPO(text)
	case sipRe.MatchString(text):
		return readSIP(text, sent)
	case divRe.MatchString(text):
		return readDividend(text)
	}
	return Notice{}, false
}

func ref(re *regexp.Regexp, text string) string {
	if m := re.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

func readSIP(text string, sent time.Time) (Notice, bool) {
	n := Notice{Name: scheme(text), FolioRef: ref(folioRe, text), AccountRef: ref(acctRe, text), Paise: firstRupees(text)}
	if m := everyMonthRe.FindStringSubmatch(text); m != nil {
		for _, g := range m[1:] {
			if d := intOf(g); d >= 1 && d <= 31 {
				n.DayOfMonth = d
				break
			}
		}
	}
	switch {
	case sipStopRe.MatchString(text) && !sipFailRe.MatchString(text):
		n.Kind = SIPStopped
		n.Date = anyDate(text)
	case sipFailRe.MatchString(text):
		n.Kind = SIPFailed
		n.Date = dateAfter(payDateLabelRe, text)
		if n.Date == nil {
			n.Date = anyDate(text)
		}
		if m := reasonRe.FindStringSubmatch(text); m != nil {
			n.Reason = strings.ToLower(m[1])
		}
	case sipRegRe.MatchString(text):
		n.Kind = SIPRegistered
		n.Date = dateAfter(regexp.MustCompile(`(?i)(?:first|1st|start(?:ing)?|from|commenc\w*)\s*(?:instal?ment|sip|date)?\s*(?:date|on|from)?\s*[:\-]?\s*`), text)
	case sipPaidRe.MatchString(text):
		n.Kind = SIPPaid
		n.Date = dateAfter(payDateLabelRe, text)
		if n.Date == nil {
			n.Date = anyDate(text)
		}
	case sipUpRe.MatchString(text):
		n.Kind = SIPUpcoming
		n.Date = dateAfter(payDateLabelRe, text)
		if n.Date == nil {
			n.Date = anyDate(text)
		}
		if n.Date == nil {
			return Notice{}, false
		}
	default:
		return Notice{}, false
	}
	if n.Date == nil && (n.Kind == SIPPaid || n.Kind == SIPFailed) {
		d := sent
		n.Date = &d
	}
	if n.Date != nil && n.DayOfMonth == 0 && n.Kind != SIPStopped {
		n.DayOfMonth = n.Date.Day()
	}
	// A SIP message names a scheme or a folio, and (except a stop) an amount.
	if n.Name == "" && n.FolioRef == "" {
		return Notice{}, false
	}
	if n.Paise == 0 && n.Kind != SIPStopped && n.Kind != SIPFailed {
		return Notice{}, false
	}
	return n, true
}

func readDividend(text string) (Notice, bool) {
	n := Notice{Name: divCompany(text), AccountRef: ref(acctRe, text)}
	if m := perShareRe.FindStringSubmatch(text); m != nil {
		n.PerShare = m[1]
		if n.PerShare == "" {
			n.PerShare = m[2]
		}
	}
	if m := grossRe.FindStringSubmatch(text); m != nil {
		n.GrossPaise = paise(m[1])
	}
	if m := tdsRe.FindStringSubmatch(text); m != nil {
		n.TDSPaise = paise(m[1])
	}
	if m := netRe.FindStringSubmatch(text); m != nil {
		n.Paise = paise(m[1])
	}
	if n.Name == "" {
		return Notice{}, false
	}
	if divDeclRe.MatchString(text) && n.PerShare != "" && !regexp.MustCompile(`(?i)credited|has been paid|been (?:transferred|remitted)`).MatchString(text) {
		n.Kind = DividendDeclared
		n.RecordDate = dateAfter(recordDateRe, text)
		n.Date = dateAfter(regexp.MustCompile(`(?i)(?:payment date|date of payment|paid on or (?:before|after)|payable on|paid on|credited on or (?:before|after)|will be (?:paid|credited)(?: on(?: or (?:before|after))?)?)\s*(?:is|:|-)?\s*`), text)
		if n.RecordDate == nil {
			return Notice{}, false
		}
		return n, true
	}
	if !divPaidRe.MatchString(text) {
		return Notice{}, false
	}
	n.Kind = DividendPaid
	if n.Paise == 0 {
		if n.GrossPaise > 0 && n.TDSPaise >= 0 {
			n.Paise = n.GrossPaise - n.TDSPaise
		} else {
			n.Paise = firstRupees(text)
		}
	}
	if n.GrossPaise == 0 && n.Paise > 0 {
		n.GrossPaise = n.Paise + n.TDSPaise
	}
	if n.Paise <= 0 {
		return Notice{}, false
	}
	n.Date = dateAfter(payDateLabelRe, text)
	if n.Date == nil {
		n.Date = anyDate(text)
	}
	return n, true
}

func readIPO(text string) (Notice, bool) {
	n := Notice{Name: ipoCompany(text), AccountRef: ref(acctRe, text)}
	if n.Name == "" {
		return Notice{}, false
	}
	n.Date = dateAfter(payDateLabelRe, text)
	if n.Date == nil {
		n.Date = anyDate(text)
	}
	switch {
	case ipoNotRe.MatchString(text):
		n.Kind = IPONotAllotted
	case ipoAllotRe.MatchString(text):
		n.Kind = IPOAllotted
		m := ipoAllotRe.FindStringSubmatch(text)
		for _, g := range m[1:] {
			if g != "" {
				n.Shares = intOf(g)
				break
			}
		}
		n.Paise = firstRupees(text)
	case ipoReleaseRe.MatchString(text):
		n.Kind = IPOReleased
		n.Paise = firstRupees(text)
	case ipoDebitRe.MatchString(text) && !ipoBlockRe.MatchString(regexp.MustCompile(`(?i)debited`).ReplaceAllString(text, "")):
		n.Kind = IPODebited
		n.Paise = firstRupees(text)
		if n.Paise == 0 {
			return Notice{}, false
		}
	case ipoBlockRe.MatchString(text):
		n.Kind = IPOApplied
		n.Paise = firstRupees(text)
	default:
		return Notice{}, false
	}
	return n, true
}
