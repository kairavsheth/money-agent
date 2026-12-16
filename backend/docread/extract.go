package docread

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/money"
)

// The pdf_extract task: one schema per group. Every amount, date and reference is marked x-literal,
// so the router checks it is written in the text; the model copies, code converts and checks sums.

// ErrUnread: the answer says the document isn't what it was taken for, or its sums don't agree.
var ErrUnread = errors.New("docread: the reading doesn't hold together")

// MaxText is how much of a document the reader sees.
func MaxText(group string) int {
	switch group {
	case GroupTrades:
		return 24000
	case GroupFunds:
		return 12000
	}
	return 9000
}

// ReaderText cuts a redacted text layer for the group's reader: a ledger keeps its head and its
// end (the closing balance), the rest their start.
func ReaderText(group, text string) string {
	if group == GroupFunds {
		return HeadTail(text, MaxText(group))
	}
	return clip(text, MaxText(group))
}

// ExtractText is what the reader sees.
func ExtractText(group string, in Input) string {
	head := fmt.Sprintf("From: %s\nSubject: %s\nFile: %s\n", oneLine(in.From), oneLine(in.Subject), oneLine(in.FileName))
	if group == GroupTrades && !in.Mailed.IsZero() {
		head += "Trade date from the email: " + MailedTradeDate(in.Mailed).Format("02/01/2006") + "\n"
	}
	return head + "\n" + ReaderText(group, in.Text)
}

// MailedTradeDate is the trading day an exchange's trade confirmation was mailed for. NSE's
// confirmations print only the trade time; they are mailed the same evening, some after midnight
// IST, so the day is the IST date six hours before the mail.
func MailedTradeDate(mailed time.Time) time.Time {
	t := mailed.In(ist).Add(-6 * time.Hour)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

var ist = time.FixedZone("IST", 5*3600+1800)

const common = `Account and card numbers are masked (XX1234); keep them masked. Copy every value exactly as ` +
	`it is written in the document: amounts as printed (digits, commas and decimals; never computed, converted or ` +
	`rounded), dates as printed with their year (or as YYYY-MM-DD of the same day), references as printed. Use null ` +
	`for anything not printed. confidence is your probability, from 0 to 1, that every field is right.`

// Instructions per group.
var Instructions = map[string]string{
	GroupPurchase: `You read one invoice, receipt or ticket that a household in India received by email, to say what ` +
		`a payment was for. seller is who sold it (the business name as printed); invoice_no the invoice, bill or ` +
		`receipt number; order_ref an order, booking or PNR reference; date the invoice or payment date; total the ` +
		`amount the buyer paid in all (grand total / invoice total / amount paid, after discounts, including tax). ` +
		`items: up to 15 lines bought, each with a short description, the quantity as printed and the line's ` +
		`amount; fees, taxes and discounts are not items. paid: how it was paid, one entry per method printed (card, ` +
		`upi, netbanking, wallet, points, cash, other) with its amount and the card or account's last 4 digits. ` +
		`summary: what was bought in at most 8 plain words (for a ticket: mode and route, "Flight Mumbai to ` +
		`Bengaluru"). ` + common,
	GroupFunds: `You read one statement of a client's funds with a stock broker in India: the broker's ledger, ` +
		`statement of account, settlement or retention statement, or an exchange's report of the funds balance a ` +
		`broker reported for the client. broker is the broker's name; client_code the client code or UCC; as_of ` +
		`the date of the closing balance; closing the closing (or reported) funds balance as printed; side is ` +
		`"credit" when the broker holds that money for the client (Cr, credit, payable to client) and "debit" when ` +
		`the client owes the broker (Dr, debit, minus or brackets). When the document gives several balances (per ` +
		`exchange, per segment), closing is the total ledger balance; if there is no total, null. ` + common,
	GroupTrades: `You read one confirmation from a stock exchange in India of the trades executed for a client. ` +
		`broker is the trading member's name; client_code the client code or UCC printed. trades: every trade ` +
		`listed, in order, each with its trade date, the security's name or symbol as printed, its ISIN if printed, ` +
		`side (buy or sell), the quantity and the price as printed. When the confirmation prints a trade time ` +
		`but no trade date, the date is the "Trade date from the email" line. ` + common,
	GroupPolicy: `You read one insurance policy document, renewal notice, maturity letter or fixed deposit advice ` +
		`that a household in India received. issuer is the insurer or bank; product the plan or policy name; ` +
		`kind is motor, health, life, home, travel, fd or other; reference the policy or deposit number (masked as ` +
		`printed); start and end the period's first and last day (for a deposit, its opening and maturity date); ` +
		`premium the premium paid or due, including tax, as printed (for a deposit, the principal); event is issued, ` +
		`renewal_due, matured or other. ` + common,
	GroupTax: `You read one tax document of a household member in India: a TDS certificate (Form 16A or similar), ` +
		`an income tax intimation, a return acknowledgement or another tax department letter. issuer is who ` +
		`issued it (the deductor or the department); form the form or letter's name; tax_year the financial or ` +
		`assessment year as printed; amount the amount paid or credited (for an intimation: the refund or demand); ` +
		`tax the tax deducted or payable. ` + common,
}

func str(lit string, max int) string {
	return fmt.Sprintf(`{"type": ["string", "null"], "x-literal": %q, "maxLength": %d}`, lit, max)
}

// Schemas per group.
var Schemas = map[string]json.RawMessage{
	GroupPurchase: json.RawMessage(`{
  "type": "object", "additionalProperties": false,
  "required": ["seller", "invoice_no", "order_ref", "date", "total", "items", "paid", "summary", "confidence"],
  "properties": {
    "seller":     ` + str("text", 120) + `,
    "invoice_no": ` + str("text", 60) + `,
    "order_ref":  ` + str("text", 60) + `,
    "date":       ` + str("date", 40) + `,
    "total":      ` + str("amount", 30) + `,
    "items": {"type": "array", "maxItems": 15, "items": {"type": "object", "additionalProperties": false,
      "required": ["description", "quantity", "amount"],
      "properties": {
        "description": {"type": "string", "x-literal": "text", "maxLength": 120},
        "quantity":    ` + str("amount", 20) + `,
        "amount":      ` + str("amount", 30) + `}}},
    "paid": {"type": "array", "maxItems": 6, "items": {"type": "object", "additionalProperties": false,
      "required": ["method", "amount", "last4"],
      "properties": {
        "method": {"type": "string", "enum": ["card", "upi", "netbanking", "wallet", "points", "cash", "other"]},
        "amount": ` + str("amount", 30) + `,
        "last4":  {"type": ["string", "null"], "pattern": "^[0-9]{4}$"}}}},
    "summary":    {"type": ["string", "null"], "maxLength": 80},
    "confidence": {"type": "number", "minimum": 0, "maximum": 1}
  }
}`),
	GroupFunds: json.RawMessage(`{
  "type": "object", "additionalProperties": false,
  "required": ["broker", "client_code", "as_of", "closing", "side", "confidence"],
  "properties": {
    "broker":      ` + str("text", 120) + `,
    "client_code": ` + str("text", 30) + `,
    "as_of":       ` + str("date", 40) + `,
    "closing":     ` + str("amount", 30) + `,
    "side":        {"type": ["string", "null"], "enum": ["credit", "debit", null]},
    "confidence":  {"type": "number", "minimum": 0, "maximum": 1}
  }
}`),
	GroupTrades: json.RawMessage(`{
  "type": "object", "additionalProperties": false,
  "required": ["broker", "client_code", "trades", "confidence"],
  "properties": {
    "broker":      ` + str("text", 120) + `,
    "client_code": ` + str("text", 30) + `,
    "trades": {"type": "array", "maxItems": 200, "items": {"type": "object", "additionalProperties": false,
      "required": ["date", "security", "isin", "side", "quantity", "price"],
      "properties": {
        "date":     {"type": "string", "x-literal": "date", "maxLength": 40},
        "security": {"type": "string", "x-literal": "text", "maxLength": 80},
        "isin":     {"type": ["string", "null"], "pattern": "^IN[A-Z0-9]{10}$"},
        "side":     {"type": "string", "enum": ["buy", "sell"]},
        "quantity": {"type": "string", "x-literal": "amount", "maxLength": 20},
        "price":    ` + str("amount", 20) + `}}},
    "confidence": {"type": "number", "minimum": 0, "maximum": 1}
  }
}`),
	GroupPolicy: json.RawMessage(`{
  "type": "object", "additionalProperties": false,
  "required": ["issuer", "product", "kind", "reference", "start", "end", "premium", "event", "confidence"],
  "properties": {
    "issuer":     ` + str("text", 120) + `,
    "product":    ` + str("text", 120) + `,
    "kind":       {"type": "string", "enum": ["motor", "health", "life", "home", "travel", "fd", "other"]},
    "reference":  ` + str("text", 40) + `,
    "start":      ` + str("date", 40) + `,
    "end":        ` + str("date", 40) + `,
    "premium":    ` + str("amount", 30) + `,
    "event":      {"type": "string", "enum": ["issued", "renewal_due", "matured", "other"]},
    "confidence": {"type": "number", "minimum": 0, "maximum": 1}
  }
}`),
	GroupTax: json.RawMessage(`{
  "type": "object", "additionalProperties": false,
  "required": ["issuer", "form", "tax_year", "amount", "tax", "confidence"],
  "properties": {
    "issuer":     ` + str("text", 120) + `,
    "form":       ` + str("text", 80) + `,
    "tax_year":   ` + str("text", 20) + `,
    "amount":     ` + str("amount", 30) + `,
    "tax":        ` + str("amount", 30) + `,
    "confidence": {"type": "number", "minimum": 0, "maximum": 1}
  }
}`),
}

// Extracts reports whether a group is read by the pdf_extract task.
func Extracts(group string) bool { _, ok := Schemas[group]; return ok }

// MinConfidence below which a reading is not used.
const MinConfidence = 0.7

// ---- Parsed readings ----

// Purchase is what an invoice, receipt or ticket says about a payment.
type Purchase struct {
	Seller     string   `json:"seller,omitempty"`
	InvoiceNo  string   `json:"invoice_no,omitempty"`
	OrderRef   string   `json:"order_ref,omitempty"`
	Date       *Day     `json:"date,omitempty"`
	TotalPaise int64    `json:"total_paise"`
	Items      []Item   `json:"items"`
	Paid       []PaidBy `json:"paid"`
	Summary    string   `json:"summary,omitempty"`
}

type Item struct {
	Description string `json:"description"`
	Quantity    string `json:"quantity,omitempty"`
	AmountPaise int64  `json:"amount_paise,omitempty"`
}

type PaidBy struct {
	Method      string `json:"method"`
	AmountPaise int64  `json:"amount_paise"`
	Last4       string `json:"last4,omitempty"`
}

// Funds is a broker's or exchange's statement of the client's money with the broker.
type Funds struct {
	Broker       string `json:"broker,omitempty"`
	ClientCode   string `json:"client_code,omitempty"`
	AsOf         Day    `json:"as_of"`
	ClosingPaise int64  `json:"closing_paise"` // + the broker holds it for the client, - the client owes
}

// TradeList is an exchange's confirmation of trades executed.
type TradeList struct {
	Broker     string  `json:"broker,omitempty"`
	ClientCode string  `json:"client_code,omitempty"`
	Trades     []Trade `json:"trades"`
}

type Trade struct {
	Date       Day    `json:"date"`
	Security   string `json:"security"`
	ISIN       string `json:"isin,omitempty"`
	Side       string `json:"side"`
	Quantity   string `json:"quantity"`
	PricePaise int64  `json:"price_paise,omitempty"`
}

// PolicyDoc is an insurance policy or deposit advice.
type PolicyDoc struct {
	Issuer       string `json:"issuer,omitempty"`
	Product      string `json:"product,omitempty"`
	Kind         string `json:"kind"`
	Ref4         string `json:"ref4,omitempty"` // last 4 characters of the policy or deposit number
	Start        *Day   `json:"start,omitempty"`
	End          *Day   `json:"end,omitempty"`
	PremiumPaise int64  `json:"premium_paise,omitempty"`
	Event        string `json:"event"`
}

// TaxDoc is a TDS certificate or tax letter, kept for the CA.
type TaxDoc struct {
	Issuer      string `json:"issuer,omitempty"`
	Form        string `json:"form,omitempty"`
	TaxYear     string `json:"tax_year,omitempty"`
	AmountPaise int64  `json:"amount_paise,omitempty"`
	TaxPaise    int64  `json:"tax_paise,omitempty"`
}

// Day is a calendar date, as YYYY-MM-DD in JSON.
type Day struct{ time.Time }

func (d Day) MarshalJSON() ([]byte, error) { return json.Marshal(d.Format("2006-01-02")) }

func (d *Day) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	t, err := time.Parse("2006-01-02", s)
	d.Time = t
	return err
}

// ---- Conversion ----

var (
	isoDate  = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`)
	numDate  = regexp.MustCompile(`^(\d{1,2})[-/.](\d{1,2})[-/.](\d{4}|\d{2})$`)
	months   = map[string]time.Month{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
	wordDate = regexp.MustCompile(`(?i)^(\d{1,2})(?:st|nd|rd|th)?[-/ .,]*([a-z]{3})[a-z]*\.?[-/ .,]*(\d{4}|\d{2})$`)
	monFirst = regexp.MustCompile(`(?i)^([a-z]{3})[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(\d{4})$`)
)

// ParseDay reads a printed date (day first, as Indian documents write them).
func ParseDay(s string) (Day, bool) {
	s = strings.TrimSpace(s)
	var y, m, d int
	switch {
	case isoDate.MatchString(s):
		x := isoDate.FindStringSubmatch(s)
		y, m, d = atoi(x[1]), atoi(x[2]), atoi(x[3])
	case numDate.MatchString(s):
		x := numDate.FindStringSubmatch(s)
		d, m, y = atoi(x[1]), atoi(x[2]), atoi(x[3])
	case wordDate.MatchString(s):
		x := wordDate.FindStringSubmatch(s)
		mm, ok := months[strings.ToLower(x[2])]
		if !ok {
			return Day{}, false
		}
		d, m, y = atoi(x[1]), int(mm), atoi(x[3])
	case monFirst.MatchString(s):
		x := monFirst.FindStringSubmatch(s)
		mm, ok := months[strings.ToLower(x[1])]
		if !ok {
			return Day{}, false
		}
		m, d, y = int(mm), atoi(x[2]), atoi(x[3])
	default:
		return Day{}, false
	}
	if y < 100 {
		y += 2000
	}
	if m < 1 || m > 12 || d < 1 || d > 31 || y < 1990 || y > 2100 {
		return Day{}, false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		return Day{}, false
	}
	return Day{t}, true
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

// paise reads a printed amount; "" and nil are 0.
func paise(s *string) (int64, error) {
	if s == nil || strings.TrimSpace(*s) == "" {
		return 0, nil
	}
	v := strings.TrimSpace(*s)
	v = strings.TrimSuffix(strings.TrimSuffix(v, "/-"), "-")
	v = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(v, " Cr"), " Dr"), " CR"))
	v = strings.TrimSpace(strings.TrimSuffix(v, " DR"))
	return money.ParsePaise(v)
}

func day(s *string) *Day {
	if s == nil {
		return nil
	}
	if d, ok := ParseDay(*s); ok {
		return &d
	}
	return nil
}

func val(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

func confident(raw json.RawMessage) error {
	var c struct {
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	if c.Confidence < MinConfidence {
		return fmt.Errorf("%w: confidence %.2f", ErrUnread, c.Confidence)
	}
	return nil
}

// ParsePurchase converts a purchase reading and checks it: a total, and parts that don't exceed it.
func ParsePurchase(raw json.RawMessage) (Purchase, error) {
	var p Purchase
	if err := confident(raw); err != nil {
		return p, err
	}
	var o struct {
		Seller    *string `json:"seller"`
		InvoiceNo *string `json:"invoice_no"`
		OrderRef  *string `json:"order_ref"`
		Date      *string `json:"date"`
		Total     *string `json:"total"`
		Summary   *string `json:"summary"`
		Items     []struct {
			Description string  `json:"description"`
			Quantity    *string `json:"quantity"`
			Amount      *string `json:"amount"`
		} `json:"items"`
		Paid []struct {
			Method string  `json:"method"`
			Amount *string `json:"amount"`
			Last4  *string `json:"last4"`
		} `json:"paid"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return p, err
	}
	var err error
	p.Seller, p.InvoiceNo, p.OrderRef, p.Summary = val(o.Seller), val(o.InvoiceNo), val(o.OrderRef), val(o.Summary)
	p.Date = day(o.Date)
	if p.TotalPaise, err = paise(o.Total); err != nil {
		return p, fmt.Errorf("%w: total: %v", ErrUnread, err)
	}
	if p.TotalPaise <= 0 {
		return p, fmt.Errorf("%w: no total", ErrUnread)
	}
	p.Items = []Item{}
	for _, it := range o.Items {
		a, err := paise(it.Amount)
		if err != nil || a < 0 {
			continue
		}
		d := strings.TrimSpace(it.Description)
		if d == "" {
			continue
		}
		p.Items = append(p.Items, Item{Description: d, Quantity: val(it.Quantity), AmountPaise: a})
	}
	p.Paid = []PaidBy{}
	var paidSum int64
	for _, x := range o.Paid {
		a, err := paise(x.Amount)
		if err != nil || a <= 0 {
			continue
		}
		paidSum += a
		p.Paid = append(p.Paid, PaidBy{Method: x.Method, AmountPaise: a, Last4: val(x.Last4)})
	}
	if paidSum > p.TotalPaise+100 { // a rupee of rounding
		return p, fmt.Errorf("%w: paid %d is more than the total %d", ErrUnread, paidSum, p.TotalPaise)
	}
	return p, nil
}

// ParseFunds converts a funds reading.
func ParseFunds(raw json.RawMessage) (Funds, error) {
	var f Funds
	if err := confident(raw); err != nil {
		return f, err
	}
	var o struct {
		Broker     *string `json:"broker"`
		ClientCode *string `json:"client_code"`
		AsOf       *string `json:"as_of"`
		Closing    *string `json:"closing"`
		Side       *string `json:"side"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return f, err
	}
	d := day(o.AsOf)
	if d == nil {
		return f, fmt.Errorf("%w: no date for the balance", ErrUnread)
	}
	if o.Closing == nil || o.Side == nil {
		return f, fmt.Errorf("%w: no closing balance", ErrUnread)
	}
	v := strings.TrimSpace(*o.Closing)
	neg := strings.HasPrefix(v, "-") || strings.HasPrefix(v, "(")
	v = strings.Trim(v, "-() ")
	p, err := paise(&v)
	if err != nil {
		return f, fmt.Errorf("%w: closing: %v", ErrUnread, err)
	}
	if *o.Side == "debit" || (neg && *o.Side != "credit") {
		p = -p
	}
	f = Funds{Broker: val(o.Broker), ClientCode: val(o.ClientCode), AsOf: *d, ClosingPaise: p}
	return f, nil
}

// ParseTrades converts a trades reading.
func ParseTrades(raw json.RawMessage) (TradeList, error) {
	var t TradeList
	if err := confident(raw); err != nil {
		return t, err
	}
	var o struct {
		Broker     *string `json:"broker"`
		ClientCode *string `json:"client_code"`
		Trades     []struct {
			Date     string  `json:"date"`
			Security string  `json:"security"`
			ISIN     *string `json:"isin"`
			Side     string  `json:"side"`
			Quantity string  `json:"quantity"`
			Price    *string `json:"price"`
		} `json:"trades"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return t, err
	}
	t = TradeList{Broker: val(o.Broker), ClientCode: val(o.ClientCode), Trades: []Trade{}}
	for _, x := range o.Trades {
		d, ok := ParseDay(x.Date)
		if !ok {
			return t, fmt.Errorf("%w: trade date %q", ErrUnread, x.Date)
		}
		q := strings.ReplaceAll(strings.TrimSpace(x.Quantity), ",", "")
		if q == "" || strings.Trim(q, "0.") == "" {
			return t, fmt.Errorf("%w: trade quantity %q", ErrUnread, x.Quantity)
		}
		pr, err := paise(x.Price)
		if err != nil {
			pr = 0
		}
		t.Trades = append(t.Trades, Trade{Date: d, Security: strings.TrimSpace(x.Security), ISIN: val(x.ISIN), Side: x.Side,
			Quantity: q, PricePaise: pr})
	}
	if len(t.Trades) == 0 {
		return t, fmt.Errorf("%w: no trades", ErrUnread)
	}
	return t, nil
}

// ParsePolicy converts a policy reading.
func ParsePolicy(raw json.RawMessage) (PolicyDoc, error) {
	var p PolicyDoc
	if err := confident(raw); err != nil {
		return p, err
	}
	var o struct {
		Issuer    *string `json:"issuer"`
		Product   *string `json:"product"`
		Kind      string  `json:"kind"`
		Reference *string `json:"reference"`
		Start     *string `json:"start"`
		End       *string `json:"end"`
		Premium   *string `json:"premium"`
		Event     string  `json:"event"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return p, err
	}
	pr, err := paise(o.Premium)
	if err != nil {
		pr = 0
	}
	ref := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' {
			return r
		}
		return -1
	}, val(o.Reference))
	if len(ref) > 4 {
		ref = ref[len(ref)-4:]
	}
	p = PolicyDoc{Issuer: val(o.Issuer), Product: val(o.Product), Kind: o.Kind, Ref4: ref, Start: day(o.Start), End: day(o.End),
		PremiumPaise: pr, Event: o.Event}
	if p.Start != nil && p.End != nil && p.End.Before(p.Start.Time) {
		return p, fmt.Errorf("%w: the period ends before it starts", ErrUnread)
	}
	return p, nil
}

// ParseTax converts a tax document reading.
func ParseTax(raw json.RawMessage) (TaxDoc, error) {
	var t TaxDoc
	if err := confident(raw); err != nil {
		return t, err
	}
	var o struct {
		Issuer  *string `json:"issuer"`
		Form    *string `json:"form"`
		TaxYear *string `json:"tax_year"`
		Amount  *string `json:"amount"`
		Tax     *string `json:"tax"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return t, err
	}
	a, _ := paise(o.Amount)
	x, _ := paise(o.Tax)
	return TaxDoc{Issuer: val(o.Issuer), Form: val(o.Form), TaxYear: val(o.TaxYear), AmountPaise: a, TaxPaise: x}, nil
}

// Parse converts a reading of group into its typed facts (as JSON for storage).
func Parse(group string, raw json.RawMessage) (any, error) {
	switch group {
	case GroupPurchase:
		return ParsePurchase(raw)
	case GroupFunds:
		return ParseFunds(raw)
	case GroupTrades:
		return ParseTrades(raw)
	case GroupPolicy:
		return ParsePolicy(raw)
	case GroupTax:
		return ParseTax(raw)
	}
	return nil, fmt.Errorf("docread: group %q is not read by a model", group)
}
