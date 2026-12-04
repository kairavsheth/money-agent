// Package email takes bank mail forwarded by the Cloudflare Email Worker (POST /ingest/email).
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
// The Worker parks mail it could not deliver in mail/pending/; /tick drains it (DrainPending) and
// also finishes attachments left for docling or waiting for a member's details (ProcessPending).
package email

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/storage"
)

// MaxSize is the largest message accepted; Cloudflare Email Routing stops at 25 MiB.
const MaxSize = 26 << 20

// SignatureWindow is how far a request's timestamp may be from now.
const SignatureWindow = 5 * time.Minute

var (
	ErrUnknownRecipient = errors.New("unknown recipient")
	ErrBadSignature     = errors.New("bad signature")
	ErrNotFound         = errors.New("attachment not found")
	ErrNotEmail         = errors.New("not an email")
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

// Sign is the Worker's request signature: hex HMAC-SHA256 over
// "<unix seconds>\n<envelope from>\n<envelope to>\n<hex sha256 of the body>".
func Sign(secret []byte, ts, from, to, bodySHA string) string {
	m := hmac.New(sha256.New, secret)
	fmt.Fprintf(m, "%s\n%s\n%s\n%s", ts, from, to, bodySHA)
	return hex.EncodeToString(m.Sum(nil))
}

// Verify checks a Worker request's signature and timestamp.
func Verify(secret []byte, ts, from, to string, body []byte, sig string, now time.Time) error {
	if len(secret) == 0 {
		return ErrBadSignature
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	if d := now.Sub(time.Unix(sec, 0)); d > SignatureWindow || d < -SignatureWindow {
		return ErrBadSignature
	}
	sum := sha256.Sum256(body)
	want := Sign(secret, ts, from, to, hex.EncodeToString(sum[:]))
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(sig))) {
		return ErrBadSignature
	}
	return nil
}

// Envelope is the SMTP envelope the Worker saw.
type Envelope struct {
	From string
	To   string
}

type AttachmentResult struct {
	ID       int64                `json:"id"`
	FileName string               `json:"file_name"`
	Status   string               `json:"status"`
	Import   *ingest.ImportResult `json:"import,omitempty"`
	// AlreadyImported: the same file came before (in another email or by upload); Import is that import.
	AlreadyImported bool   `json:"already_imported,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

type Result struct {
	RawEventID  int64              `json:"raw_event_id"`
	Kind        string             `json:"kind"`
	Duplicate   bool               `json:"duplicate,omitempty"`
	Attachments []AttachmentResult `json:"attachments"`
}

type route struct{ household, member int64 }

func (in *Intake) route(ctx context.Context, to string) (route, error) {
	var r route
	err := in.Sys.QueryRow(ctx, `SELECT household_id, member_id FROM email_route WHERE address = $1`,
		strings.ToLower(strings.TrimSpace(to))).Scan(&r.household, &r.member)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrUnknownRecipient
	}
	return r, err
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
	rt, err := in.route(ctx, env.To)
	if err != nil {
		return res, err
	}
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
	if len(atts) > 0 {
		res.Kind = "statement"
	}
	sourceRef := "sha:" + sha
	if msg.MessageID != "" {
		sourceRef = "msgid:" + msg.MessageID
	}
	subject := ingest.Redact(msg.Subject)
	body := ingest.Redact(strings.TrimSpace(msg.Subject + "\n\n" + msg.Text))
	received := in.now()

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
			header_from, subject, message_id, sent_at, object_key, size_bytes, kind)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			id, rt.household, rt.member, strings.ToLower(env.From), strings.ToLower(env.To), msg.From, subject,
			nullStr(msg.MessageID), msg.Date, key, len(raw), res.Kind); err != nil {
			return err
		}
		for i, a := range atts {
			if _, err := tx.Exec(ctx, `INSERT INTO email_attachment (household_id, member_id, raw_event_id, part, file_name,
				content_type, sha256, size_bytes, object_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				rt.household, rt.member, id, i, a.Name, a.ContentType, a.sha, len(a.Data), a.key); err != nil {
				return err
			}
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
	headerFrom, subject             string
	text                            string // the email's redacted text (subject and body)
	doc                             string // "contract note", "CAS"; "" for a statement
}

func (in *Intake) loadAttachments(ctx context.Context, where string, args ...any) ([]attachment, error) {
	rows, err := in.Sys.Query(ctx, `SELECT a.id, a.household_id, a.member_id, a.raw_event_id, a.file_name, a.object_key,
		a.status, m.header_from, m.subject, e.body_redacted
		FROM email_attachment a JOIN email_message m ON m.raw_event_id = a.raw_event_id JOIN raw_event e ON e.id = a.raw_event_id
		WHERE `+where+` ORDER BY a.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (attachment, error) {
		var a attachment
		err := r.Scan(&a.id, &a.household, &a.member, &a.rawEvent, &a.fileName, &a.objectKey, &a.status,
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
}

// statementWords: an attachment that fails to read is reported only when the email looks like a
// statement; otherwise (an invoice, a policy document) it is quietly ignored.
var statementWords = regexp.MustCompile(`(?i)statement|e-?stmt|account summary|passbook`)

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
		ids, err := secrets.Household(ctx, in.Sys, in.SecretsKey, a.household, a.member)
		if err != nil {
			return err
		}
		ropt.Passwords = append(ropt.Passwords, secrets.Passwords(hint, ids...)...)
	}
	if kind := investKind(a, data); kind != "" {
		a.doc = map[string]string{"contract_note": "contract note", "cas": "CAS", "funds": "funds statement"}[kind]
		return in.processInvest(ctx, a, data, ropt.Passwords, hint, kind, opt)
	}
	useDocling := in.Docling != nil && (opt.Final || opt.RegistryID != nil || opt.Password != "")
	if useDocling {
		ropt.Docling = in.Docling
	}
	st, err := ingest.ReadStatement(ctx, data, ropt)
	if err == nil && !useDocling && in.Docling != nil && len(statement.Check(st)) > 0 {
		// The text layer's figures don't add up; docling may read it properly. Leave it for /tick.
		return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling"}, nil, nil)
	}
	if err != nil {
		switch {
		case errors.Is(err, statement.ErrLocked):
			reason := "none of the passwords built from the email's hint and the household's details opened it"
			if in.SecretsKey == nil {
				reason = "the PDF is password-protected and no member details are configured (SECRETS_KEY)"
			}
			return in.fail(ctx, a, "locked", reason, hint)
		case in.Docling != nil && !useDocling:
			return in.setStatus(ctx, a, "pending", map[string]any{"reason": "waiting for docling"}, nil, nil)
		case statementWords.MatchString(a.fileName + " " + a.subject):
			return in.fail(ctx, a, "unreadable", err.Error(), "")
		default:
			return in.setStatus(ctx, a, "ignored", map[string]any{"reason": err.Error()}, nil, nil)
		}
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
	payload := map[string]any{"attachment_id": a.id, "raw_event_id": a.rawEvent, "file_name": a.fileName,
		"from": a.headerFrom, "subject": a.subject, "reason": reason}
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
			return r, nil
		}
	}
	return AttachmentResult{}, ErrNotFound
}

// ProcessPending finishes attachments left for /tick: ones waiting for docling, and locked ones
// whose household has saved member details since the last attempt. It stops at the deadline.
func (in *Intake) ProcessPending(ctx context.Context, deadline time.Time) (int, error) {
	atts, err := in.loadAttachments(ctx, `a.status = 'pending' OR (a.status = 'locked' AND EXISTS (
		SELECT 1 FROM member_secret s WHERE s.household_id = a.household_id AND s.updated_at > a.last_attempt_at))`)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, a := range atts {
		if time.Now().After(deadline) {
			break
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

// DrainPending takes mail the Worker parked in mail/pending/ (when the backend was unreachable)
// and receives it. Delivered or undeliverable (unknown recipient, not an email) objects are removed.
func (in *Intake) DrainPending(ctx context.Context, deadline time.Time) (int, error) {
	keys, err := in.Store.List(ctx, "mail/pending/")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, k := range keys {
		if time.Now().After(deadline) {
			break
		}
		raw, meta, err := in.Store.Get(ctx, k)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return n, err
		}
		_, err = in.Receive(ctx, Envelope{From: meta["envelope_from"], To: meta["envelope_to"]}, raw)
		if err != nil && !errors.Is(err, ErrUnknownRecipient) && !errors.Is(err, ErrNotEmail) {
			return n, fmt.Errorf("%s: %w", k, err)
		}
		if err != nil {
			in.log().Warn("parked mail dropped", "key", k, "err", err)
		}
		if err := in.Store.Delete(ctx, k); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// AddRoute registers a recipient address for a member. q must be the owner role.
func AddRoute(ctx context.Context, q db.Q, memberID int64, address string) error {
	address = strings.ToLower(strings.TrimSpace(address))
	if !strings.Contains(address, "@") {
		return fmt.Errorf("%q is not an email address", address)
	}
	tag, err := q.Exec(ctx, `INSERT INTO email_route (household_id, member_id, address)
		SELECT household_id, id, $2 FROM member WHERE id = $1
		ON CONFLICT (address) DO UPDATE SET household_id = EXCLUDED.household_id, member_id = EXCLUDED.member_id`, memberID, address)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("member %d not found", memberID)
	}
	return nil
}
