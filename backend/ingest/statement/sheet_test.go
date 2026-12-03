package statement

import (
	"bytes"
	"testing"

	"github.com/xuri/excelize/v2"
)

func TestXLSXStatementWithUSDateFormat(t *testing.T) {
	f := excelize.NewFile()
	sh := "Sheet1"
	rows := [][]any{
		{"Synthetic Bank Ltd"},
		{"Account No : XXXXXXXX2210"},
		{},
		{"Date", "Narration", "Chq/Ref No", "Withdrawal Amt", "Deposit Amt", "Closing Balance"},
		{46327.0, "SALARY NOV", "NEFT0001", nil, 85000.0, 135000.0},
		{46328.0, "UPI/ZEPTO", "403011111111", 450.5, nil, 134549.5},
		{46340.0, "ATM WDL", "", 2000.0, nil, 132549.5},
	}
	for i, r := range rows {
		cell, _ := excelize.CoordinatesToCellName(1, i+1)
		if err := f.SetSheetRow(sh, cell, &r); err != nil {
			t.Fatal(err)
		}
	}
	// Built-in format 14 shows dates month-first (mm-dd-yy); the parser must still get the day right.
	style, _ := f.NewStyle(&excelize.Style{NumFmt: 14})
	money, _ := f.NewStyle(&excelize.Style{NumFmt: 4}) // #,##0.00
	f.SetCellStyle(sh, "A5", "A7", style)
	f.SetCellStyle(sh, "D5", "F7", money)
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	st, err := ParseFile(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if Last4(st.Entity) != "2210" || !eq(amounts(st), []int64{8500000, -45050, -200000}) {
		t.Fatalf("%+v", st)
	}
	if !st.Transactions[0].Date.Equal(day(2026, 11, 1)) || !st.Transactions[2].Date.Equal(day(2026, 11, 14)) {
		t.Fatalf("dates %v %v", st.Transactions[0].Date, st.Transactions[2].Date)
	}
	if *st.Transactions[1].Balance != 13454950 {
		t.Fatalf("balance %d", *st.Transactions[1].Balance)
	}
}

func TestHTMLTableExport(t *testing.T) {
	page := `<html><body><table><tr><td>Account Number</td><td>:</td><td>000000123456789</td></tr></table>
<table border=1><tr><th>Txn Date</th><th>Description</th><th>Debit</th><th>Credit</th><th>Balance</th></tr>
<tr><td>01/11/2026</td><td>NEFT SALARY</td><td></td><td>85,000.00</td><td>1,35,000.00</td></tr>
<tr><td>02/11/2026</td><td>UPI <b>ZEPTO</b></td><td>450.50</td><td></td><td>1,34,549.50</td></tr>
</table></body></html>`
	st, err := ParseFile([]byte(page))
	if err != nil {
		t.Fatal(err)
	}
	if Last4(st.Entity) != "6789" || !eq(amounts(st), []int64{8500000, -45050}) || st.Transactions[1].Particulars != "UPI ZEPTO" {
		t.Fatalf("%+v", st)
	}
}

func TestPlainTextPassesThrough(t *testing.T) {
	got, err := Text([]byte(bankCSV))
	if err != nil || string(got) != bankCSV {
		t.Fatal("text changed")
	}
}

func TestCustomDateFormat(t *testing.T) {
	for code, want := range map[string]bool{"dd/mm/yyyy": true, `d\-mmm\-yy`: true, "#,##0.00": false, `[$-409]d-mmm-yy;@`: true, "0.00": false, `"Rs" 0.00`: false} {
		if customDateFormat(code) != want {
			t.Errorf("%q", code)
		}
	}
}
