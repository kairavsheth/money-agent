package contractnote

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

// ParsePDF reads a contract-note PDF, locked or not. The text layer comes from poppler through
// tools.PDFText, which tries each password in turn: brokers lock their notes with a password built
// from the client's PAN or date of birth. The tables then come from docling's Markdown of the
// unlocked copy, and ParseMarkdown merges in the text layer's metadata (docling keeps tables but can
// scramble loose label lines; the text layer keeps "Label : value" on one line).
//
// When d is nil the text layer itself is tried as Markdown-ish text, which works only when it
// happens to carry pipe tables; otherwise the error says docling is needed.
func ParsePDF(ctx context.Context, data []byte, passwords []string, tools statement.PDFTools, d *statement.Docling) (*File, error) {
	text, pw, err := tools.PDFText(ctx, data, passwords)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(text))) == 0 {
		return nil, errors.New("the PDF has no extractable text (a scanned image is not supported)")
	}
	if d == nil {
		f, err := ParseMarkdown(text, text)
		if err != nil {
			return nil, fmt.Errorf("docling is needed to read this PDF's tables, and none is configured (the text layer alone did not parse: %w)", err)
		}
		return f, nil
	}
	plain, err := tools.Unlock(ctx, data, pw)
	if err != nil {
		return nil, fmt.Errorf("unlocking the PDF for docling: %w", err)
	}
	md, err := d.Markdown(ctx, plain)
	if err != nil {
		return nil, err
	}
	return ParseMarkdown(md, text)
}
