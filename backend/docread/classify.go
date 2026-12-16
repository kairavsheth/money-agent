package docread

import (
	"encoding/json"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"
)

// Input is what is known of one emailed file.
type Input struct {
	From     string // the email's From header
	Subject  string // redacted
	FileName string
	Text     string    // the PDF's text layer (pdftotext -layout), redacted for the group's reader
	Mailed   time.Time // when the email was sent; zero when unknown
}

// rule names a kind when its pattern matches the subject and file name (and, for some, the sender).
type rule struct {
	kind    string
	words   *regexp.Regexp
	senders []string // nil: any sender
}

func r(kind, pattern string, senders ...string) rule {
	return rule{kind, regexp.MustCompile(`(?i)` + pattern), senders}
}

// MarketSenders are exchanges, brokers, depositories and registrars.
var MarketSenders = []string{"nse.co.in", "nseindia.com", "bseindia.in", "bseindia.com", "zerodha.net", "zerodha.com",
	"groww.in", "upstox.com", "angelone.in", "icicidirect.com", "hdfcsec.com", "kotaksecurities.com", "njindiaonline.in",
	"njindiaonline.com", "njwealth.in", "njcare.co.in", "njmutualfund.com", "camsonline.com", "kfintech.com", "karvy.com",
	"mufg.com", "linkintime.co.in", "bigshareonline.com", "cdslindia.com", "cdslstatement.com", "nsdl.co.in", "nsdl.com",
	"mfcentral.com"}

var exchanges = []string{"nse.co.in", "nseindia.com", "bseindia.in", "bseindia.com"}

// rules, most specific first. Bank and card statements, contract notes and CAS never reach them:
// their importers run first.
var rules = []rule{
	// The securities market's reports.
	r(Trades, `trades? executed|trade[_ -]?details|details of your (?:nse|bse) trade|trade confirmation`, exchanges...),
	r(BalanceReport, `funds?\s*/\s*securities\s+balance`, exchanges...),
	r(IPOAllotment, `public issue.{0,20}allotment|ipo[_ -]allotment`),
	r(Margin, `margin statement|margin[_ -]statements?|\bGMG_`, MarketSenders...),
	r(BrokerLedger, `statement of accounts? of funds|capital market soa|settlement of account|retention|quarterly settlement|daily settlement|`+
		`\bLDWK_|\bRL_\d|\bCFL_|-funds\.pdf|weekly-account-statement|quarterly-account-statement`, MarketSenders...),
	r(Holdings, `holding|statement of account of securities|\bROS_|securities[ ._-]statement|-securities\.pdf|transaction confirmation statement|`+
		`global transaction statement|demat account|demat transaction|\btchs_|\bHS_CDSL|\bAS_CDSL|\bSOA_\d|valuation|-sot\.pdf`, MarketSenders...),
	// Tax papers before dividends: a TDS certificate for a dividend names both.
	r(TDSCert, `form\s*16\s*a|tds certificate|tax certificate|tax deduction at source`),
	r(Dividend, `dividend`),
	r(TaxNotice, `intimation u/?s|143\s*\(1\)|e-?verification of income tax|income tax return|\bitr[ -]?v\b|acknowledg(?:e)?ment.{0,20}itr`),
	r(Corporate, `chairman|annual general meeting|\bagm\b|annual report|e-?voting|postal ballot|notice of (?:the )?meeting`),
	// Insurance.
	r(Claim, `\bclaim\b`),
	r(Receipt, `premium.{0,20}receipt|receipt.{0,20}premium|renewal premium`),
	r(Policy, `polic(?:y|ies).{0,40}(?:generated|issued|schedule|matur|renew|document|bond|certificate)|matur(?:ed|ity).{0,30}polic|policy[_ ]schedule`),
	r(FDAdvice, `fixed deposit.{0,20}advice|\bfd advice|deposit (?:renewal|opening) advice`),
	// Purchases.
	r(Ticket, `boarding pass|e-?ticket|flight booking|booking (?:is )?(?:confirm|successful)|itinerary|\bpnr\b`),
	r(UtilityBill, `(?:electricity|gas|water|broadband|mobile|postpaid|telephone|consumption)\b.{0,20}\bbill|outstanding payment|payment reminder|bill (?:for|of) (?:the )?month`),
	r(Invoice, `invoice|bill of supply|\bbill no\b|purchase bill`),
	r(Receipt, `receipt|payment advice|account to account|\bFT\d{6,}`),
}

// textRules read the first page when the subject and file name settle nothing.
var textRules = []rule{
	r(Invoice, `tax\s+invoice|invoice\s+(?:no|number|date)|bill\s+of\s+supply|\bgstin\b[^\n]{0,80}\n(?:[^\n]*\n){0,30}[^\n]*(?:grand\s+total|invoice\s+total|total\s+amount)`),
	r(Receipt, `payment\s+receipt|receipt\s+(?:no|number)|received\s+with\s+thanks|amount\s+received`),
	r(Ticket, `boarding\s+pass|e-?ticket|\bpnr\b`),
	r(Policy, `policy\s+(?:no|number)[^\n]{0,80}\n(?:[^\n]*\n){0,40}[^\n]*(?:period\s+of\s+insurance|policy\s+period|sum\s+insured|date\s+of\s+maturity)`),
}

// FromAny reports whether the sender's address is at one of the domains (or a subdomain).
func FromAny(from string, domains []string) bool {
	from = strings.ToLower(from)
	if a, err := mail.ParseAddress(from); err == nil {
		from = a.Address
	}
	from = strings.TrimSuffix(strings.TrimSpace(from), ">")
	for _, d := range domains {
		if strings.HasSuffix(from, "@"+d) || strings.HasSuffix(from, "."+d) {
			return true
		}
	}
	return false
}

// ClassifyRules names a document from its sender, subject and file name, then its first page. ok is
// false when the rules can't tell (a model or the backfill processor decides).
func ClassifyRules(in Input) (string, bool) {
	words := in.Subject + " " + in.FileName
	for _, x := range rules {
		if x.senders != nil && !FromAny(in.From, x.senders) {
			continue
		}
		if x.words.MatchString(words) {
			return x.kind, true
		}
	}
	page := FirstPage(in.Text, 6000)
	for _, x := range textRules {
		if x.words.MatchString(page) {
			return x.kind, true
		}
	}
	return "", false
}

// ClassifyInstructions are the pdf_classify task's instructions (and the backfill processor's).
const ClassifyInstructions = `You name the kind of one PDF that an institution emailed to a household in India, from the ` +
	`email's sender and subject, the file name and the redacted text of the PDF's first page. Account and card ` +
	`numbers are masked. Kinds: invoice (a tax invoice or bill for something bought), receipt (a payment receipt, ` +
	`premium receipt or fund transfer advice), ticket (a flight, train, bus or event booking or boarding pass), ` +
	`utility_bill (electricity, gas, water, phone or internet bill, or a reminder to pay one), policy (an insurance ` +
	`policy schedule, renewal or maturity letter), fd_advice (a fixed deposit advice), dividend (a dividend payment ` +
	`intimation), tds_certificate (Form 16A or another TDS or tax certificate), tax_notice (an income tax ` +
	`intimation, return acknowledgement or other tax department letter), trades (an exchange's confirmation of ` +
	`trades executed), balance_report (an exchange's report of the funds and securities a broker holds for the ` +
	`client), broker_ledger (a broker's statement of the client's funds: ledger, statement of account, settlement or ` +
	`retention statement), holdings (a holding, demat transaction or securities statement), margin (a margin ` +
	`statement), ipo_allotment, claim (an insurance claim letter), corporate (a company's AGM, annual report or ` +
	`notice to shareholders), other. A bank or credit card statement is other. confidence is your probability, ` +
	`from 0 to 1, that the kind is right.`

// ClassifySchema is the pdf_classify output.
var ClassifySchema = json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["kind", "confidence"],
  "properties": {
    "kind":       {"type": "string", "enum": %s},
    "confidence": {"type": "number", "minimum": 0, "maximum": 1}
  }
}`, mustJSON(All)))

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ClassifyText is what the classifier sees of a file.
func ClassifyText(in Input) string {
	return fmt.Sprintf("From: %s\nSubject: %s\nFile: %s\n\nFirst page:\n%s", oneLine(in.From), oneLine(in.Subject),
		oneLine(in.FileName), FirstPage(in.Text, 3500))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// ParseClassify reads a pdf_classify answer.
func ParseClassify(raw json.RawMessage) (string, float64, error) {
	var o struct {
		Kind       string  `json:"kind"`
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return "", 0, err
	}
	if !Valid(o.Kind) {
		return "", 0, fmt.Errorf("unknown kind %q", o.Kind)
	}
	return o.Kind, o.Confidence, nil
}
