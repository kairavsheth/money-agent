package contractnote

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/shakinm/xlsReader/xls"
	"github.com/xuri/excelize/v2"
)

// Reading a workbook (.xlsx, legacy .xls) or CSV into plain string grids so the sheet parser stays
// format-agnostic. A number keeps the shape the document printed (no scientific notation, integers
// without a trailing ".0"), and a date cell becomes ISO yyyy-mm-dd so the workbook's display format
// (often US month-first) never decides the day.

// sheet is one worksheet as a grid of trimmed strings.
type sheet struct {
	Name string
	Rows [][]string
}

func readSheets(name string, data []byte) ([]sheet, error) {
	switch {
	case bytes.HasPrefix(data, []byte{0xD0, 0xCF, 0x11, 0xE0}):
		return readXLS(data)
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		return readXLSX(data)
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".xls" || ext == ".xlsx" {
		return nil, fmt.Errorf("%s: cannot read workbook: not an Excel file", name)
	}
	return readCSV(name, data)
}

func readCSV(name string, data []byte) ([]sheet, error) {
	r := csv.NewReader(strings.NewReader(strings.ToValidUTF8(string(data), "�")))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	if strings.EqualFold(filepath.Ext(name), ".tsv") {
		r.Comma = '\t'
	}
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	rows := make([][]string, len(recs))
	for i, rec := range recs {
		rows[i] = make([]string, len(rec))
		for j, c := range rec {
			rows[i][j] = strings.TrimSpace(c)
		}
	}
	stem := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	if stem == "" {
		stem = "csv"
	}
	return []sheet{{Name: stem, Rows: rows}}, nil
}

var dateShown = regexp.MustCompile(`^\d{1,4}[-/.]\d{1,2}[-/.]\d{2,4}|^\d{1,2}[- ][A-Za-z]{3}[- ]\d{2,4}|\d{1,2}:\d{2}`)

func readXLSX(data []byte) ([]sheet, error) {
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot read workbook: %w", err)
	}
	defer f.Close()
	var out []sheet
	for _, name := range f.GetSheetList() {
		shown, err := f.GetRows(name)
		if err != nil {
			return nil, fmt.Errorf("sheet %s: %w", name, err)
		}
		raw, err := f.GetRows(name, excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, fmt.Errorf("sheet %s: %w", name, err)
		}
		rows := make([][]string, len(raw))
		for i, row := range raw {
			rows[i] = make([]string, len(row))
			for j, v := range row {
				rows[i][j] = xlsxCell(f, name, i, j, v, cellShown(shown, i, j))
			}
		}
		out = append(out, sheet{Name: name, Rows: rows})
	}
	return out, nil
}

func cellShown(shown [][]string, i, j int) string {
	if i < len(shown) && j < len(shown[i]) {
		return shown[i][j]
	}
	return ""
}

// xlsxCell renders one cell. A date is stored as a serial number and shown through its format, so a
// numeric cell whose shown text looks like a date is rebuilt from the serial. Any other number is
// printed from its raw value, and a text cell is trimmed.
func xlsxCell(f *excelize.File, sheetName string, i, j int, raw, shown string) string {
	axis, err := excelize.CoordinatesToCellName(j+1, i+1)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	if typ, _ := f.GetCellType(sheetName, axis); typ != excelize.CellTypeNumber && typ != excelize.CellTypeUnset {
		return strings.TrimSpace(raw)
	}
	serial, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	if shown != raw && dateShown.MatchString(shown) {
		if t, err := excelize.ExcelDateToTime(serial, false); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return formatNumber(serial)
}

// formatNumber formats a float the way the document printed it: integers plainly, decimals without
// float noise (up to 6 decimals, trailing zeros trimmed). It is for display text only; figures are
// parsed back from the text with integer arithmetic.
func formatNumber(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	s := strconv.FormatFloat(f, 'f', 6, 64)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

func readXLS(data []byte) (out []sheet, err error) {
	// The legacy reader panics on some malformed files.
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("cannot read workbook: legacy .xls reader: %v", r)
		}
	}()
	wb, err := xls.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot read workbook: %w", err)
	}
	for si := 0; si < wb.GetNumberSheets(); si++ {
		sh, err := wb.GetSheet(si)
		if err != nil {
			return nil, fmt.Errorf("sheet %d: %w", si, err)
		}
		var rows [][]string
		for ri := 0; ri < sh.GetNumberRows(); ri++ {
			r, err := sh.GetRow(ri)
			if err != nil {
				rows = append(rows, nil)
				continue
			}
			var cells []string
			for _, c := range r.GetCols() {
				cells = append(cells, strings.TrimSpace(xlsCell(&wb, c.GetType(), c)))
			}
			rows = append(rows, cells)
		}
		out = append(out, sheet{Name: sh.GetName(), Rows: rows})
	}
	if len(out) == 0 {
		return nil, errors.New("cannot read workbook: no sheets")
	}
	return out, nil
}

type xlsCellData interface {
	GetString() string
	GetFloat64() float64
	GetXFIndex() int
}

func xlsCell(wb *xls.Workbook, typ string, c xlsCellData) string {
	if typ != "*record.Number" && typ != "*record.Rk" {
		return c.GetString()
	}
	xf := wb.GetXFbyIndex(c.GetXFIndex())
	idx := xf.GetFormatIndex()
	if xlsDateFormat(idx, wb) {
		if t, err := excelize.ExcelDateToTime(c.GetFloat64(), false); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return formatNumber(c.GetFloat64())
}

// xlsDateFormat: Excel's built-in date and time formats, or a custom format made of date tokens.
func xlsDateFormat(idx int, wb *xls.Workbook) bool {
	switch {
	case idx >= 14 && idx <= 22, idx >= 27 && idx <= 36, idx >= 45 && idx <= 47, idx >= 50 && idx <= 58:
		return true
	case idx < 164:
		return false
	}
	f := wb.GetFormatByIndex(idx)
	c := strings.ToLower(quotedOrBracketed.ReplaceAllString(f.String(), ""))
	return strings.ContainsAny(c, "dy") && !strings.ContainsAny(c, "#0")
}

var quotedOrBracketed = regexp.MustCompile(`"[^"]*"|\[[^\]]*\]|\\.`)

// Sheet is one worksheet of a broker file as a grid of trimmed strings; date cells are ISO.
type Sheet = sheet

// ReadSheets reads a csv, tsv, .xlsx or .xls file into its worksheets.
func ReadSheets(name string, data []byte) ([]Sheet, error) { return readSheets(name, data) }
