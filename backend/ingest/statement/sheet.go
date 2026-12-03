package statement

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shakinm/xlsReader/xls"
	"github.com/xuri/excelize/v2"
	"golang.org/x/net/html"
)

// Text turns a statement file into text for Parse. A workbook (.xlsx, or legacy .xls) becomes one
// tab-separated line per row of its fullest sheet, the way tally-integration flattens workbooks before
// the same parser. Banks that export an HTML table under an .xls name are flattened the same way.
// Anything else is returned as it is. Dates become yyyy-mm-dd, so a workbook's display format (often
// US month-first) never decides the day.
func Text(data []byte) ([]byte, error) {
	var grid [][]string
	var err error
	switch {
	case bytes.HasPrefix(data, []byte{0xD0, 0xCF, 0x11, 0xE0}):
		grid, err = xlsGrid(data)
	case bytes.HasPrefix(data, []byte("PK\x03\x04")):
		grid, err = xlsxGrid(data)
	case looksLikeHTML(data):
		grid = htmlGrid(data)
	default:
		return data, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: unreadable workbook: %v", ErrNotAStatement, err)
	}
	// Pad to a rectangle: readers drop trailing empty cells, and the table is found by its width.
	width := 0
	for _, row := range grid {
		width = max(width, len(row))
	}
	var b bytes.Buffer
	for _, row := range grid {
		for len(row) < width {
			row = append(row, "")
		}
		for i, c := range row {
			if i > 0 {
				b.WriteByte('\t')
			}
			b.WriteString(strings.TrimSpace(strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(c)))
		}
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// ParseFile is Parse for any supported file: text, .xlsx, .xls or an HTML table.
func ParseFile(data []byte) (*Statement, error) {
	text, err := Text(data)
	if err != nil {
		return nil, err
	}
	return Parse(text)
}

// fullest picks the sheet with the most non-empty cells.
func fullest(sheets [][][]string) [][]string {
	var best [][]string
	bestN := -1
	for _, s := range sheets {
		n := 0
		for _, r := range s {
			for _, c := range r {
				if strings.TrimSpace(c) != "" {
					n++
				}
			}
		}
		if n > bestN {
			best, bestN = s, n
		}
	}
	return best
}

func isoDate(t time.Time) string { return t.Format("2006-01-02") }

// number renders a numeric cell without float noise: money is rounded to paise.
func number(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(math.Round(f*100)/100, 'f', -1, 64)
}

func xlsxGrid(data []byte) ([][]string, error) {
	f, err := excelize.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var sheets [][][]string
	for _, name := range f.GetSheetList() {
		shown, err := f.GetRows(name)
		if err != nil {
			return nil, err
		}
		raw, err := f.GetRows(name, excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, err
		}
		// A date cell is stored as a serial number and shown through its format: keep the shown value
		// unless it is a date, which is rebuilt from the serial.
		for i, row := range shown {
			for j, v := range row {
				if i >= len(raw) || j >= len(raw[i]) || raw[i][j] == v || !(dateLike(v) || timeShown.MatchString(v)) {
					continue
				}
				if serial, err := strconv.ParseFloat(raw[i][j], 64); err == nil {
					if t, err := excelize.ExcelDateToTime(serial, false); err == nil {
						row[j] = isoDate(t)
					}
				}
			}
		}
		sheets = append(sheets, shown)
	}
	return fullest(sheets), nil
}

var timeShown = regexp.MustCompile(`\d{1,2}:\d{2}`)

func xlsGrid(data []byte) (grid [][]string, err error) {
	// The legacy reader panics on some malformed files.
	defer func() {
		if r := recover(); r != nil {
			grid, err = nil, fmt.Errorf("legacy .xls reader: %v", r)
		}
	}()
	wb, err := xls.OpenReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var sheets [][][]string
	for si := 0; si < wb.GetNumberSheets(); si++ {
		sh, err := wb.GetSheet(si)
		if err != nil {
			return nil, err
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
				cells = append(cells, xlsCell(&wb, c.GetType(), c))
			}
			rows = append(rows, cells)
		}
		sheets = append(sheets, rows)
	}
	return fullest(sheets), nil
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
			return isoDate(t)
		}
	}
	return number(c.GetFloat64())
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
	return customDateFormat(f.String())
}

var quotedOrBracketed = regexp.MustCompile(`"[^"]*"|\[[^\]]*\]|\\.`)

func customDateFormat(code string) bool {
	c := strings.ToLower(quotedOrBracketed.ReplaceAllString(code, ""))
	return strings.ContainsAny(c, "dy") && !strings.ContainsAny(c, "#0")
}

func looksLikeHTML(data []byte) bool {
	head := bytes.ToLower(data[:min(len(data), 4096)])
	return bytes.Contains(head, []byte("<table")) || bytes.Contains(head, []byte("<html"))
}

// htmlGrid lists the rows of every table in document order (metadata often sits in its own table
// above the transactions). A row holding a nested table is skipped; the nested rows are listed.
func htmlGrid(data []byte) [][]string {
	doc, err := html.Parse(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	var rows [][]string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "tr" && !hasDescendant(n, "table") {
			var cells []string
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (c.Data == "td" || c.Data == "th") {
					cells = append(cells, strings.Join(strings.Fields(textOf(c)), " "))
				}
			}
			rows = append(rows, cells)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return rows
}

func hasDescendant(n *html.Node, tag string) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if (c.Type == html.ElementNode && c.Data == tag) || hasDescendant(c, tag) {
			return true
		}
	}
	return false
}

func textOf(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(textOf(c))
		b.WriteByte(' ')
	}
	return b.String()
}
