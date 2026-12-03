package contractnote

import (
	"regexp"
	"strings"
)

// Recovering client and contract metadata from a contract-note PDF's text layer (poppler's
// pdftotext). This complements the docling Markdown: docling preserves the tables (trades and
// charges) but can scramble loose label/value lines, whereas the raw text layer keeps
// "Label : value" on one line, so the two sources together resolve metadata that either alone would
// miss. The trades and charges themselves always come from the Markdown tables, never from here.

// textLabels are the label suffixes (lowercase) the text before the colon must end with, longest
// first so "name of the client" is preferred over "name".
var textLabels = []struct {
	label string
	field field
}{
	{"name of the client", fieldInvestor},
	{"ucc & client code", fieldClientCode},
	{"unique client code", fieldClientCode},
	{"client code", fieldClientCode},
	{"contract note no", fieldContractNo},
	{"trade date", fieldTradeDate},
	{"pan of client", fieldPAN},
}

// wideGap splits a layout-mode line into its columns. pdftotext -layout puts text that sits side by
// side in the PDF on one line separated by runs of spaces ("Name of the Client : A B    Trade Date :
// 25/08/2025"), where a plain text extractor gives one pair per line.
var wideGap = regexp.MustCompile(`\s{3,}`)

// metaFromTextLayer reads what the text layer resolves. Every field is best effort and set only
// when a "Label : value" line (or a value glued in front of the label, "328252CONTRACT NOTE NO :")
// yields a shape-valid value; nothing is guessed.
func metaFromTextLayer(text string) mdMeta {
	meta := mdMeta{broker: brokerFromText(text)}
	for _, line := range strings.Split(text, "\n") {
		scanLabels(line, &meta)
		// A layout-mode line may hold several columns; read each on its own too.
		if cols := wideGap.Split(strings.TrimSpace(line), -1); len(cols) > 1 {
			for _, c := range cols {
				scanLabels(c, &meta)
			}
		}
	}
	return meta
}

// scanLabels applies every label found on one line. Only a colon-bearing line carries a label, so
// the line splits on its first colon.
func scanLabels(line string, meta *mdMeta) {
	before, after, ok := strings.Cut(line, ":")
	if !ok {
		return
	}
	beforeTrim := strings.TrimRight(before, " \t\r")
	beforeLower := strings.ToLower(beforeTrim)
	after = strings.TrimSpace(after)
	for _, l := range textLabels {
		if !strings.HasSuffix(beforeLower, l.label) || len(beforeTrim) < len(l.label) {
			continue
		}
		// The value is after the colon or, when glued in front of the label, the text before it.
		value := after
		if value == "" {
			value = strings.TrimSpace(beforeTrim[:len(beforeTrim)-len(l.label)])
		}
		applyText(meta, l.field, value)
	}
}

func applyText(meta *mdMeta, f field, v string) {
	v = strings.TrimSpace(v)
	if v == "" || meta.has(f) || !fieldShapeOK(f, v) {
		return
	}
	meta.set(f, v)
}
