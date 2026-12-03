package pnlreport

import (
	"bytes"
	"errors"
	"testing"

	"github.com/xuri/excelize/v2"
)

// A report in sections, the way tax P&L downloads print short-term and long-term sales: a title,
// a header, rows, a total. Synthetic data.
const sections = `Client ID,ZZ1234
Tax P&L for 2025-26

Equity - Short Term
Symbol,ISIN,Entry Date,Exit Date,Quantity,Buy Value,Sell Value,Profit,Taxable Profit,Profit %
BBB,INE000Z01025,2025-10-01,2026-01-05,10,"10,00,000.00","12,00,000.00","2,00,000.00","2,00,000.00",20%
Total,,,,,,,"2,00,000.00",,

Equity - Long Term
Symbol,ISIN,Entry Date,Exit Date,Quantity,Buy Value,Sell Value,Profit,Fair Market Value,Taxable Profit
AAA,INE000Z01017,01-06-2023,01-08-2025,20,20000,30000,(500.50),,
`

func TestParseSections(t *testing.T) {
	rep, err := Parse("taxpnl.csv", []byte(sections))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 2 || len(rep.Warnings) != 0 {
		t.Fatalf("%+v", rep)
	}
	b := rep.Rows[0]
	if b.Instrument != "BBB" || b.ISIN != "INE000Z01025" || b.Qty != "10" || *b.BuyPaise != 100000000 ||
		b.SellPaise != 120000000 || *b.PnLPaise != 20000000 || b.SellDate.Format("2006-01-02") != "2026-01-05" || b.Whole {
		t.Fatalf("row %+v", b)
	}
	a := rep.Rows[1]
	if a.BuyDate.Format("2006-01-02") != "2023-06-01" || *a.PnLPaise != -50050 || a.Whole || a.Line != 9 {
		t.Fatalf("row %+v", a)
	}
}

func TestParseWorkbookByName(t *testing.T) {
	f := excelize.NewFile()
	rows := [][]any{
		{"Realized P&L statement"},
		{"Stock name", "Quantity", "Buy date", "Buy value (Rs.)", "Sell date", "Sell value (Rs.)", "Realized P&L"},
		{"Synthetic Industries Ltd.", 5.5, "05-Mar-2025", 550, "10-Apr-2025", 600, 50},
	}
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		if err := f.SetSheetRow("Sheet1", cell, &r); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	rep, err := Parse("pnl.xlsx", buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	r := rep.Rows[0]
	if len(rep.Rows) != 1 || r.Instrument != "Synthetic Industries Ltd." || r.Qty != "5.5" || r.SellPaise != 60000 ||
		*r.PnLPaise != 5000 || !r.Whole || r.SellDate.Format("2006-01-02") != "2025-04-10" {
		t.Fatalf("%+v", rep)
	}
}

func TestNotAReport(t *testing.T) {
	if _, err := Parse("x.csv", []byte("Date,Narration,Amount\n01-04-2025,UPI,100\n")); !errors.Is(err, ErrNotAReport) {
		t.Fatal(err)
	}
}
