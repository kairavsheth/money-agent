package contractnote

import (
	"fmt"
	"strings"
	"time"
)

// The parser for contract notes saved as workbooks, one sheet per trade date (Zerodha's "CONTRACT
// NOTE CUM TAX INVOICE" layout). Each sheet is one note: a metadata block (contract no, trade date,
// client, UCC), a trades table, and a charges summary block whose figures apply to the whole
// contract.

// looksLikeContractSheet: a sheet is a contract note if its top rows carry the banner.
func looksLikeContractSheet(s sheet) bool {
	for _, r := range s.Rows[:min(len(s.Rows), 8)] {
		for _, c := range r {
			if strings.Contains(strings.ToUpper(c), "CONTRACT NOTE") {
				return true
			}
		}
	}
	return false
}

func parseContractSheets(sheets []sheet) (*File, error) {
	out := &File{}
	for _, s := range sheets {
		if !looksLikeContractSheet(s) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("sheet %s: not a contract note; skipped", s.Name))
			continue
		}
		parseContractSheet(s, out)
	}
	if len(out.Notes) == 0 && len(out.Warnings) == 0 {
		out.Warnings = append(out.Warnings, "no contract-note sheets with trades found")
	}
	return out, nil
}

// labelledValue is the value cell for a "Label:" row: the first non-empty cell after the label.
func labelledValue(row []string, labelIdx int) string {
	for _, c := range row[min(labelIdx+1, len(row)):] {
		if c != "" {
			return c
		}
	}
	return ""
}

func parseContractSheet(s sheet, out *File) {
	rows := s.Rows

	if out.Broker == "" {
	scan:
		for _, row := range rows[:min(len(rows), 6)] {
			for _, cell := range row {
				switch slug := BrokerSlug(cell); slug {
				case "zerodha", "groww", "nj":
					out.Broker = slug
					break scan
				}
			}
		}
	}

	var contractNo, client, ucc, pan string
	var tradeDate time.Time
	headerRow := -1
	for i, row := range rows {
		for j, cell := range row {
			c := strings.ToLower(cell)
			switch {
			case strings.HasPrefix(c, "contract note no"):
				contractNo = labelledValue(row, j)
			case strings.HasPrefix(c, "trade date"):
				tradeDate, _ = ParseDate(labelledValue(row, j))
			case strings.HasPrefix(c, "name of the client"):
				client = labelledValue(row, j)
			case strings.HasPrefix(c, "ucc of client") || c == "ucc":
				ucc = labelledValue(row, j)
			case strings.HasPrefix(c, "pan of client") || c == "pan":
				if v := labelledValue(row, j); looksLikePAN(v) {
					pan = v
				}
			}
		}
		if isTradeHeader(row) {
			headerRow = i
			break // the metadata sits above the table
		}
	}
	if headerRow < 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("sheet %s: no trades table found; skipped", s.Name))
		return
	}
	if tradeDate.IsZero() {
		out.Warnings = append(out.Warnings, fmt.Sprintf("sheet %s: no readable trade date; skipped", s.Name))
		return
	}

	header := rows[headerRow]
	col := func(pred func(string) bool) int {
		return position(header, func(h string) bool { return pred(strings.ToLower(h)) })
	}
	cDesc := col(func(h string) bool {
		return strings.Contains(h, "security") || strings.Contains(h, "contract description")
	})
	cSide := col(func(h string) bool {
		return strings.Contains(h, "buy(b)") || strings.Contains(h, "buy") && strings.Contains(h, "sell")
	})
	cQty := col(func(h string) bool { return strings.Contains(h, "quantity") || h == "qty" })
	cExch := col(func(h string) bool { return strings.HasPrefix(h, "exchange") })
	cRate := col(func(h string) bool { return strings.Contains(h, "gross rate") || strings.Contains(h, "trade price") })
	cTotal := col(func(h string) bool { return strings.Contains(h, "net total") })
	cOrder := col(func(h string) bool { return strings.Contains(h, "order no") })
	cTradeNo := col(func(h string) bool { return strings.Contains(h, "trade no") })
	if cDesc < 0 || cSide < 0 || cQty < 0 || cRate < 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("sheet %s: trades table is missing expected columns; skipped", s.Name))
		return
	}

	n := Note{Investor: client, ClientCode: ucc, PAN: pan, TradeDate: tradeDate, ContractNo: contractNo}
	for _, row := range rows[headerRow+1:] {
		label := cellAt(row, 0)
		lower := strings.ToLower(label)

		// The charges summary block: "Label (₹) | ... | value". The last numeric cell is the NET
		// TOTAL across segments.
		if label != "" && cellAt(row, 1) == "" {
			if paise, ok := lastPaise(row); ok {
				switch {
				case isNetLabel(label):
					n.NetObligation = ptr(paise)
					continue
				case isObligationLabel(label):
					n.Obligation = ptr(paise)
					continue
				case isTotalLabel(label):
					continue
				case containsAny(lower, "charge", "gst", "tax", "stamp", "sebi", "brokerage", "supply"):
					if paise != 0 {
						// This sheet layout prints a cost as negative (subtracted from the
						// proceeds), the opposite of our own convention (positive is a cost), so
						// negate rather than pass through or take the absolute value: a genuine
						// credit prints positive here and must stay negative internally, not be
						// flipped into a cost.
						n.Charges = append(n.Charges, newCharge(label, -paise))
					}
					continue
				}
			}
		}

		// Trade rows need a side and a quantity. Section separators ("Equity") and blank rows fall
		// through.
		side := strings.ToUpper(strings.TrimSpace(cellAt(row, cSide)))
		qty, qok := ParseQty(cellAt(row, cQty))
		rate, rok := ParseRate(cellAt(row, cRate))
		if !qok || !rok || side != "B" && side != "S" {
			continue
		}
		symbol, isin := splitDescription(cellAt(row, cDesc))
		action := "buy"
		if side == "S" {
			action = "sell"
		}
		t := newTrade(action, isin, symbol, abs64(qty), rate)
		if v, ok := ParsePaise(cellAt(row, cTotal)); ok {
			t.Amount = abs64(v)
		}
		t.Exchange = cellAt(row, cExch)
		t.OrderNo, t.TradeRef = cellAt(row, cOrder), cellAt(row, cTradeNo)
		n.Trades = append(n.Trades, t)
	}
	if len(n.Trades) == 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("sheet %s: no trades; skipped", s.Name))
		return
	}
	out.Notes = append(out.Notes, n)
}

// lastPaise is the last cell after the label that parses as money.
func lastPaise(row []string) (int64, bool) {
	for i := len(row) - 1; i >= 1; i-- {
		if v, ok := ParsePaise(row[i]); ok {
			return v, true
		}
	}
	return 0, false
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func isTradeHeader(row []string) bool {
	j := strings.ToLower(strings.Join(row, " "))
	return strings.Contains(j, "order no") && strings.Contains(j, "buy") && strings.Contains(j, "quantity")
}

// splitDescription turns "ASIANPAINT-EQ/INE021A01026" into (symbol, isin).
func splitDescription(desc string) (symbol, isin string) {
	symPart := desc
	if i := strings.LastIndex(desc, "/"); i >= 0 {
		symPart, isin = desc[:i], strings.TrimSpace(desc[i+1:])
	}
	symbol, _, _ = strings.Cut(symPart, "-")
	return strings.TrimSpace(symbol), isin
}
