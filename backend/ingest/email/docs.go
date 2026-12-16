package email

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/found"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest/brokermail"
	"github.com/kairavsheth/money-agent/backend/invtrack"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Emailed PDFs that are not statements, contract notes or a CAS are read as documents (package
// docread): named by rules or a cheap model, read by code where code can, else by Claude Haiku (or,
// for a backfill run's old mail, by the backfill processor), and sent where the same fact from any
// other source goes. The attachment's status becomes 'read' (a funds balance that checked an
// account: 'imported'), and pdf_document keeps what was found.

// maxDocTries bounds the attempts at a document whose model work keeps failing (a provider down).
const maxDocTries = 4

// docRuleKind names an attachment from its sender, subject and file name alone; "" when the rules
// can't tell.
func docRuleKind(a attachment) string {
	k, _ := docread.ClassifyRules(docread.Input{From: a.headerFrom, Subject: a.subject, FileName: a.fileName})
	return k
}

// readerText redacts a document's text for its group's reader: a statement keeps its balances.
func readerText(group, raw string) string {
	if docread.Statement(group) {
		return ingest.RedactNumbers(raw)
	}
	return ingest.Redact(raw)
}

// processDocument reads attachment a as a document. kind is what the rules said ("" when they
// couldn't tell), by who said it.
func (in *Intake) processDocument(ctx context.Context, a attachment, data []byte, passwords []string, hint, kind, by string, opt Options) error {
	if !statement.IsPDF(data) {
		return in.setStatus(ctx, a, "ignored", map[string]any{"reason": "not a statement, and not a PDF to read as a document"}, nil, nil)
	}
	text, _, err := in.Tools.PDFText(ctx, data, passwords)
	if errors.Is(err, statement.ErrLocked) {
		return in.fail(ctx, a, "locked", in.lockedReason(), hint)
	}
	if err != nil {
		return in.setStatus(ctx, a, "ignored", map[string]any{"reason": "couldn't read the PDF's text: " + err.Error()}, nil, nil)
	}
	raw := string(text)
	if strings.TrimSpace(strings.ReplaceAll(raw, "\f", "")) == "" {
		return in.setStatus(ctx, a, "ignored", map[string]any{"reason": "a scanned PDF with no text to read"}, nil, nil)
	}
	if kind == "" {
		if k, ok := docread.ClassifyRules(docread.Input{From: a.headerFrom, Subject: a.subject, FileName: a.fileName,
			Text: ingest.Redact(raw)}); ok {
			kind, by = k, "rules"
		}
	}
	doc := docread.Doc{AttachmentID: a.id, HouseholdID: a.household, MemberID: a.member, RawEventID: a.rawEvent,
		Kind: kind, ClassifiedBy: by}

	// What code reads, it reads.
	switch docread.GroupOf(kind) {
	case docread.GroupDividend:
		return in.docDividend(ctx, a, doc, raw)
	case docread.GroupBill:
		return in.docNotice(ctx, a, doc, raw, true)
	case docread.GroupPolicy:
		if n, ok := found.Read(a.headerFrom, ingest.Redact(a.subject+"\n"+raw), a.sentAt); ok && n.What == "deadline" {
			return in.docFound(ctx, a, doc, n, "code")
		}
	case docread.GroupFunds:
		if f, err := brokermail.ParseFunds(raw); err == nil {
			doc.ReadBy, doc.Facts, doc.Date = "code", f, &f.AsOf
			return in.checkFunds(ctx, a, data, *f, &doc)
		}
	}
	if kind != "" && !docread.Extracts(docread.GroupOf(kind)) {
		doc.Status = "kept"
		return in.docDone(ctx, a, doc)
	}

	// Model work: the backfill processor's answer for an old file of an external run, else the models.
	r, err := in.docModels(ctx, a, kind, raw)
	switch {
	case errors.Is(err, external.ErrPending):
		return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for the backfill processor", "document": kind}, nil, nil)
	case errors.Is(err, errNoModels):
		if kind == "" {
			return in.setStatus(ctx, a, "ignored", map[string]any{"reason": "not a statement (no model to name documents)"}, nil, nil)
		}
		doc.Status, doc.Note = "kept", "no model configured to read it"
		return in.docDone(ctx, a, doc)
	case errors.Is(err, router.ErrNoAnswer), errors.Is(err, router.ErrNeedsOwner):
		if a.attempts+1 < maxDocTries {
			return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting to be read as a document", "error": clipStr(err.Error(), 300)}, nil, nil)
		}
		if doc.Kind == "" {
			doc.Kind, doc.ClassifiedBy = docread.Other, "rules"
		}
		doc.Status, doc.Note = "failed", clipStr(err.Error(), 300)
		return in.docDone(ctx, a, doc)
	case err != nil:
		return err
	}
	doc.Kind, doc.ClassifiedBy, doc.ReadBy = r.kind, r.classifiedBy, r.readBy
	group := docread.GroupOf(r.kind)
	if r.reading == nil {
		doc.Status = "kept"
		if docread.Extracts(group) {
			doc.Status, doc.Note = "failed", r.note
		}
		return in.docDone(ctx, a, doc)
	}
	facts, err := docread.Parse(group, r.reading)
	if err != nil {
		doc.Status, doc.Note = "failed", clipStr(err.Error(), 300)
		return in.docDone(ctx, a, doc)
	}
	doc.Facts = facts
	switch f := facts.(type) {
	case docread.Purchase:
		doc.Status, doc.TotalPaise = "unmatched", f.TotalPaise
		if f.Date != nil {
			doc.Date = &f.Date.Time
		}
		if err := docread.Save(ctx, in.Sys, doc); err != nil {
			return err
		}
		if err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
			_, err := docread.MatchPurchases(ctx, tx, a.household, in.now())
			return err
		}); err != nil {
			return err
		}
		return in.docRead(ctx, a, doc)
	case docread.Funds:
		doc.Date = &f.AsOf.Time
		bf := brokermail.Funds{AsOf: f.AsOf.Time, ClosingPaise: f.ClosingPaise, ClientCode: f.ClientCode, Broker: f.Broker}
		return in.checkFunds(ctx, a, data, bf, &doc)
	case docread.PolicyDoc:
		if f.End != nil {
			doc.Date = &f.End.Time
		}
		if n, ok := policyNotice(r.kind, f, in.now()); ok {
			return in.docFound(ctx, a, doc, n, r.readBy)
		}
		doc.Status = "read"
		return in.docDone(ctx, a, doc)
	case docread.TradeList:
		doc.Status = "read"
		if len(f.Trades) > 0 {
			doc.Date = &f.Trades[0].Date.Time
		}
		return in.docDone(ctx, a, doc)
	default:
		doc.Status = "read"
		return in.docDone(ctx, a, doc)
	}
}

// docDone saves the document and marks the attachment read.
func (in *Intake) docDone(ctx context.Context, a attachment, doc docread.Doc) error {
	if err := docread.Save(ctx, in.Sys, doc); err != nil {
		return err
	}
	return in.docRead(ctx, a, doc)
}

func (in *Intake) docRead(ctx context.Context, a attachment, doc docread.Doc) error {
	detail := map[string]any{"document": doc.Kind, "status": doc.Status}
	if doc.ReadBy != "" {
		detail["read_by"] = doc.ReadBy
	}
	if doc.Note != "" {
		detail["reason"] = doc.Note
	}
	if err := in.setStatus(ctx, a, "read", detail, nil, nil); err != nil {
		return err
	}
	// Anything the member was asked about this file (a "couldn't read" card) is settled.
	_, err := in.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND dedupe_key LIKE $2`, a.household, fmt.Sprintf("email_att:%d:%%", a.id))
	return err
}

// docDividend reads a registrar's dividend intimation in code (the same reader as dividend mail and
// SMS) and hands it to the dividend tracker. No model: the gross, TDS and net it gives are booked
// once the bank credit agrees.
func (in *Intake) docDividend(ctx context.Context, a attachment, doc docread.Doc, raw string) error {
	n, ok := invtrack.Read(a.headerFrom, ingest.Redact(a.subject+"\n"+raw), a.sentAt.In(invtrack.IST))
	if !ok || (n.Kind != invtrack.DividendPaid && n.Kind != invtrack.DividendDeclared) || (n.Kind == invtrack.DividendPaid && n.Paise <= 0) ||
		(n.Kind == invtrack.DividendDeclared && n.RecordDate == nil) {
		doc.Status, doc.Note = "kept", "no dividend amount the reader could take"
		return in.docDone(ctx, a, doc)
	}
	if err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
		return invtrack.Keep(ctx, tx, a.household, a.member, a.rawEvent, n, a.sentAt)
	}); err != nil {
		return err
	}
	doc.Status, doc.ReadBy, doc.Facts, doc.TotalPaise = "read", "code", n, n.Paise
	return in.docDone(ctx, a, doc)
}

// docNotice reads a bill in code (the reader bill mail and SMS go through) for the bills tracker.
func (in *Intake) docNotice(ctx context.Context, a attachment, doc docread.Doc, raw string, bill bool) error {
	n, ok := found.Read(a.headerFrom, ingest.Redact(a.subject+"\n"+raw), a.sentAt)
	if !ok || (bill && n.What != "bill") {
		doc.Status, doc.Note = "kept", "no bill the reader could take"
		return in.docDone(ctx, a, doc)
	}
	return in.docFound(ctx, a, doc, n, "code")
}

// docFound files a bill or deadline notice found in a document; a found_notice card asks who pays it
// or takes care of it unless one is tracked already.
func (in *Intake) docFound(ctx context.Context, a attachment, doc docread.Doc, n found.Notice, by string) error {
	var res found.Result
	if err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
		return found.KeepAs(ctx, tx, a.household, a.rawEvent, a.member, fmt.Sprintf("att:%d", a.id), n, in.now(), &res)
	}); err != nil {
		return err
	}
	doc.Status, doc.ReadBy = "read", by
	if doc.Facts == nil {
		doc.Facts = n
	}
	if n.DueOn != nil && doc.Date == nil {
		doc.Date = n.DueOn
	}
	doc.TotalPaise = n.AmountPaise
	return in.docDone(ctx, a, doc)
}

// policyNotice turns a policy or deposit reading into a deadline: its end date while still ahead.
func policyNotice(kind string, p docread.PolicyDoc, now time.Time) (found.Notice, bool) {
	if p.End == nil || p.Event == "matured" || !p.End.After(now) {
		return found.Notice{}, false
	}
	issuer := strings.ToLower(strings.Join(strings.Fields(p.Issuer), ""))
	if len(issuer) > 30 {
		issuer = issuer[:30]
	}
	n := found.Notice{What: "deadline", Kind: "insurance_renewal", Key: "policy:" + issuer, AccountRef: p.Ref4,
		AmountPaise: p.PremiumPaise, DueOn: &p.End.Time, Recurrence: "yearly"}
	label := strings.TrimSpace(p.Issuer + " " + p.Product)
	switch {
	case kind == docread.FDAdvice || p.Kind == "fd":
		n.Kind, n.Key, n.Recurrence, n.AmountPaise = "fd_maturity", "fd:"+issuer, "none", 0
		label = strings.TrimSpace(p.Issuer + " fixed deposit")
	case p.Kind == "motor":
		n.Kind = "vehicle_insurance"
	case p.Kind == "life":
		n.Kind = "insurance_premium"
	}
	if label == "" {
		label = "Insurance policy"
	}
	n.Label = clipStr(label, 120)
	return n, true
}

// ---- Model work ----

var errNoModels = errors.New("no models to read documents")

// docReading is what the models or the processor said.
type docReading struct {
	kind, classifiedBy, readBy string
	reading                    json.RawMessage // nil: nothing to read for the kind, or it couldn't be read (note)
	note                       string
}

// DocSubject names an attachment in external_item for pdf_read.
func DocSubject(attachmentID int64) string { return fmt.Sprintf("email_att:%d", attachmentID) }

// DocItem is what the backfill processor sees of a document.
type DocItem struct {
	Kind     string    `json:"kind,omitempty"` // what the rules named it; "" to name it
	From     string    `json:"from"`
	Subject  string    `json:"subject"`
	FileName string    `json:"file_name"`
	Date     time.Time `json:"date"`
	Text     string    `json:"text"` // redacted: a broker ledger or exchange balance report keeps its balances
}

// DocAnswer is the processor's answer: the kind, and the reading its schema describes (null when the
// kind isn't read).
type DocAnswer struct {
	Kind    string          `json:"kind"`
	Reading json.RawMessage `json:"reading"`
}

// DocInstructions tell the processor what to send back for a pdf_read item.
func DocInstructions() string {
	var b strings.Builder
	b.WriteString(`Each item is an emailed PDF that isn't a bank or card statement, contract note or CAS, with the ` +
		`redacted text of its pages. First name its kind (` + docread.ClassifyInstructions + `). When the item ` +
		`already has a kind, keep it unless it is plainly wrong. Then, for these kinds, read it as the schema for ` +
		`its group says (every amount, date and reference is checked against the text):` + "\n")
	for _, g := range []string{docread.GroupPurchase, docread.GroupFunds, docread.GroupTrades, docread.GroupPolicy, docread.GroupTax} {
		var kinds []string
		for _, k := range docread.All {
			if docread.GroupOf(k) == g {
				kinds = append(kinds, k)
			}
		}
		fmt.Fprintf(&b, "\n%s (%s): %s\nSchema: %s\n", g, strings.Join(kinds, ", "), docread.Instructions[g], docread.Schemas[g])
	}
	b.WriteString("\nOther kinds: reading is null.")
	return b.String()
}

// docModels gets a document's kind and reading. kind "" asks for the kind too.
func (in *Intake) docModels(ctx context.Context, a attachment, kind, raw string) (docReading, error) {
	lane, err := external.Open(ctx, in.Sys, a.household)
	if err != nil {
		return docReading{}, err
	}
	it, err := external.BySubject(ctx, in.Sys, a.household, external.KindDoc, DocSubject(a.id))
	if err != nil {
		return docReading{}, err
	}
	if it != nil {
		switch it.State {
		case external.StateAnswered, external.StateApplied:
			var ans DocAnswer
			if err := json.Unmarshal(it.Answer, &ans); err != nil {
				return docReading{}, err
			}
			if err := external.SetState(ctx, in.Sys, it.ID, external.StateApplied, nil, "", in.now()); err != nil {
				return docReading{}, err
			}
			by := "processor"
			if kind != "" && ans.Kind == kind {
				by = "rules"
			}
			r := docReading{kind: ans.Kind, classifiedBy: by, readBy: "processor"}
			if len(ans.Reading) > 0 && string(ans.Reading) != "null" {
				r.reading = ans.Reading
			}
			return r, nil
		case external.StatePending:
			if lane != nil {
				// Rebuilt each pass, so a waiting item picks up reader fixes (e.g. what redaction keeps).
				return docReading{}, in.enqueueDoc(ctx, a, lane, kind, raw)
			}
		}
		// released or dropped: the models read it
	} else if lane.Takes(a.sentAt) {
		return docReading{}, in.enqueueDoc(ctx, a, lane, kind, raw)
	}
	if in.Docs == nil {
		return docReading{}, errNoModels
	}
	subject := fmt.Sprintf("email_att:%d", a.id)
	r := docReading{kind: kind, classifiedBy: "rules"}
	if kind == "" {
		in0 := docread.Input{From: a.headerFrom, Subject: a.subject, FileName: a.fileName, Text: ingest.Redact(raw)}
		if r.kind, err = in.Docs.Classify(ctx, a.household, subject, in0); err != nil {
			return r, err
		}
		r.classifiedBy = "model"
	}
	group := docread.GroupOf(r.kind)
	if !docread.Extracts(group) {
		return r, nil
	}
	in1 := docread.Input{From: a.headerFrom, Subject: a.subject, FileName: a.fileName, Text: readerText(group, raw), Mailed: a.sentAt}
	r.reading, r.readBy, err = in.Docs.Extract(ctx, a.household, subject, group, in1)
	return r, err
}

// CheckDocAnswer checks a pdf_read answer against its item: a known kind, and a reading that passes
// its group's schema and literal checks on the text the processor was given.
func CheckDocAnswer(cfg *router.Config, it external.Item, raw json.RawMessage) (DocAnswer, bool, error) {
	var probe struct {
		GiveUp bool `json:"give_up"`
	}
	_ = json.Unmarshal(raw, &probe)
	if probe.GiveUp {
		return DocAnswer{}, true, nil
	}
	var ans DocAnswer
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ans); err != nil {
		return ans, false, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	if !docread.Valid(ans.Kind) {
		return ans, false, fmt.Errorf("%w: unknown kind %q", external.ErrInvalid, ans.Kind)
	}
	group := docread.GroupOf(ans.Kind)
	hasReading := len(ans.Reading) > 0 && string(ans.Reading) != "null"
	if !docread.Extracts(group) {
		ans.Reading = nil
		return ans, false, nil
	}
	if !hasReading {
		return ans, false, fmt.Errorf("%w: a %s needs a reading", external.ErrInvalid, ans.Kind)
	}
	var item DocItem
	if err := json.Unmarshal(it.Input, &item); err != nil {
		return ans, false, err
	}
	input := docread.ExtractText(group, docread.Input{From: item.From, Subject: item.Subject, FileName: item.FileName, Text: item.Text,
		Mailed: item.Date})
	if err := router.CheckOutput(cfg, "pdf_extract", docread.Schemas[group], input, ans.Reading); err != nil {
		return ans, false, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	if _, err := docread.Parse(group, ans.Reading); err != nil {
		return ans, false, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	return ans, false, nil
}

// ApplyDoc files the processor's answer: the attachment goes to the front of the queue and the next
// /tick reads it with the answer. A give-up hands the file to the models.
func ApplyDoc(ctx context.Context, q db.Q, cfg *router.Config, it external.Item, raw json.RawMessage, now time.Time) (string, error) {
	ans, giveUp, err := CheckDocAnswer(cfg, it, raw)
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

// DocFollowUp matches read invoices to payments that came in since, and checks exchange trade
// confirmations against contract notes, for every household with documents. /tick runs it after
// the pending attachments.
func (in *Intake) DocFollowUp(ctx context.Context) (map[string]any, error) {
	rows, err := in.Sys.Query(ctx, `SELECT DISTINCT household_id FROM pdf_document WHERE status IN ('unmatched','ambiguous','read')`)
	if err != nil {
		return nil, err
	}
	hhs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	var matched, unconfirmed int
	for _, hh := range hhs {
		err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
			ms, err := docread.MatchPurchases(ctx, tx, hh, in.now())
			if err != nil {
				return err
			}
			ts, err := docread.CheckTrades(ctx, tx, hh, in.now())
			matched += ms.Matched
			unconfirmed += ts.Unconfirmed
			return err
		})
		if err != nil {
			return out, fmt.Errorf("documents, household %d: %w", hh, err)
		}
	}
	out["invoices_matched"], out["trade_lists_unconfirmed"] = matched, unconfirmed
	return out, nil
}

func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// enqueueDoc sets a document aside for the backfill processor, with its redacted text.
func (in *Intake) enqueueDoc(ctx context.Context, a attachment, lane *external.Lane, kind, raw string) error {
	group := docread.GroupOf(kind)
	if kind == "" && docread.FromAny(a.headerFrom, docread.MarketSenders) {
		group = docread.GroupFunds // a market sender's unnamed report may be a ledger: keep its balances
	}
	item := DocItem{Kind: kind, From: a.headerFrom, Subject: a.subject, FileName: a.fileName, Date: a.sentAt,
		Text: docread.ReaderText(group, readerText(group, raw))}
	if err := external.Enqueue(ctx, in.Sys, a.household, lane, external.KindDoc, DocSubject(a.id), item, external.Hash(item)); err != nil {
		return err
	}
	return external.ErrPending
}
