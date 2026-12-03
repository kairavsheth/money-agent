// Package pnlreport reads a broker's realised profit and loss report (the "tax P&L" or "realised
// P&L" download): one row per sale, or per lot of a sale, with quantity, sale value, cost and profit.
//
// Brokers lay these out differently, so the reader looks for header rows by their column names
// rather than by broker: a header names at least a security, a quantity and a sale value, and the
// rows under it are read until a blank row, a total or the next header. Every sheet of a workbook
// is read, so reports that split short-term, long-term and intraday sales into sections or sheets
// are read whole.
package pnlreport

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
)

// ErrNotAReport means no realised P&L table was found in the file.
var ErrNotAReport = errors.New("not a realised P&L report")

// Row is one sale (or one lot of a sale) as the broker reports it. Amounts are paise.
type Row struct {
	Sheet      string     `json:"sheet"`
	Line       int        `json:"line"` // 1-based row in the sheet (a CSV's blank lines aren't counted)
	Instrument string     `json:"instrument"`
	ISIN       string     `json:"isin,omitempty"`
	Qty        string     `json:"qty"` // decimal text as printed, commas removed
	BuyDate    *time.Time `json:"buy_date,omitempty"`
	SellDate   *time.Time `json:"sell_date,omitempty"`
	BuyPaise   *int64     `json:"buy_value_paise,omitempty"`
	SellPaise  int64      `json:"sell_value_paise"`
	PnLPaise   *int64     `json:"pnl_paise,omitempty"`
	// Whole is true when every amount on the row is printed without paise (a report rounded to
	// the rupee), so differences under a rupee are rounding.
	Whole bool `json:"whole_rupees,omitempty"`
}

// QtyRat is the row's quantity.
func (r Row) QtyRat() *big.Rat {
	q, _ := new(big.Rat).SetString(r.Qty)
	return q
}

// Report is every row read from the file.
type Report struct {
	Rows     []Row    `json:"rows"`
	Warnings []string `json:"warnings,omitempty"`
}

type field int

const (
	fInstrument field = iota
	fISIN
	fQty
	fBuyDate
	fSellDate
	fBuyValue
	fSellValue
	fPnL
	nFields
)

// synonyms are header texts after norm(). The first column that matches a field wins.
var synonyms = map[field][]string{
	fInstrument: {"symbol", "scrip", "scrip name", "scrip symbol", "stock", "stock name", "security", "security name",
		"instrument", "company", "company name", "name", "trading symbol", "tradingsymbol", "scheme", "scheme name"},
	fISIN: {"isin", "isin code", "isin no"},
	fQty: {"quantity", "qty", "sell qty", "sell quantity", "sold qty", "sold quantity", "quantity sold", "units",
		"units sold", "no of shares", "shares"},
	fBuyDate: {"buy date", "entry date", "purchase date", "date of purchase", "acquisition date", "date of acquisition",
		"buy trade date", "bought on", "purchase trade date"},
	fSellDate: {"sell date", "exit date", "sale date", "date of sale", "sell trade date", "sold on", "transfer date",
		"date of transfer", "redemption date", "sale trade date"},
	fBuyValue: {"buy value", "purchase value", "buy amount", "purchase amount", "total buy value", "buy val",
		"cost", "cost of acquisition", "acquisition cost", "total cost", "buy cost", "invested value", "purchase cost"},
	fSellValue: {"sell value", "sale value", "sell amount", "sale amount", "total sell value", "sell val",
		"sale consideration", "full value of consideration", "sales value", "redemption value"},
	fPnL: {"profit", "pnl", "pl", "realised pl", "realised pnl", "realised profit", "realised gain", "realised gainloss",
		"realised profitloss", "profitloss", "gainloss", "gain", "net pl", "net pnl", "gross pl", "realised", "p l"},
}

var parens = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]`)

// norm lowercases a header, drops units in brackets and punctuation, and spells "realized" one way.
func norm(s string) string {
	s = strings.ToLower(parens.ReplaceAllString(s, " "))
	s = strings.NewReplacer("&", "", "/", "", "realized", "realised", "rs.", " ", "₹", " ", "inr", " ").Replace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// header returns the column of each field if row is a P&L header.
func header(row []string) ([nFields]int, bool) {
	var cols [nFields]int
	for i := range cols {
		cols[i] = -1
	}
	for j, c := range row {
		n := norm(c)
		if n == "" || strings.Contains(n, "taxable") || strings.Contains(n, "unrealised") || strings.Contains(n, "percent") ||
			strings.HasSuffix(strings.TrimSpace(c), "%") {
			continue
		}
		for f := field(0); f < nFields; f++ {
			if cols[f] >= 0 {
				continue
			}
			for _, s := range synonyms[f] {
				if n == s {
					cols[f] = j
					break
				}
			}
			if cols[f] == j {
				break
			}
		}
	}
	ok := (cols[fInstrument] >= 0 || cols[fISIN] >= 0) && cols[fQty] >= 0 && cols[fSellValue] >= 0 &&
		(cols[fBuyValue] >= 0 || cols[fPnL] >= 0)
	return cols, ok
}

func cell(row []string, j int) string {
	if j < 0 || j >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[j])
}

func blank(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

var isinRE = regexp.MustCompile(`^IN[A-Z0-9]{9}[0-9]$`)

// money parses an amount and says whether it was printed without paise.
func money(s string) (int64, bool, bool) {
	v, ok := contractnote.ParsePaiseDrCr(s)
	if !ok {
		return 0, false, false
	}
	return v, !strings.Contains(s, "."), true
}

// Parse reads a realised P&L report (csv, tsv, .xlsx or .xls).
func Parse(name string, data []byte) (*Report, error) {
	sheets, err := contractnote.ReadSheets(name, data)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotAReport, err)
	}
	rep := &Report{}
	for _, sh := range sheets {
		var cols [nFields]int
		in := false
		for i, row := range sh.Rows {
			if c, ok := header(row); ok {
				cols, in = c, true
				continue
			}
			if !in {
				continue
			}
			if blank(row) {
				in = false
				continue
			}
			r, why := readRow(row, cols)
			if why != "" {
				if why != "skip" {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s row %d: %s", sh.Name, i+1, why))
				}
				continue
			}
			r.Sheet, r.Line = sh.Name, i+1
			rep.Rows = append(rep.Rows, r)
		}
	}
	if len(rep.Rows) == 0 {
		return nil, fmt.Errorf("%w: no table with a security, quantity and sale value", ErrNotAReport)
	}
	return rep, nil
}

// readRow reads one data row. why is "skip" for rows that are not sales (totals, section titles)
// and a reason for rows that look like sales but can't be read.
func readRow(row []string, cols [nFields]int) (Row, string) {
	var r Row
	r.Instrument = cell(row, cols[fInstrument])
	r.ISIN = strings.ToUpper(cell(row, cols[fISIN]))
	label := strings.ToLower(r.Instrument + " " + cell(row, 0))
	if strings.Contains(label, "total") {
		return r, "skip"
	}
	qtyText := strings.NewReplacer(",", "", " ", "").Replace(cell(row, cols[fQty]))
	q, ok := new(big.Rat).SetString(qtyText)
	sell, sellWhole, sellOK := money(cell(row, cols[fSellValue]))
	if !ok && !sellOK {
		return r, "skip" // a section title or note inside the table
	}
	if r.Instrument == "" && r.ISIN == "" {
		return r, "no security"
	}
	if !ok || q.Sign() <= 0 {
		return r, fmt.Sprintf("quantity %q", cell(row, cols[fQty]))
	}
	if !sellOK {
		return r, fmt.Sprintf("sale value %q", cell(row, cols[fSellValue]))
	}
	if r.ISIN != "" && !isinRE.MatchString(r.ISIN) {
		r.ISIN = ""
	}
	r.Qty = q.RatString()
	if strings.Contains(r.Qty, "/") {
		r.Qty = strings.TrimRight(q.FloatString(6), "0")
	}
	r.SellPaise, r.Whole = sell, sellWhole
	if s := cell(row, cols[fBuyValue]); s != "" {
		v, whole, ok := money(s)
		if !ok {
			return r, fmt.Sprintf("buy value %q", s)
		}
		r.BuyPaise, r.Whole = &v, r.Whole && whole
	}
	if s := cell(row, cols[fPnL]); s != "" {
		v, whole, ok := money(s)
		if !ok {
			return r, fmt.Sprintf("profit %q", s)
		}
		r.PnLPaise, r.Whole = &v, r.Whole && whole
	}
	if r.BuyPaise == nil && r.PnLPaise == nil {
		return r, "neither a cost nor a profit"
	}
	for _, d := range []struct {
		f   field
		dst **time.Time
	}{{fBuyDate, &r.BuyDate}, {fSellDate, &r.SellDate}} {
		if s := cell(row, cols[d.f]); s != "" {
			t, ok := contractnote.ParseDate(s)
			if !ok {
				return r, fmt.Sprintf("date %q", s)
			}
			*d.dst = &t
		}
	}
	return r, ""
}
