// Package ais reads a member's Annual Information Statement (the tax department's record of what
// banks, companies, brokers and employers reported about them for a financial year) and checks it
// against the household's books, so the return matches what the department already knows (N3).
//
// The AIS PDF (password: PAN in lower case followed by the date of birth as DDMMYYYY) comes by email
// or upload. Its summary tables are read in code: each line has an information code (TDS-194,
// SFT-015, ...), a description, who reported it (name and TAN or PAN), a count and an amount. The
// layout here was written from the department's published description and synthetic samples; it
// has not been checked on a real AIS yet, so unread lines are reported, never guessed.
//
// The AIS never writes the ledger. A difference becomes an ais_mismatch card; the member says which
// side is right, and that answer travels to the filing pack.
package ais

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/kairavsheth/money-agent/backend/money"
)

var ErrNotAIS = errors.New("not an annual information statement")

// Categories the books are checked against; anything else is listed only.
const (
	Dividend        = "dividend"
	InterestSavings = "interest_savings"
	InterestDeposit = "interest_deposit"
	InterestOther   = "interest_other"
	SecuritiesSale  = "securities_sale"
	SecuritiesBuy   = "securities_purchase"
	FundPurchase    = "fund_purchase"
	Salary          = "salary"
	Rent            = "rent"
	Other           = "other"
)

// Line is one reported item.
type Line struct {
	Code        string `json:"code"`
	Category    string `json:"category"`
	Description string `json:"description"`
	Source      string `json:"source"`
	SourceID    string `json:"source_id,omitempty"` // TAN or PAN
	Count       int    `json:"count"`
	AmountPaise int64  `json:"amount_paise"`
	TDSPaise    int64  `json:"tds_paise,omitempty"`
}

type Statement struct {
	FY       string // "2025-26"
	PAN      string // as printed (may be masked)
	Lines    []Line
	Warnings []string
}

var (
	aisTitleRe = regexp.MustCompile(`(?i)annual information statement|\bAIS\b`)
	fyRe       = regexp.MustCompile(`(?i)financial year\s*[:\-]?\s*(\d{4})\s*-\s*(\d{2,4})`)
	ayRe       = regexp.MustCompile(`(?i)assessment year\s*[:\-]?\s*(\d{4})\s*-\s*(\d{2,4})`)
	panRe      = regexp.MustCompile(`(?i)\bPAN\b\s*[:\-]?\s*([A-Z*X]{5}[0-9*X]{4}[A-Z*X])\b`)
	codeRe     = regexp.MustCompile(`^(?:TDS|TCS|SFT|EMP|BKS|DIV|INT|RNT)-[0-9A-Z]+(?:\s*\([A-Z]{1,4}\))?$`)
	// "1  SFT-015  Dividend income  INFOSYS LIMITED (AAACI1234C)  2  1,370.00  [137.00]"
	lineRe   = regexp.MustCompile(`^\s*\d{1,3}[.)]?\s+((?:TDS|TCS|SFT|EMP|BKS|DIV|INT|RNT)-[0-9A-Z]+(?:\s*\([A-Z]{1,4}\))?)\s+(.+?)\s+(\d{1,5})\s+([0-9][0-9,]*(?:\.\d{1,2})?)(?:\s+([0-9][0-9,]*(?:\.\d{1,2})?))?\s*$`)
	sourceRe = regexp.MustCompile(`^(.*?)\s*([A-Z0-9][A-Za-z0-9&.,'/ -]*?)\s*\(\s*([A-Z]{4}\d{5}[A-Z]|[A-Z]{5}\d{4}[A-Z])\s*\)$`)
	// A wrapped description: an information line whose numbers sit on the next line.
	partRe = regexp.MustCompile(`(?i)^\s*part\s+[a-z]\d?\b`)
)

// Category maps an information code (and its description) to what it is checked against.
func Category(code, desc string) string {
	c := strings.ToUpper(strings.ReplaceAll(code, " ", ""))
	d := strings.ToLower(desc)
	switch {
	case c == "TDS-192" || strings.HasPrefix(c, "EMP-") || strings.Contains(d, "salary"):
		return Salary
	case c == "TDS-194" || c == "TDS-194K" || strings.HasPrefix(c, "SFT-015") || strings.Contains(d, "dividend"):
		return Dividend
	case strings.HasPrefix(c, "SFT-016(IN)") || strings.Contains(d, "savings"):
		return InterestSavings
	case strings.HasPrefix(c, "SFT-016(ID)") || c == "TDS-194A" || strings.Contains(d, "deposit"):
		return InterestDeposit
	case strings.HasPrefix(c, "SFT-016") || strings.Contains(d, "interest"):
		return InterestOther
	case strings.HasPrefix(c, "SFT-017") || strings.Contains(d, "sale of securities") || strings.Contains(d, "sale of units"):
		return SecuritiesSale
	case strings.HasPrefix(c, "SFT-018") || strings.Contains(d, "purchase of securities"):
		return SecuritiesBuy
	case strings.HasPrefix(c, "SFT-005") || strings.Contains(d, "purchase of mutual fund") || strings.Contains(d, "units of mutual fund"):
		return FundPurchase
	case c == "TDS-194I" || c == "TDS-194IB" || strings.Contains(d, "rent"):
		return Rent
	}
	return Other
}

func paise(s string) int64 {
	p, err := money.ParsePaise(s)
	if err != nil {
		return 0
	}
	return p
}

func fyFrom(a, b string, assessment bool) string {
	y, _ := strconv.Atoi(a)
	if assessment {
		y--
	}
	return strconv.Itoa(y) + "-" + strconv.Itoa((y+1)%100 + 100)[1:]
}

// Parse reads the text of an AIS (the PDF's text layer, or docling's).
func Parse(text []byte) (*Statement, error) {
	s := string(text)
	if !aisTitleRe.MatchString(s) {
		return nil, ErrNotAIS
	}
	st := &Statement{}
	if m := fyRe.FindStringSubmatch(s); m != nil {
		st.FY = fyFrom(m[1], m[2], false)
	} else if m := ayRe.FindStringSubmatch(s); m != nil {
		st.FY = fyFrom(m[1], m[2], true)
	}
	if m := panRe.FindStringSubmatch(s); m != nil {
		st.PAN = strings.ToUpper(m[1])
	}
	var pending string // a line that wrapped before its numbers
	for _, raw := range strings.Split(s, "\n") {
		l := strings.Join(strings.Fields(strings.ReplaceAll(raw, "|", " ")), " ")
		if l == "" || partRe.MatchString(l) {
			pending = ""
			continue
		}
		if pending != "" {
			l = pending + " " + l
		}
		m := lineRe.FindStringSubmatch(l)
		if m == nil {
			// "3 SFT-016(IN) Interest from savings bank SYNTHETIC BANK" then "LIMITED (AAACS1234D) 4 2,150"
			f := strings.Fields(l)
			if len(f) >= 2 && regexp.MustCompile(`^\d{1,3}[.)]?$`).MatchString(f[0]) && codeRe.MatchString(f[1]) && len(pending) < 400 {
				pending = l
			} else {
				pending = ""
			}
			continue
		}
		pending = ""
		ln := Line{Code: strings.ReplaceAll(m[1], " ", ""), AmountPaise: paise(m[4])}
		ln.Count, _ = strconv.Atoi(m[3])
		if m[5] != "" {
			ln.TDSPaise = paise(m[5])
		}
		mid := m[2]
		if sm := sourceRe.FindStringSubmatch(mid); sm != nil {
			ln.Description, ln.Source, ln.SourceID = strings.TrimSpace(sm[1]), strings.TrimSpace(sm[2]), sm[3]
			// The description is the code's own words; whatever follows them names the source.
			if d, src, ok := splitDescription(strings.TrimSpace(ln.Description + " " + ln.Source)); ok {
				ln.Description, ln.Source = d, src
			}
		} else {
			ln.Description = mid
		}
		ln.Category = Category(ln.Code, ln.Description)
		if ln.AmountPaise <= 0 {
			st.Warnings = append(st.Warnings, "unreadable amount: "+l)
			continue
		}
		st.Lines = append(st.Lines, ln)
	}
	if len(st.Lines) == 0 {
		return nil, errors.New("no information lines found in the AIS")
	}
	if st.FY == "" {
		return nil, errors.New("the AIS doesn't say which financial year it is for")
	}
	return st, nil
}

// descriptions the department prints for each code, so the reporter's name can be told apart.
var descriptions = []string{
	"Interest other than 'Interest on securities'", "Interest other than Interest on securities", "Interest from savings bank",
	"Interest from deposit", "Interest from others", "Interest income", "Dividend income", "Dividend received", "Dividend",
	"Income in respect of units of mutual fund", "Income in respect of units", "Salary received (Section 192)", "Salary received",
	"Salary", "Sale of securities and units of mutual fund", "Sale of securities", "Purchase of securities and units of mutual funds",
	"Purchase of securities", "Purchase of mutual funds", "Rent on land or building", "Rent received", "Rent",
}

func splitDescription(s string) (desc, source string, ok bool) {
	low := strings.ToLower(s)
	for _, d := range descriptions {
		dl := strings.ToLower(d)
		if strings.HasPrefix(low, dl) {
			rest := strings.TrimSpace(s[len(d):])
			// Drop a bracketed section reference that belongs to the description ("(Section 194)").
			if strings.HasPrefix(rest, "(") {
				if i := strings.Index(rest, ")"); i > 0 && strings.Contains(strings.ToLower(rest[:i]), "section") {
					d += " " + rest[:i+1]
					rest = strings.TrimSpace(rest[i+1:])
				}
			}
			if rest != "" {
				return d, rest, true
			}
		}
	}
	return "", "", false
}
