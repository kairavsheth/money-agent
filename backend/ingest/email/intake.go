// Package email stores the money mail that the Gmail sync (package gmail) picked out of a member's
// mailbox, and imports any statement it carries.
//
// Every email becomes one raw_event (source 'email') holding its redacted subject and text, and its
// raw bytes go to R2 under mail/raw/<sha256>.eml. Attachments that may be statements (PDF, usually
// password-protected, or CSV/Excel as a fallback) are stored under mail/att/<sha256> and read with
// ingest.ReadStatement, using passwords built from the email's own hint ("your date of birth in
// DDMMYYYY", "your PAN in capitals") and the household's stored details, the recipient member's
// first. The statement is imported into the registry account whose last four digits it prints. When
// the password, the account or the layout can't be worked out, an inbox item asks the member; the
// attachment can then be imported with POST /email/attachments/{id}/import.
//
// /tick finishes attachments left for docling or waiting for a member's details (ProcessPending).
package email

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/storage"
)

// MaxSize is the largest message read; Gmail stops at 25 MB.
const MaxSize = 26 << 20

var (
	ErrNotFound = errors.New("attachment not found")
	ErrNotEmail = errors.New("not an email")
)

// Store is where raw mail and attachments live (R2, or a directory in development).
type Store interface {
	storage.Store
	storage.Reader
}

type Intake struct {
	Sys        *pgxpool.Pool // owner role: routes, raw events, attachment state
	App        *pgxpool.Pool // money_app: statement imports run as the recipient member under RLS
	Store      Store
	SecretsKey []byte             // nil: only passwords given with a manual import are tried
	Docling    *statement.Docling // nil: no fallback for PDFs whose text layer misreads
	Docs       docread.Models     // nil: documents that need a model to be named or read are set aside
	Tools      statement.PDFTools
	Now        func() time.Time
	Log        *slog.Logger
}

func (in *Intake) now() time.Time {
	if in.Now != nil {
		return in.Now()
	}
	return time.Now()
}

func (in *Intake) log() *slog.Logger {
	if in.Log != nil {
		return in.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Envelope says whose mailbox an email came from and what the triage made of it.
type Envelope struct {
	HouseholdID, MemberID int64
	From                  string // the sender's address
	To                    string // the mailbox's address
	// SentTo is the address the mail was sent to (the member's alias when one decided it).
	SentTo string
	// Kind is what the triage decided: "alert" (a bank or card transaction alert, read by the P2
	// parsers) or "other" (orders, bookings, bills, subscriptions, refunds). "" means "alert". An
	// email with a statement attachment is "statement" whatever this says.
	Kind string
	// GmailConnectionID and GmailID name the Gmail message (0 and "" for mail from elsewhere).
	GmailConnectionID int64
	GmailID           string
	// Shared: the mail is the household's (a shared mailbox, no member's alias); every member sees
	// it. MemberID is still who is asked about its statements.
	Shared bool
	// ReceivedAt is when the mailbox received the mail (Gmail's internalDate). Zero: the mail's Date
	// header, else now.
	ReceivedAt time.Time
}

type AttachmentResult struct {
	ID       int64                `json:"id"`
	FileName string               `json:"file_name"`
	Status   string               `json:"status"`
	Import   *ingest.ImportResult `json:"import,omitempty"`
	// AlreadyImported: the same file came before (in another email or by upload); Import is that import.
	AlreadyImported bool   `json:"already_imported,omitempty"`
	Reason          string `json:"reason,omitempty"`
	// Remembered: the typed password opened it and was kept for the sender's next statements.
	Remembered bool `json:"remembered,omitempty"`
}

type Result struct {
	RawEventID  int64              `json:"raw_event_id"`
	Kind        string             `json:"kind"`
	Duplicate   bool               `json:"duplicate,omitempty"`
	Attachments []AttachmentResult `json:"attachments"`
}

// statementFile reports whether an attachment may be a statement: a PDF, CSV, workbook or text export.
func statementFile(a Attachment) bool {
	if statement.IsPDF(a.Data) {
		return true
	}
	switch strings.ToLower(path.Ext(a.Name)) {
	case ".pdf", ".csv", ".xls", ".xlsx", ".txt", ".tsv", ".xml":
		return true
	}
	switch a.ContentType {
	case "application/pdf", "text/csv", "application/vnd.ms-excel", "application/xml", "text/xml",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return true
	}
	return false
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Receive stores one email and imports any statement it carries. Idempotent: the same message
// (by Message-ID, else by its bytes) is recognised and its earlier result returned.
func (in *Intake) Receive(ctx context.Context, env Envelope, raw []byte) (Result, error) {
	var res Result
	if env.HouseholdID == 0 || env.MemberID == 0 {
		return res, errors.New("email: no recipient member")
	}
	rt := struct{ household, member int64 }{env.HouseholdID, env.MemberID}
	msg, err := Parse(raw)
	if err != nil {
		return res, err
	}
	sha := hexSHA(raw)
	key := "mail/raw/" + sha + ".eml"
	if err := in.Store.Put(ctx, key, raw); err != nil {
		return res, fmt.Errorf("store raw mail: %w", err)
	}
	type att struct {
		Attachment
		sha, key string
	}
	var atts []att
	for _, a := range msg.Attachments {
		if !statementFile(a) {
			continue
		}
		s := hexSHA(a.Data)
		k := "mail/att/" + s
		if err := in.Store.Put(ctx, k, a.Data); err != nil {
			return res, fmt.Errorf("store attachment: %w", err)
		}
		atts = append(atts, att{a, s, k})
	}
	res.Kind = "alert"
	if env.Kind == "other" {
		res.Kind = "other"
	}
	if len(atts) > 0 {
		res.Kind = "statement"
	}
	sourceRef := "sha:" + sha
	if msg.MessageID != "" {
		sourceRef = "msgid:" + msg.MessageID
	}
	subject := ingest.Redact(msg.Subject)
	body := ingest.Redact(strings.TrimSpace(msg.Subject + "\n\n" + msg.Text))
	// When the mail arrived, not when it was read: a backfill reads months of mail in one go.
	received := env.ReceivedAt
	if received.IsZero() && msg.Date != nil {
		received = *msg.Date
	}
	if received.IsZero() || received.After(in.now()) {
		received = in.now()
	}

	err = db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
		id, err := db.NextID(ctx, tx, "raw_event")
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO raw_event (id, household_id, member_id, source, source_ref, received_at, sender,
			body_redacted, content_sha256) VALUES ($1, $2, $3, 'email', $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING`,
			id, rt.household, rt.member, sourceRef, received, msg.From, body, sha)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			res.Duplicate = true
			return tx.QueryRow(ctx, `SELECT id FROM raw_event WHERE household_id = $1 AND source = 'email' AND source_ref = $2`,
				rt.household, sourceRef).Scan(&res.RawEventID)
		}
		res.RawEventID = id
		if _, err := tx.Exec(ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to,
			header_from, subject, message_id, sent_at, object_key, size_bytes, kind, gmail_connection_id, gmail_id,
			household_shared, sent_to) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			id, rt.household, rt.member, strings.ToLower(env.From), strings.ToLower(env.To), msg.From, subject,
			nullStr(msg.MessageID), msg.Date, key, len(raw), res.Kind, nullID(env.GmailConnectionID), nullStr(env.GmailID),
			env.Shared, nullStr(strings.ToLower(env.SentTo))); err != nil {
			return err
		}
		for i, a := range atts {
			if _, err := tx.Exec(ctx, `INSERT INTO email_attachment (household_id, member_id, raw_event_id, part, file_name,
				content_type, sha256, size_bytes, object_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				rt.household, rt.member, id, i, a.Name, a.ContentType, a.sha, len(a.Data), a.key); err != nil {
				return err
			}
		}
		if res.Kind == "alert" || (res.Kind == "other" && refundSubject.MatchString(subject)) {
			// A failed payment that took money, or a refund the merchant says it started, opens the
			// refund to expect (as the same SMS would). Other mail only when the subject is about it:
			// order mails quote refund policies.
			if _, _, err := oblig.FromMessage(ctx, tx, oblig.Message{HouseholdID: rt.household, MemberID: rt.member,
				RawEventID: id, Text: body, ReceivedAt: received}); err != nil {
				return fmt.Errorf("obligation: %w", err)
			}
		}
		// A service saying a free trial ends soon or its price is going up (subscription creep).
		if _, err := oblig.FromNotice(ctx, tx, oblig.Message{HouseholdID: rt.household, MemberID: rt.member,
			RawEventID: id, Text: body, ReceivedAt: received}, senderName(msg.From)); err != nil {
			return fmt.Errorf("subscription notice: %w", err)
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	if !res.Duplicate {
		// Pending attachments are read now with the PDF's text layer; ones that need docling or more
		// details wait for /tick.
		if err := in.processEmail(ctx, res.RawEventID, false); err != nil {
			return res, err
		}
	}
	res.Attachments, err = in.attachmentResults(ctx, res.RawEventID)
	return res, err
}

var refundSubject = regexp.MustCompile(`(?i)\b(?:refund(?:ed)?|reversal|reversed|payment\s+(?:failed|unsuccessful|declined)|transaction\s+(?:failed|unsuccessful|declined))\b`)

func nullID(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (in *Intake) attachmentResults(ctx context.Context, rawEvent int64) ([]AttachmentResult, error) {
	rows, err := in.Sys.Query(ctx, `SELECT a.id, a.file_name, a.status, a.detail->>'reason', COALESCE((a.detail->>'already_imported')::boolean, false), a.statement_import_id,
		i.rows_total, i.rows_new, i.period_from, i.period_to
		FROM email_attachment a LEFT JOIN statement_import i ON i.id = a.statement_import_id
		WHERE a.raw_event_id = $1 ORDER BY a.part`, rawEvent)
	if err != nil {
		return nil, err
	}
	out := []AttachmentResult{}
	for rows.Next() {
		var r AttachmentResult
		var reason *string
		var imp *int64
		var total, fresh *int
		var from, to *time.Time
		if err := rows.Scan(&r.ID, &r.FileName, &r.Status, &reason, &r.AlreadyImported, &imp, &total, &fresh, &from, &to); err != nil {
			return nil, err
		}
		if reason != nil {
			r.Reason = *reason
		}
		if imp != nil {
			r.Import = &ingest.ImportResult{ImportID: *imp, RowsTotal: *total, RowsNew: *fresh, PeriodFrom: from, PeriodTo: to}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// attachment is one email_attachment row with its email's context.
type attachment struct {
	id, household, member, rawEvent int64
	fileName, objectKey, status     string
	attempts                        int
	sentAt                          time.Time
	headerFrom, subject             string
	text                            string // the email's redacted text (subject and body)
	doc                             string // "contract note", "CAS"; "" for a statement
}

func (in *Intake) loadAttachments(ctx context.Context, where string, args ...any) ([]attachment, error) {
	rows, err := in.Sys.Query(ctx, `SELECT a.id, a.household_id, a.member_id, a.raw_event_id, a.file_name, a.object_key,
		a.status, a.attempts, COALESCE(m.sent_at, e.received_at), m.header_from, m.subject, e.body_redacted
		FROM email_attachment a JOIN email_message m ON m.raw_event_id = a.raw_event_id JOIN raw_event e ON e.id = a.raw_event_id
		WHERE `+where+` ORDER BY a.last_attempt_at NULLS FIRST, a.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (attachment, error) {
		var a attachment
		err := r.Scan(&a.id, &a.household, &a.member, &a.rawEvent, &a.fileName, &a.objectKey, &a.status, &a.attempts, &a.sentAt,
			&a.headerFrom, &a.subject, &a.text)
		return a, err
	})
}

func (in *Intake) processEmail(ctx context.Context, rawEvent int64, final bool) error {
	atts, err := in.loadAttachments(ctx, `a.raw_event_id = $1 AND a.status = 'pending'`, rawEvent)
	if err != nil {
		return err
	}
	// The password hint is read from the unredacted mail, which only R2 holds.
	var hint string
	if len(atts) > 0 {
		if hint, err = in.hint(ctx, rawEvent); err != nil {
			return err
		}
	}
	for _, a := range atts {
		if err := in.process(ctx, a, hint, Options{Final: final}); err != nil {
			return err
		}
	}
	return nil
}

func (in *Intake) hint(ctx context.Context, rawEvent int64) (string, error) {
	var key string
	if err := in.Sys.QueryRow(ctx, `SELECT object_key FROM email_message WHERE raw_event_id = $1`, rawEvent).Scan(&key); err != nil {
		return "", err
	}
	raw, _, err := in.Store.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read raw mail %s: %w", key, err)
	}
	msg, err := Parse(raw)
	if err != nil {
		return "", err
	}
	return PasswordHint(msg.Subject + "\n" + msg.Text), nil
}

var sentenceEnd = regexp.MustCompile(`[.!?]$`)

// PasswordHint picks the sentences of an email that describe the statement's password. The whole
// text is a poor hint: greetings and footers name the customer, the PAN or the mobile number for
// other reasons. Falls back to the text itself when no sentence mentions a password.
func PasswordHint(text string) string {
	var out []string
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		low := strings.ToLower(l)
		if !strings.Contains(low, "password") && !strings.Contains(low, "protected") {
			continue
		}
		s := strings.TrimSpace(l)
		// A hint often continues on the next line ("...password is your\nDate of Birth (DDMMYYYY)").
		if i+1 < len(lines) && !sentenceEnd.MatchString(s) {
			s += " " + strings.TrimSpace(lines[i+1])
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		if len(text) > 4000 {
			text = text[:4000]
		}
		return text
	}
	return strings.Join(out, "\n")
}

// Options control one attempt at an attachment.
type Options struct {
	Final      bool   // last automatic attempt: use docling, and mark what still fails
	RegistryID *int64 // the member chose the account
	Password   string // the member typed the password
	// Remember: the member ticked "Remember" when typing Password; it is kept (sealed) only if it
	// opens the file.
	Remember bool
}

// statementWords: an attachment that fails to read is reported only when the email looks like a
// statement; otherwise (an invoice, a policy document) it is quietly ignored.
var statementWords = regexp.MustCompile(`(?i)statement|e-?stmt|account summary|passbook`)

// maxDoclingTries bounds how often an attachment waits again after docling was busy or too slow.
const maxDoclingTries = 6

// doclingWorthy says whether a PDF whose text layer doesn't read as a statement is worth docling's
// time: it must call itself a statement and not come from the securities market's senders. Invoices,
// receipts, policies and broker reports would only use up docling's minutes and end up ignored.
func doclingWorthy(a attachment) bool {
	return statementWords.MatchString(a.fileName+" "+a.subject) && !docread.FromAny(a.headerFrom, docread.MarketSenders)
}

// process reads one attachment and imports it, updating its status. It returns an error only for
// failures worth retrying (database, storage); problems with the file become a status.
func (in *Intake) process(ctx context.Context, a attachment, hint string, opt Options) error {
	data, _, err := in.Store.Get(ctx, a.objectKey)
	if err != nil {
		return fmt.Errorf("attachment %d: %w", a.id, err)
	}
	ropt := statement.ReadOptions{Tools: in.Tools}
	if opt.Password != "" {
		ropt.Passwords = append(ropt.Passwords, opt.Password)
	}
	if statement.IsPDF(data) && in.SecretsKey != nil {
		// Passwords members chose to remember for this sender first, then ones built from the
		// household's details (members, then account holders such as an HUF).
		sender := secrets.SenderKey(a.headerFrom)
		kept, err := secrets.RememberedFor(ctx, in.Sys, in.SecretsKey, a.household, a.member, sender)
		if err != nil {
			return err
		}
		ropt.Passwords = append(ropt.Passwords, kept...)
		ids, err := secrets.Household(ctx, in.Sys, in.SecretsKey, a.household, a.member)
		if err != nil {
			return err
		}
		ropt.Passwords = append(ropt.Passwords, secrets.Passwords(hint+"\n"+sender, ids...)...)
	}
	kind := investKind(a, data)
	// A document the rules name from sender, subject and file name (an invoice, an exchange's trade
	// confirmation, a registrar's dividend intimation) is read as one, unless it is an investment
	// document by name; a registrar's mail is a CAS by sender only when nothing names it otherwise.
	if dk := docRuleKind(a); dk != "" && opt.RegistryID == nil && (kind == "" || (kind == "cas" && !casWords.MatchString(a.fileName+" "+a.subject))) {
		return in.processDocument(ctx, a, data, ropt.Passwords, hint, dk, "rules", opt)
	}
	if kind != "" {
		a.doc = map[string]string{"contract_note": "contract note", "cas": "CAS", "funds": "funds statement", "ais": "AIS"}[kind]
		return in.processInvest(ctx, a, data, ropt.Passwords, hint, kind, opt)
	}
	// A member's choice (account or password) always gets docling; otherwise only a likely statement.
	worthy := doclingWorthy(a) || opt.RegistryID != nil || opt.Password != ""
	useDocling := in.Docling != nil && worthy && (opt.Final || opt.RegistryID != nil || opt.Password != "")
	if useDocling {
		d, waiting, err := in.converter(ctx, a, data, ropt.Passwords)
		if err != nil {
			return err
		}
		if waiting {
			return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for the backfill processor"}, nil, nil)
		}
		ropt.Docling = d
	}
	st, err := ingest.ReadStatement(ctx, data, ropt)
	if err == nil && !useDocling && worthy && in.Docling != nil && len(statement.Check(st)) > 0 {
		// The text layer's figures don't add up; docling may read it properly. Leave it for /tick.
		return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling"}, nil, nil)
	}
	if err == nil && useDocling && len(st.Parts) == 0 {
		if problems := statement.Check(st); len(problems) > 0 {
			// Neither the text layer nor docling reads it so that its figures add up. A reading like
			// that drops or misplaces lines, and its balances then open "missing payment" cards for
			// money that was never missing: never import it. The backfill processor reads it instead;
			// only when its reading fails too does the member hear about the file.
			queued, err := in.askReader(ctx, a, data, ropt.Passwords)
			if err != nil {
				return err
			}
			if queued {
				return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for the backfill processor",
					"why": strings.Join(problems, "; ")}, nil, nil)
			}
			return in.fail(ctx, a, "unreadable", "its figures don't add up however it is read: "+strings.Join(problems, "; "), "")
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, statement.ErrLocked):
			reason := "none of the saved passwords or the ones built from the household's details opened it"
			if in.SecretsKey == nil {
				reason = "the PDF is password-protected and no member details are configured (SECRETS_KEY)"
			}
			return in.fail(ctx, a, "locked", reason, hint)
		case errors.Is(err, statement.ErrDoclingBusy) && a.attempts+1 < maxDoclingTries:
			return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling", "docling_busy": err.Error()}, nil, nil)
		case in.Docling != nil && !useDocling && worthy:
			return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling"}, nil, nil)
		case doclingWorthy(a) || opt.RegistryID != nil:
			return in.fail(ctx, a, "unreadable", err.Error(), "")
		default:
			// Not a statement: read it as a document (an invoice, a broker's report).
			return in.processDocument(ctx, a, data, ropt.Passwords, hint, "", "", opt)
		}
	}

	if len(st.Parts) > 0 && opt.RegistryID == nil {
		return in.importParts(ctx, a, data, st)
	}
	regID := opt.RegistryID
	var candidates []candidate
	if regID == nil {
		var reason string
		if regID, reason, candidates, err = in.matchAccount(ctx, a, st); err != nil {
			return err
		}
		if regID == nil {
			return in.fail(ctx, a, "unmatched", reason, "", candidates...)
		}
	}
	var res ingest.ImportResult
	err = db.AsMember(ctx, in.App, a.household, a.member, func(tx pgx.Tx) (err error) {
		res, err = ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: a.household, MemberID: a.member,
			RegistryID: *regID, FileName: a.fileName, Data: data, Statement: st})
		return
	})
	switch {
	case errors.Is(err, ingest.ErrNotVisible):
		return in.fail(ctx, a, "unmatched", "the chosen account isn't visible to this member", "")
	case errors.Is(err, ingest.ErrBadStatement) && opt.RegistryID != nil:
		return err // the member's choice was refused (e.g. another account's statement); nothing changes
	case errors.Is(err, ingest.ErrBadStatement):
		return in.fail(ctx, a, "unreadable", err.Error(), "")
	case err != nil:
		return err
	}
	detail := map[string]any{"source": res.Source, "rows_new": res.RowsNew}
	if res.AlreadyDone {
		detail = map[string]any{"already_imported": true}
	}
	if len(res.Warnings) > 0 {
		detail["warnings"] = res.Warnings
	}
	if err := in.setStatus(ctx, a, "imported", detail, regID, &res.ImportID); err != nil {
		return err
	}
	// A card statement's bill (and payments of the last one); the obligations tick retries a failure.
	if !res.AlreadyDone {
		if err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
			_, err := oblig.AfterStatement(ctx, tx, a.household, time.Now())
			return err
		}); err != nil {
			return err
		}
	}
	// Anything the member was asked about this attachment is now settled.
	_, err = in.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND dedupe_key LIKE $2`, a.household, fmt.Sprintf("email_att:%d:%%", a.id))
	return err
}

// importParts imports a combined statement (several accounts in one file) account by account.
// Every account must match the registry before any is imported; each part is told apart from the
// others by its account number, so a retry skips the parts already in.
func (in *Intake) importParts(ctx context.Context, a attachment, data []byte, st *statement.Statement) error {
	parts := append([]*statement.Statement{st}, st.Parts...)
	regs := make([]int64, len(parts))
	for i, p := range parts {
		reg, reason, cands, err := in.matchAccount(ctx, a, p)
		if err != nil {
			return err
		}
		if reg == nil {
			if p.Entity != "" {
				reason = "account " + p.Entity + " of this combined statement: " + reason
			}
			return in.fail(ctx, a, "unmatched", reason, "", cands...)
		}
		regs[i] = *reg
	}
	var first *int64
	var rows int
	var warnings []string
	billed := false
	for i, p := range parts {
		var res ingest.ImportResult
		key := append(slices.Clone(data), []byte("\n#account "+p.Entity)...)
		err := db.AsMember(ctx, in.App, a.household, a.member, func(tx pgx.Tx) (err error) {
			res, err = ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: a.household, MemberID: a.member,
				RegistryID: regs[i], FileName: a.fileName, Data: key, Statement: p})
			return
		})
		switch {
		case errors.Is(err, ingest.ErrNotVisible):
			return in.fail(ctx, a, "unmatched", "an account of this combined statement isn't visible to this member", "")
		case errors.Is(err, ingest.ErrBadStatement):
			return in.fail(ctx, a, "unreadable", "account "+p.Entity+": "+err.Error(), "")
		case err != nil:
			return err
		}
		if i == 0 {
			id := res.ImportID
			first = &id
		}
		rows += res.RowsNew
		warnings = append(warnings, res.Warnings...)
		billed = billed || !res.AlreadyDone
	}
	detail := map[string]any{"source": st.Source, "rows_new": rows, "accounts": len(parts)}
	if len(warnings) > 0 {
		detail["warnings"] = warnings
	}
	if err := in.setStatus(ctx, a, "imported", detail, &regs[0], first); err != nil {
		return err
	}
	if billed {
		if err := db.InTx(ctx, in.Sys, func(tx pgx.Tx) error {
			_, err := oblig.AfterStatement(ctx, tx, a.household, time.Now())
			return err
		}); err != nil {
			return err
		}
	}
	_, err := in.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND dedupe_key LIKE $2`, a.household, fmt.Sprintf("email_att:%d:%%", a.id))
	return err
}

type candidate struct {
	RegistryID  int64  `json:"registry_id"`
	Kind        string `json:"kind"`
	Institution string `json:"institution"`
	Last4       string `json:"last4,omitempty"`
}

var maskedDigits = regexp.MustCompile(`(?i)(?:[x*]{2,}[ -]?|ending(?: with| in)?:? ?|a/c(?: no\.?)? ?:? ?)(\d{4})\b`)

// matchAccount finds the registry account a statement belongs to, among those the recipient member
// can see: by the last four digits printed on the statement (else named in the email), narrowed by
// the sender's domain when the registry lists it among the account's sender_ids. Without a unique
// match it returns why, and the accounts to choose from.
func (in *Intake) matchAccount(ctx context.Context, a attachment, st *statement.Statement) (*int64, string, []candidate, error) {
	var all []candidate
	senders := map[int64][]string{}
	err := db.AsMember(ctx, in.App, a.household, a.member, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, kind, institution, COALESCE(last4, ''), sender_ids FROM account_registry
			WHERE kind IN ('bank','card','loan','demat','wallet','other') ORDER BY id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c candidate
			var s []string
			if err := rows.Scan(&c.RegistryID, &c.Kind, &c.Institution, &c.Last4, &s); err != nil {
				return err
			}
			all = append(all, c)
			senders[c.RegistryID] = s
		}
		return rows.Err()
	})
	if err != nil {
		return nil, "", nil, err
	}
	last4 := statement.Last4(st.Entity)
	if last4 == "" {
		found := map[string]bool{}
		for _, m := range maskedDigits.FindAllStringSubmatch(a.subject+"\n"+a.text, -1) {
			found[m[1]] = true
		}
		if len(found) == 1 {
			for k := range found {
				last4 = k
			}
		}
	}
	domain := ""
	if i := strings.LastIndex(a.headerFrom, "@"); i >= 0 {
		domain = a.headerFrom[i+1:]
	}
	fromSender := func(c candidate) bool {
		for _, s := range senders[c.RegistryID] {
			s = strings.ToLower(strings.TrimPrefix(s, "@"))
			if s != "" && (s == a.headerFrom || s == domain || strings.HasSuffix(domain, "."+s)) {
				return true
			}
		}
		return false
	}
	var pool []candidate
	if last4 != "" {
		for _, c := range all {
			if c.Last4 == last4 {
				pool = append(pool, c)
			}
		}
	} else {
		pool = slices.Clone(all)
	}
	if len(pool) > 1 {
		// A card and a bank account can share the last four digits (a UPI RuPay credit card's
		// number often ends like the linked savings account). A statement with dues is a card's;
		// one with a running balance and no dues is a bank account's.
		want := ""
		switch {
		case st.Dues.TotalDue != nil || st.Dues.DueDate != nil || st.Dues.MinimumDue != nil:
			want = "card"
		case st.Balances.Closing != nil:
			want = "bank"
		}
		if want != "" {
			var byKind []candidate
			for _, c := range pool {
				if c.Kind == want {
					byKind = append(byKind, c)
				}
			}
			if len(byKind) > 0 {
				pool = byKind
			}
		}
	}
	if len(pool) > 1 || last4 == "" {
		var bySender []candidate
		for _, c := range pool {
			if fromSender(c) {
				bySender = append(bySender, c)
			}
		}
		if len(bySender) == 1 || (len(bySender) > 1 && last4 != "") {
			pool = bySender
		} else if last4 == "" {
			pool = nil
		}
	}
	if len(pool) == 1 {
		return &pool[0].RegistryID, "", pool, nil
	}
	reason := "more than one account ends in " + last4
	switch {
	case last4 == "":
		reason = "the statement doesn't say which account it is for"
	case len(pool) == 0:
		reason = "no account you can see in the registry ends in " + last4
	}
	if len(pool) == 0 {
		pool = all // offer every account the member can see
	}
	return nil, reason, pool, nil
}

func (in *Intake) setStatus(ctx context.Context, a attachment, status string, detail map[string]any, reg, imp *int64) error {
	_, err := in.Sys.Exec(ctx, `UPDATE email_attachment SET status = $2, detail = $3, registry_id = COALESCE($4, registry_id),
		statement_import_id = COALESCE($5, statement_import_id), attempts = attempts + 1, last_attempt_at = $6 WHERE id = $1`,
		a.id, status, detail, reg, imp, in.now())
	return err
}

var inboxKind = map[string]string{"locked": "statement_locked", "unmatched": "statement_unmatched", "unreadable": "statement_unreadable"}

// fail records why an attachment could not be imported and asks the recipient member about it.
func (in *Intake) fail(ctx context.Context, a attachment, status, reason, hint string, cands ...candidate) error {
	detail := map[string]any{"reason": reason}
	if len(cands) > 0 {
		detail["candidates"] = cands
	}
	if err := in.setStatus(ctx, a, status, detail, nil, nil); err != nil {
		return err
	}
	title := map[string]string{
		"locked":     "Couldn't open an emailed statement: add your details or type the password",
		"unmatched":  "Which account is this emailed statement for?",
		"unreadable": "Couldn't read an emailed statement",
	}[status]
	if a.doc != "" {
		title = strings.Replace(title, "statement", a.doc, 1)
	}
	// Name the file and its sender, so a list of these cards says which is which.
	if about := fileAbout(a); about != "" {
		title += " (" + about + ")"
	}
	payload := map[string]any{"attachment_id": a.id, "raw_event_id": a.rawEvent, "file_name": a.fileName,
		"from": a.headerFrom, "subject": a.subject, "reason": reason, "doc": a.doc}
	if hint != "" {
		h := ingest.Redact(hint)
		if len(h) > 400 {
			h = h[:400]
		}
		payload["password_hint"] = h
	}
	if len(cands) > 0 {
		payload["candidates"] = cands
	}
	m := a.member
	// The file's card for another state (locked, then opened but unmatched) is out of date.
	if _, err := in.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND dedupe_key LIKE $2 AND dedupe_key <> $3`,
		a.household, fmt.Sprintf("email_att:%d:%%", a.id), fmt.Sprintf("email_att:%d:%s", a.id, status)); err != nil {
		return err
	}
	// One locked card per sender: the details or password that open one statement from a sender open
	// the rest, and every locked file is tried again once they are saved (ProcessPending). Prod
	// 2026-12-16 had a card per monthly statement (51 for about ten senders).
	if status == "locked" && a.headerFrom != "" {
		var asked bool
		if err := in.Sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_item WHERE household_id = $1 AND member_id = $2
			AND kind = 'statement_locked' AND status = 'open' AND lower(payload->>'from') = lower($3))`,
			a.household, m, a.headerFrom).Scan(&asked); err != nil || asked {
			return err
		}
	}
	_, err := inbox.Open(ctx, in.Sys, inbox.Item{HouseholdID: a.household, MemberID: &m, Kind: inboxKind[status],
		DedupeKey: fmt.Sprintf("email_att:%d:%s", a.id, status), Title: title, Payload: payload})
	return err
}

// Import retries one attachment for the member it was sent to, with the account they chose and/or
// the password they typed. A statement already imported is reported as such.
func (in *Intake) Import(ctx context.Context, household, member, attachmentID int64, opt Options) (AttachmentResult, error) {
	atts, err := in.loadAttachments(ctx, `a.id = $1 AND a.household_id = $2 AND a.member_id = $3`, attachmentID, household, member)
	if err != nil {
		return AttachmentResult{}, err
	}
	if len(atts) == 0 {
		return AttachmentResult{}, ErrNotFound
	}
	a := atts[0]
	if a.status != "imported" {
		hint, err := in.hint(ctx, a.rawEvent)
		if err != nil {
			return AttachmentResult{}, err
		}
		opt.Final = true
		if err := in.process(ctx, a, hint, opt); err != nil {
			return AttachmentResult{}, err
		}
	}
	res, err := in.attachmentResults(ctx, a.rawEvent)
	if err != nil {
		return AttachmentResult{}, err
	}
	for _, r := range res {
		if r.ID == attachmentID {
			if opt.Remember && opt.Password != "" && r.Status != "locked" {
				if r.Remembered, err = in.remember(ctx, a, opt.Password); err != nil {
					return r, err
				}
			}
			return r, nil
		}
	}
	return AttachmentResult{}, ErrNotFound
}

// remember keeps the password the member typed for their next statements from the same sender, once
// it is sure that password (not one built from saved details) opens the file. false: it didn't, or
// the mail names no sender.
func (in *Intake) remember(ctx context.Context, a attachment, password string) (bool, error) {
	sender := secrets.SenderKey(a.headerFrom)
	if in.SecretsKey == nil || sender == "" {
		return false, nil
	}
	data, _, err := in.Store.Get(ctx, a.objectKey)
	if err != nil {
		return false, err
	}
	if !statement.IsPDF(data) {
		return false, nil
	}
	if _, pw, err := in.Tools.PDFText(ctx, data, []string{password}); err != nil || pw != password {
		return false, nil
	}
	var reg *int64
	if err := in.Sys.QueryRow(ctx, `SELECT COALESCE(a.registry_id, i.registry_id) FROM email_attachment a
		LEFT JOIN statement_import i ON i.id = a.statement_import_id WHERE a.id = $1`, a.id).Scan(&reg); err != nil {
		return false, err
	}
	if err := secrets.Remember(ctx, in.Sys, in.SecretsKey, a.household, a.member, sender, reg, password); err != nil {
		return false, err
	}
	return true, nil
}

// ProcessPending finishes attachments left for /tick: ones waiting for docling, and locked ones
// whose household has saved member details, an account holder's details or a remembered password
// since the last attempt. The least recently tried go first, so a file that keeps failing can't
// starve the others. It stops at the deadline.
func (in *Intake) ProcessPending(ctx context.Context, deadline time.Time) (int, error) {
	// A statement card whose file has moved on (opened, imported, waiting for a reader, failed
	// another way) no longer asks the right question.
	if _, err := in.Sys.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
		FROM email_attachment a
		WHERE i.status = 'open' AND i.kind IN ('statement_locked', 'statement_unmatched', 'statement_unreadable')
		  AND a.id = (i.payload->>'attachment_id')::bigint AND a.household_id = i.household_id
		  AND a.status <> CASE i.kind WHEN 'statement_locked' THEN 'locked' WHEN 'statement_unmatched' THEN 'unmatched'
		                              ELSE 'unreadable' END`); err != nil {
		return 0, err
	}
	atts, err := in.loadAttachments(ctx, `a.status = 'pending' OR (a.status = 'locked' AND (EXISTS (
		SELECT 1 FROM member_secret s WHERE s.household_id = a.household_id AND s.updated_at > a.last_attempt_at)
		OR EXISTS (SELECT 1 FROM account_holder h WHERE h.household_id = a.household_id AND h.updated_at > a.last_attempt_at)
		OR EXISTS (SELECT 1 FROM statement_password p WHERE p.household_id = a.household_id AND p.created_at > a.last_attempt_at)))`)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, a := range atts {
		if time.Now().After(deadline) {
			break
		}
		// Mark the try first: if this run is cut off mid-file (a slow docling call), the file goes to
		// the back of the queue instead of being first again, and blocking the rest, on every run.
		if a.status == "pending" {
			if _, err := in.Sys.Exec(ctx, `UPDATE email_attachment SET last_attempt_at = $2 WHERE id = $1`, a.id, in.now()); err != nil {
				return n, err
			}
		}
		// One failing attachment (storage, database) must not hold up the others.
		hint, err := in.hint(ctx, a.rawEvent)
		if err == nil {
			err = in.process(ctx, a, hint, Options{Final: true})
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("attachment %d: %w", a.id, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// fileAbout is a card's short note on which file it is: "RL_1301454.PDF from NJ Wealth".
func fileAbout(a attachment) string {
	about := a.fileName
	if n := senderName(a.headerFrom); n != "" {
		if about != "" {
			about += " from " + n
		} else {
			about = "from " + n
		}
	}
	return about
}

// senderName is who a From header names: its display name ("Netflix <info@mailer.netflix.com>"),
// else the domain's main label ("netflix").
func senderName(from string) string {
	a, err := mail.ParseAddress(from)
	if err != nil {
		return ""
	}
	if n := strings.TrimSpace(a.Name); n != "" {
		return n
	}
	_, dom, _ := strings.Cut(a.Address, "@")
	parts := strings.Split(dom, ".")
	if len(parts) >= 2 {
		return parts[len(parts)-2]
	}
	return dom
}
