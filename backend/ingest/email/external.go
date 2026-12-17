package email

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

// While a backfill run's processing is external, a statement or contract note that docling would
// read is read by the backfill processor instead (Kairav 2026-12-15): it gets the PDF's text layer,
// account and card numbers masked to their last 4 digits, and answers with the tables as Markdown.
// The answer goes through the same parsers and checks as docling's output; a reading that doesn't
// add up fails like docling's would. A released item falls back to docling.

// PDFSubject names an attachment in external_item.
func PDFSubject(attachmentID int64) string { return fmt.Sprintf("email_att:%d", attachmentID) }

// PDFItem is what the backfill processor sees of a file.
type PDFItem struct {
	Document string    `json:"document"` // "statement", "contract note"
	From     string    `json:"from"`
	Subject  string    `json:"subject"`
	FileName string    `json:"file_name"`
	Date     time.Time `json:"date"`
	Text     string    `json:"text"` // pdftotext -layout, numbers masked
}

// PDFAnswer is the processor's reading.
type PDFAnswer struct {
	Markdown string `json:"markdown"`
}

// PDFInstructions tell the processor what to send back.
const PDFInstructions = `The item is the text layer (pdftotext -layout) of a PDF an institution emailed: a bank or card ` +
	`statement, or a broker's contract note. Rewrite it as GitHub-flavored Markdown, the way a PDF-to-Markdown ` +
	`converter would. Every table becomes a pipe table with its header row; keep every row, in order, with dates, ` +
	`descriptions, amounts, Dr/Cr marks and balances exactly as printed (never compute, round or reformat a ` +
	`number). Label lines outside tables ("Statement Period : ...", "Opening Balance ...", "Trade Date", "Client ` +
	`Code") stay as plain lines. Leave out page headers and footers repeated on every page, and marketing text. ` +
	`Masked numbers such as XX1234 stay as they are. If the text is not a statement or contract note, answer with ` +
	`{"give_up": true}.`

// CheckPDFAnswer parses an answer.
func CheckPDFAnswer(raw json.RawMessage) (PDFAnswer, bool, error) {
	var probe struct {
		GiveUp bool `json:"give_up"`
	}
	_ = json.Unmarshal(raw, &probe)
	if probe.GiveUp {
		return PDFAnswer{}, true, nil
	}
	var a PDFAnswer
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, false, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	if !strings.Contains(a.Markdown, "|") {
		return a, false, fmt.Errorf("%w: the markdown has no table", external.ErrInvalid)
	}
	return a, false, nil
}

// converter picks what reads a PDF's tables for attachment a. With an external run open for mail
// of the attachment's date it is the processor's answer: when there is none yet the file is set
// aside (waiting). Otherwise, or when the item was handed back, docling.
func (in *Intake) converter(ctx context.Context, a attachment, data []byte, passwords []string) (*statement.Docling, bool, error) {
	lane, err := external.Open(ctx, in.Sys, a.household)
	if err != nil {
		return nil, false, err
	}
	it, err := external.BySubject(ctx, in.Sys, a.household, external.KindPDF, PDFSubject(a.id))
	if err != nil {
		return nil, false, err
	}
	if it != nil {
		switch it.State {
		case external.StateAnswered, external.StateApplied:
			var ans PDFAnswer
			if err := json.Unmarshal(it.Answer, &ans); err != nil {
				return nil, false, err
			}
			if err := external.SetState(ctx, in.Sys, it.ID, external.StateApplied, nil, "", in.now()); err != nil {
				return nil, false, err
			}
			md := []byte(ans.Markdown)
			return &statement.Docling{Convert: func(context.Context, []byte) ([]byte, error) { return md, nil }}, false, nil
		case external.StatePending:
			if lane == nil {
				return in.Docling, false, nil
			}
			// Still waiting: rebuild the input below, so a change to the redaction reaches the
			// processor (an unchanged hash leaves the item as it is).
		default:
			return in.Docling, false, nil // released or dropped: docling reads it
		}
	} else if !lane.Takes(a.sentAt) {
		return in.Docling, false, nil
	}
	text, _, err := in.Tools.PDFText(ctx, data, passwords)
	if err != nil {
		if errors.Is(err, statement.ErrLocked) {
			return in.Docling, false, nil // the reader reports it locked
		}
		return nil, false, err
	}
	item := PDFItem{Document: "statement", From: a.headerFrom, Subject: a.subject, FileName: a.fileName, Date: a.sentAt,
		Text: ingest.RedactNumbers(string(text))}
	if a.doc != "" {
		item.Document = a.doc
	}
	if err := external.Enqueue(ctx, in.Sys, a.household, lane, external.KindPDF, PDFSubject(a.id), item,
		external.Hash(item)); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}

// askReader hands a statement whose readings don't add up to the backfill processor, whether or not
// a backfill run is open. It reports false when the processor has already answered (its reading
// was the one tried) or handed the file back: nothing is left to try.
func (in *Intake) askReader(ctx context.Context, a attachment, data []byte, passwords []string) (bool, error) {
	it, err := external.BySubject(ctx, in.Sys, a.household, external.KindPDF, PDFSubject(a.id))
	if err != nil {
		return false, err
	}
	if it != nil && it.State != external.StatePending {
		return false, nil
	}
	text, _, err := in.Tools.PDFText(ctx, data, passwords)
	if err != nil {
		if errors.Is(err, statement.ErrLocked) {
			return false, nil
		}
		return false, err
	}
	lane, err := external.Open(ctx, in.Sys, a.household)
	if err != nil {
		return false, err
	}
	item := PDFItem{Document: "statement", From: a.headerFrom, Subject: a.subject, FileName: a.fileName, Date: a.sentAt,
		Text: ingest.RedactNumbers(string(text))}
	if a.doc != "" {
		item.Document = a.doc
	}
	return true, external.Enqueue(ctx, in.Sys, a.household, lane, external.KindPDF, PDFSubject(a.id), item, external.Hash(item))
}

// ApplyPDF files the processor's answer: the attachment goes to the front of the queue and the next
// /tick reads it with the answer. A give-up hands the file back to docling.
func ApplyPDF(ctx context.Context, q db.Q, it external.Item, raw json.RawMessage, now time.Time) (string, error) {
	ans, giveUp, err := CheckPDFAnswer(raw)
	if err != nil {
		return "", err
	}
	state, status := external.StateAnswered, "answered"
	if giveUp {
		state, status = external.StateReleased, "skipped"
	} else {
		raw, _ = json.Marshal(ans)
	}
	if err := external.SetState(ctx, q, it.ID, state, raw, "", now); err != nil {
		return "", err
	}
	var id int64
	if _, err := fmt.Sscanf(it.Subject, "email_att:%d", &id); err != nil {
		return "", err
	}
	_, err = q.Exec(ctx, `UPDATE email_attachment SET last_attempt_at = NULL WHERE household_id = $1 AND id = $2 AND status = 'pending'`,
		it.HouseholdID, id)
	return status, err
}
