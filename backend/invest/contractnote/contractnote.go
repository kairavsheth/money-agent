// Package contractnote reads broker contract notes (the only source with a complete charge
// breakdown) into trades and charges, and checks the figures add up before anything is booked.
//
// Formats: the Zerodha <contract_note> XML export, notes saved as workbooks or CSV (one sheet per
// trade date), and PDFs. A PDF goes through poppler for its text layer and docling for Markdown
// tables; the broker/format-agnostic Markdown parser keys off the two table archetypes every
// equity contract note uses (a per-ISIN WAP summary, or order-level rows) instead of per-broker
// templates.
//
// A Note is one contract note: its trades share the note's aggregated charges, so the charges
// cannot be attributed to a single trade without a split (see SplitCharges). Contract notes carry
// only plain buys and sells; a line that is anything else is kept as printed and Reconcile flags it.
//
// Money is integer paise throughout. A trade's Rate is the one deliberate exception: 1e-4 rupees,
// so a 4-decimal WAP stays exact.
package contractnote

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// Charge split methods.
const (
	// SplitEvenly gives every scrip the same share (brokerage's default).
	SplitEvenly = "evenly"
	// SplitProportional weights each scrip by trade value (every other charge's default).
	SplitProportional = "proportional"
)

// Trade is one buy or sell line of a contract note.
type Trade struct {
	ISIN, Symbol, SecurityName string
	// Side is "buy" or "sell". Anything else is kept as printed and Reconcile flags it.
	Side            string
	CorporateAction string
	Qty             int64 // whole units
	Rate            int64 // per-unit price in 1e-4 rupees
	// Amount is the trade value in paise, positive; the direction is Side. It is derived as
	// Qty x WAP-before-brokerage and never the printed after-brokerage total: brokerage is billed
	// again as its own charge, so the after-brokerage figure would double it.
	Amount                      int64
	Exchange, OrderNo, TradeRef string
	// DedupeKey is the trade-level idempotency identity, see DedupeKey.
	DedupeKey string
}

// Charge is one levy on a note.
type Charge struct {
	// Kind is normalized: brokerage|stt|stampDuty|gstIgst|gstCgst|gstSgst|gstUtgst|exchangeTxn|
	// sebi|ipft|clearing|demat|other.
	Kind string
	// Name is the label as printed.
	Name string
	// Paise is positive for a cost and negative for a credit. A charge is not always a debit: a
	// rounding or rebate line can print as a credit.
	Paise int64
	// Deductible marks a charge deductible from capital gains (default: every kind but STT).
	Deductible bool
	// Split is how the charge spreads across the note's scrips: SplitEvenly or SplitProportional.
	Split string
}

// Note is one contract note.
type Note struct {
	Investor string
	// ClientCode is the broker's client code (UCC); the Rust original called it "demat".
	ClientCode string
	// PAN is the investor's PAN when the note prints one, often masked ("AB******9X").
	PAN        string
	TradeDate  time.Time
	ContractNo string
	Trades     []Trade
	Charges    []Charge
	// Billed are charges on a page of their own (Groww's DP charges invoice), outside the net
	// amount: the broker takes them from the funds account separately.
	Billed []Charge
	// NetObligation is the net receivable (+) or payable (-) as printed, in paise.
	NetObligation *int64
	// Obligation is the pay-in/pay-out obligation as printed: sells minus buys before levies, in
	// paise. It is kept for reconciliation only.
	Obligation *int64
}

// File is a parsed file: the broker it names and its notes.
type File struct {
	// Broker is a slug (see BrokerSlug), empty when the document names none.
	Broker   string
	Notes    []Note
	Warnings []string
}

// Extensions lists the file extensions ParseFile accepts, plus "pdf" which goes through ParsePDF.
var Extensions = []string{"pdf", "xml", "xlsx", "xls", "csv", "md"}

// ParseFile parses one non-PDF contract note by its file extension. A .xml must be a
// <contract_note> export, a .md is a note already converted to Markdown, and a workbook or CSV
// must carry a "CONTRACT NOTE" banner. Anything else, notably a transaction report, is rejected:
// reports omit the charges. Each trade comes back with its DedupeKey set.
func ParseFile(name string, data []byte) (*File, error) {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	var f *File
	var err error
	switch ext {
	case "xml":
		f, err = parseZerodhaXML(data)
	case "md":
		f, err = ParseMarkdown(data, nil)
	case "xlsx", "xls", "csv":
		var sheets []sheet
		if sheets, err = readSheets(name, data); err != nil {
			return nil, err
		}
		if len(sheets) == 0 {
			return nil, fmt.Errorf("%s: no readable sheets found", name)
		}
		banner := false
		for _, s := range sheets {
			banner = banner || looksLikeContractSheet(s)
		}
		if !banner {
			return nil, fmt.Errorf(`%s: not a contract note (no "CONTRACT NOTE" banner); transaction reports are not imported`, name)
		}
		f, err = parseContractSheets(sheets)
	case "pdf":
		return nil, fmt.Errorf("%s: a PDF needs ParsePDF (poppler and docling)", name)
	default:
		return nil, fmt.Errorf("unsupported file type %q: contract notes are imported from %s", "."+ext, strings.Join(Extensions, ", "))
	}
	if err != nil {
		return nil, err
	}
	finish(f)
	return f, nil
}

// finish stamps every trade's dedupe key under the file's broker.
func finish(f *File) {
	for i := range f.Notes {
		AssignDedupeKeys(f.Broker, &f.Notes[i])
	}
}

// BrokerSlug normalizes a free-text broker name to a stable slug used in idempotency keys
// ("Zerodha Broking Limited" and "zerodha" must collide).
func BrokerSlug(name string) string {
	lower := strings.ToLower(name)
	for _, known := range []string{"zerodha", "groww", "nj "} {
		if strings.Contains(lower, known) {
			return strings.TrimSpace(known)
		}
	}
	if strings.TrimSpace(lower) == "nj" {
		return "nj"
	}
	return normKeyPart(lower)
}

// DedupeKey is the idempotency key for one trade: broker|clientCode|share|date|investor, each
// whitespace-collapsed and lowercase. The share identity prefers the ISIN over the symbol.
func DedupeKey(broker, clientCode, investor, isin, symbol string, date time.Time) string {
	share := strings.TrimSpace(isin)
	if share == "" {
		share = symbol
	}
	return strings.Join([]string{
		normKeyPart(broker), normKeyPart(clientCode), normKeyPart(share), date.Format("2006-01-02"), normKeyPart(investor),
	}, "|")
}

func normKeyPart(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// AssignDedupeKeys fills each trade's DedupeKey for a note under the given broker slug.
func AssignDedupeKeys(broker string, n *Note) {
	for i := range n.Trades {
		t := &n.Trades[i]
		t.DedupeKey = DedupeKey(broker, n.ClientCode, n.Investor, t.ISIN, t.Symbol, n.TradeDate)
	}
}

func ptr[T any](v T) *T { return &v }

// newTrade builds a plain trade, deriving its amount as qty x rate.
func newTrade(side, isin, symbol string, qty, rate int64) Trade {
	symbol = strings.TrimSpace(symbol)
	return Trade{
		Side: side, ISIN: isin, Symbol: symbol, Qty: qty, Rate: rate,
		// paise = qty x rate (1e-4 rupees) / 100, rounded.
		Amount: (qty*rate + 50) / 100,
	}
}
