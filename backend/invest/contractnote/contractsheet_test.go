package contractnote

import (
	"bytes"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

func r(cells ...string) []string { return cells }

func sampleSheet() sheet {
	return sheet{
		Name: "16-10-2024",
		Rows: [][]string{
			r("CONTRACT NOTE CUM TAX INVOICE"),
			r("Zerodha Broking Limited\n #153/154 4th Cross"),
			r("CONTRACT NOTE NO:", "", "", "CNT-24/25-000000002"),
			r("Trade Date:", "", "", "16-10-2024"),
			r("Name of the Client:", "", "", "ASHA TESTER"),
			r("UCC of Client:", "", "", "ZZ1234"),
			r("Order No.", "Order Time.", "Trade No.", "Trade Time",
				"Security/Contract Description", "Buy(B) / Sell(S)", "Quantity",
				"Exchange", "Gross Rate / Trade Price Per Unit (Rs)",
				"Brokerage per Unit (Rs)", "Net Rate per Unit (Rs)",
				"Closing Rate per Unit", "Net Total (Before Levies) (Rs)", "Remarks"),
			r("Equity"),
			r("1000000035405471", "14:04:58", "5932100", "14:04:58",
				"ASIANPAINT-EQ/INE021A01026", "S", "5", "NSE", "3076.9", "0", "0", "",
				"15384.5", ""),
			r("1729066427748890765", "14:09:08", "26068100", "14:09:08",
				"JSWINFRA-B/INE880J01026", "B", "50", "BSE", "323.75", "0", "0", "",
				"-16187.5", ""),
			r(),
			r("", "", "", "", "", "", "", "NCL-Cash", "", "", "NET TOTAL"),
			r("Pay in/Pay out obligation (₹)", "", "", "", "", "", "", "-803", "", "", "-803"),
			r("Taxable value of Supply (Brokerage) (₹)", "", "", "", "", "", "", "-0.01", "", "", "-0.01"),
			r("Exchange transaction charges (₹)", "", "", "", "", "", "", "-1.08", "", "", "-1.08"),
			r("Clearing charges (₹)", "", "", "", "", "", "", "0", "", "", "0"),
			r("CGST (@9% of Brok, SEBI, Trans & Clearing Charges) (₹)", "", "", "", "", "", "", "0", "", "", "0"),
			r("IGST (@18% of Brok, SEBI, Trans & Clearing charges) (₹)", "", "", "", "", "", "", "-0.2", "", "", "-0.2"),
			r("Securities transaction tax (₹)", "", "", "", "", "", "", "-32", "", "", "-32"),
			r("SEBI turnover fees (₹)", "", "", "", "", "", "", "-0.03", "", "", "-0.03"),
			r("Stamp duty (₹)", "", "", "", "", "", "", "-2", "", "", "-2"),
			r("Net amount receivable/(payable) by client (₹)", "", "", "", "", "", "", "-838.32", "", "", "-838.32"),
		},
	}
}

func TestContractSheetParsesIntoOneNote(t *testing.T) {
	f, err := parseContractSheets([]sheet{sampleSheet()})
	if err != nil {
		t.Fatal(err)
	}
	if f.Broker != "zerodha" || len(f.Notes) != 1 {
		t.Fatalf("broker %q notes %d warnings %v", f.Broker, len(f.Notes), f.Warnings)
	}
	n := f.Notes[0]
	if n.ContractNo != "CNT-24/25-000000002" || n.Investor != "ASHA TESTER" || n.ClientCode != "ZZ1234" ||
		n.TradeDate.Format("2006-01-02") != "2024-10-16" {
		t.Fatalf("%+v", n)
	}
	if len(n.Trades) != 2 {
		t.Fatalf("%+v", n.Trades)
	}
	a, b := n.Trades[0], n.Trades[1]
	if a.Symbol != "ASIANPAINT" || a.ISIN != "INE021A01026" || a.Side != "sell" || a.Qty != 5 || a.Amount != 1_538_450 {
		t.Fatalf("%+v", a)
	}
	if b.Side != "buy" || b.Amount != 1_618_750 || b.Exchange != "BSE" || b.OrderNo != "1729066427748890765" || b.TradeRef != "26068100" {
		t.Fatalf("%+v", b)
	}
	want := []string{"brokerage", "exchangeTxn", "gstIgst", "stt", "sebi", "stampDuty"}
	if got := chargeKinds(n); len(got) != len(want) {
		t.Fatalf("kinds %v", got)
	}
	var sum int64
	for _, c := range n.Charges {
		sum += c.Paise
	}
	// This layout prints a cost negative; internally a cost is positive.
	if sum != 1+108+20+3200+3+200 {
		t.Fatalf("charge sum %d", sum)
	}
	if !eqPtr(n.NetObligation, -83_832) || !eqPtr(n.Obligation, -80_300) {
		t.Fatalf("net %v obligation %v", n.NetObligation, n.Obligation)
	}
	assertReconciles(t, f)
}

func TestContractSheetDetection(t *testing.T) {
	if !looksLikeContractSheet(sampleSheet()) {
		t.Fatal("the banner should be found")
	}
	if looksLikeContractSheet(sheet{Name: "x", Rows: [][]string{r("Transaction Report")}}) {
		t.Fatal("a report is not a contract note")
	}
}

func TestContractSheetWarnings(t *testing.T) {
	noDate := sampleSheet()
	noDate.Rows[3] = r("Trade Date:", "", "", "someday")
	f, err := parseContractSheets([]sheet{noDate, {Name: "Notes", Rows: [][]string{r("hello")}}})
	if err != nil || len(f.Notes) != 0 || len(f.Warnings) != 2 {
		t.Fatalf("%+v %v", f, err)
	}
	if issues := ReconcileAsOf(f, reconcileDay); len(issues) < 3 {
		t.Fatalf("warnings must surface as issues: %v", issues)
	}
}

func TestCSVBecomesASingleSheet(t *testing.T) {
	sheets, err := readSheets("report.csv", []byte("a,b\n1,\" 2 \"\n"))
	if err != nil || len(sheets) != 1 || sheets[0].Name != "report" {
		t.Fatalf("%+v %v", sheets, err)
	}
	if got := sheets[0].Rows; len(got) != 2 || got[1][1] != "2" {
		t.Fatalf("%v", got)
	}
}

func TestFormatNumber(t *testing.T) {
	for in, want := range map[float64]string{4065: "4065", 73.74: "73.74", 1206420016393429: "1206420016393429", -16187.5: "-16187.5", 0.1 + 0.2: "0.3"} {
		if got := formatNumber(in); got != want {
			t.Errorf("formatNumber(%v) = %q, want %q", in, got, want)
		}
	}
}

// A workbook keeps a date as a serial number shown through its format; the reader rebuilds the ISO
// date, prints other numbers plainly and trims text.
func TestReadXLSXDatesNumbersAndText(t *testing.T) {
	f := excelize.NewFile()
	defer f.Close()
	day := time.Date(2024, 10, 16, 0, 0, 0, 0, time.UTC)
	f.SetCellValue("Sheet1", "A1", day)
	f.SetCellValue("Sheet1", "B1", 3076.9)
	f.SetCellValue("Sheet1", "C1", "  ZZ1234 ")
	f.SetCellValue("Sheet1", "D1", 5)
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	sheets, err := readSheets("n.xlsx", buf.Bytes())
	if err != nil || len(sheets) != 1 {
		t.Fatalf("%+v %v", sheets, err)
	}
	got := sheets[0].Rows[0]
	if got[0] != "2024-10-16" || got[1] != "3076.9" || got[2] != "ZZ1234" || got[3] != "5" {
		t.Fatalf("%q", got)
	}
}

func TestReadSheetsRejectsAFakeWorkbook(t *testing.T) {
	if _, err := readSheets("n.xlsx", []byte("hello")); err == nil {
		t.Fatal("expected an error")
	}
}
