package contractnote

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/xuri/excelize/v2"
)

// The fixtures are synthetic, see testdata/contractnotes (make_pdfs.py builds the PDFs).

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "contractnotes", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func parseClean(t *testing.T, name string, data []byte) *File {
	t.Helper()
	f, err := ParseFile(name, data)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if issues := ReconcileAsOf(f, reconcileDay); len(issues) != 0 {
		t.Fatalf("%s: %v", name, issues)
	}
	return f
}

func TestEndToEndZerodhaXML(t *testing.T) {
	f := parseClean(t, "zerodha_note.xml", fixture(t, "zerodha_note.xml"))
	n := f.Notes[0]
	if f.Broker != "zerodha" || len(n.Trades) != 2 || n.ClientCode != "ZZ1234" || !eqPtr(n.NetObligation, 2_128_317) {
		t.Fatalf("%+v", f)
	}
	if n.Trades[0].DedupeKey != "zerodha|zz1234|ine700a01033|2026-08-14|asha tester" {
		t.Fatalf("dedupe key %q", n.Trades[0].DedupeKey)
	}
}

func TestEndToEndDoclingMarkdown(t *testing.T) {
	nj := parseClean(t, "nj_docling.md", fixture(t, "nj_docling.md"))
	if nj.Broker != "nj" || len(nj.Notes[0].Trades) != 1 || !eqPtr(nj.Notes[0].NetObligation, 3_583_700) {
		t.Fatalf("%+v", nj)
	}
	groww := parseClean(t, "groww_docling.md", fixture(t, "groww_docling.md"))
	if groww.Broker != "groww" || groww.Notes[0].Trades[0].Side != "buy" || groww.Notes[0].ClientCode != "9990001234" {
		t.Fatalf("%+v", groww)
	}
}

func TestEndToEndCSV(t *testing.T) {
	f := parseClean(t, "zerodha_sheet.csv", fixture(t, "zerodha_sheet.csv"))
	n := f.Notes[0]
	if f.Broker != "zerodha" || len(n.Trades) != 2 || n.ContractNo != "CNT-26/27-000000008" || !eqPtr(n.NetObligation, -83_832) {
		t.Fatalf("%+v", f)
	}
}

// A workbook built in the test: one sheet per trade date, each a note, with a real date cell.
func TestEndToEndXLSX(t *testing.T) {
	x := excelize.NewFile()
	defer x.Close()
	x.SetSheetName("Sheet1", "14-08-2026")
	write := func(name string, rows [][]string, dateRow int) {
		for i, row := range rows {
			for j, v := range row {
				cell, _ := excelize.CoordinatesToCellName(j+1, i+1)
				switch {
				case v == "":
				case i == dateRow && j == 3:
					x.SetCellValue(name, cell, mustDay(t, v))
				case isNumber(v):
					x.SetCellValue(name, cell, mustFloat(t, v))
				default:
					x.SetCellValue(name, cell, v)
				}
			}
		}
	}
	first := sampleSheet().Rows
	second := make([][]string, len(first))
	copy(second, first)
	second[2] = r("CONTRACT NOTE NO:", "", "", "CNT-24/25-000000003")
	second[3] = r("Trade Date:", "", "", "17-10-2024")
	// The first sheet keeps the trade date as text, the second as a real date cell.
	write("14-08-2026", first, -1)
	x.NewSheet("17-10-2024")
	write("17-10-2024", second, 3)
	var buf bytes.Buffer
	if err := x.Write(&buf); err != nil {
		t.Fatal(err)
	}

	f := parseClean(t, "notes.xlsx", buf.Bytes())
	if len(f.Notes) != 2 || f.Broker != "zerodha" {
		t.Fatalf("%+v", f)
	}
	if f.Notes[0].TradeDate.Format("2006-01-02") != "2024-10-16" || f.Notes[1].TradeDate.Format("2006-01-02") != "2024-10-17" ||
		f.Notes[1].ContractNo != "CNT-24/25-000000003" {
		t.Fatalf("%+v", f.Notes)
	}
	if !eqPtr(f.Notes[1].NetObligation, -83_832) || len(f.Notes[1].Trades) != 2 {
		t.Fatalf("%+v", f.Notes[1])
	}
}

// isNumber picks the cells written as numeric cells: short ones, so long order ids stay exact text.
func isNumber(s string) bool {
	_, ok := ParseRate(s)
	return ok && len(s) <= 12
}

func mustFloat(t *testing.T, s string) float64 {
	t.Helper()
	var f float64
	if err := json.Unmarshal([]byte(s), &f); err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return f
}

func mustDay(t *testing.T, s string) any {
	t.Helper()
	d, ok := ParseDate(s)
	if !ok {
		t.Fatalf("date %q", s)
	}
	return d
}

// A note whose printed net does not follow from its obligation and charges must be flagged.
func TestEndToEndWrongNetObligation(t *testing.T) {
	for _, c := range []struct {
		name, from, to string
	}{
		{"zerodha_note.xml", "<value>21283.17</value>", "<value>21283.97</value>"},
		{"nj_docling.md", "35837.00 CR | 35837.00 CR", "35836.00 CR | 35836.00 CR"},
		{"zerodha_sheet.csv", "-838.32,,,-838.32", "-838.00,,,-838.00"},
	} {
		data := strings.Replace(string(fixture(t, c.name)), c.from, c.to, 1)
		if data == string(fixture(t, c.name)) {
			t.Fatalf("%s: the replacement did not apply", c.name)
		}
		f, err := ParseFile(c.name, []byte(data))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		issues := ReconcileAsOf(f, reconcileDay)
		if len(issues) != 1 || !issues[0].Figures || !strings.Contains(issues[0].Message, "does not reconcile with the printed net amount") {
			t.Fatalf("%s: %v", c.name, issues)
		}
		if !strings.HasPrefix(issues[0].Note, "contract ") {
			t.Fatalf("%s: note %q", c.name, issues[0].Note)
		}
	}
}

// --- PDF ---------------------------------------------------------------------

func needPoppler(t *testing.T) {
	t.Helper()
	for _, c := range []string{"pdftotext", "pdftocairo"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not installed (apt install poppler-utils)", c)
		}
	}
}

// fakeDocling serves md as docling-serve would and records what it was sent.
func fakeDocling(t *testing.T, md string, got *[]byte) *statement.Docling {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, _, err := r.FormFile("files")
		if err != nil || r.URL.Path != "/v1/convert/file" {
			http.Error(w, "bad request", 400)
			return
		}
		*got, _ = io.ReadAll(f)
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "document": map[string]any{"md_content": md}})
	}))
	t.Cleanup(srv.Close)
	return &statement.Docling{URL: srv.URL}
}

// A password-locked PDF: poppler opens it with the PAN, docling reads the unlocked copy, and the
// text layer supplies the client code docling's Markdown leaves orphaned.
func TestParsePDFLockedWithFakeDocling(t *testing.T) {
	needPoppler(t)
	var sent []byte
	d := fakeDocling(t, string(fixture(t, "nj_docling.md")), &sent)
	pdf := fixture(t, "nj_note_locked.pdf")

	f, err := ParsePDF(context.Background(), pdf, []string{"01011990", "ABCDE1234F"}, statement.PDFTools{}, d)
	if err != nil {
		t.Fatal(err)
	}
	if issues := ReconcileAsOf(f, reconcileDay); len(issues) != 0 {
		t.Fatalf("%v", issues)
	}
	n := f.Notes[0]
	if f.Broker != "nj" || n.ClientCode != "9990004321" || n.Investor != "ASHA TESTER" || n.ContractNo != "900123" {
		t.Fatalf("%+v", n)
	}
	// Docling must have been sent the unlocked copy, not the locked bytes.
	if bytes.Equal(sent, pdf) || !statement.IsPDF(sent) {
		t.Fatalf("docling got %d bytes (locked: %d)", len(sent), len(pdf))
	}
	if _, _, err := (statement.PDFTools{}).PDFText(context.Background(), sent, nil); err != nil {
		t.Fatalf("the copy docling got should open without a password: %v", err)
	}

	if _, err := ParsePDF(context.Background(), pdf, []string{"wrong"}, statement.PDFTools{}, d); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("wrong password: %v", err)
	}
}

// Without docling the text layer is all there is: it has no tables, so the error names docling.
func TestParsePDFWithoutDocling(t *testing.T) {
	needPoppler(t)
	_, err := ParsePDF(context.Background(), fixture(t, "nj_note.pdf"), nil, statement.PDFTools{}, nil)
	if err == nil || !strings.Contains(err.Error(), "docling is needed") {
		t.Fatalf("%v", err)
	}
}

func TestParsePDFDoclingFailure(t *testing.T) {
	needPoppler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer srv.Close()
	_, err := ParsePDF(context.Background(), fixture(t, "nj_note.pdf"), nil, statement.PDFTools{}, &statement.Docling{URL: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "docling") {
		t.Fatalf("%v", err)
	}
}
