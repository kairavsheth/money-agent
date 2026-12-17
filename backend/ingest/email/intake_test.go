package email

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type world struct {
	t           *testing.T
	d           *testdb.DB
	in          *Intake
	store       storage.Local
	hh, dad, me int64
	bank, card  household.Account
}

func str(s string) *string { return &s }

func farFuture() time.Time { return time.Now().Add(time.Hour) }

func setup(t *testing.T, withSecrets bool) *world {
	d := testdb.New(t)
	ctx := context.Background()
	w := &world{t: t, d: d, store: storage.Local{Dir: t.TempDir()}}
	w.must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if w.hh, w.dad, err = household.Create(ctx, tx, "Sheth", "Dad"); err != nil {
			return err
		}
		code, err := household.CreateInvite(ctx, tx, w.hh, &w.dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		pub := make([]byte, 32)
		rand.Read(pub)
		dev, err := household.RegisterDevice(ctx, tx, code, pub, "phone", nil)
		w.me = dev.MemberID
		return err
	}))
	w.in = &Intake{Sys: d.Sys, App: d.App, Store: w.store}
	if withSecrets {
		key := bytes.Repeat([]byte{7}, 32)
		w.in.SecretsKey = key
		w.must(secrets.Save(ctx, d.Sys, key, w.me, secrets.Identity{LegalName: "Kairav Test", DOB: "1999-01-01", PAN: "ZZZZZ9999Z"}))
		w.must(secrets.Save(ctx, d.Sys, key, w.dad, secrets.Identity{LegalName: "Dad Test", DOB: "1990-01-01"}))
	}
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) accounts(bank, card bool) {
	ctx := context.Background()
	w.must(db.AsMember(ctx, w.d.App, w.hh, w.me, func(tx pgx.Tx) (err error) {
		if bank {
			if w.bank, err = household.CreateAccount(ctx, tx, w.hh, w.me, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")}); err != nil {
				return err
			}
		}
		if card {
			w.card, err = household.CreateAccount(ctx, tx, w.hh, w.me, household.Account{Kind: "card", Institution: "Synthetic Card", Last4: str("4417")})
		}
		return
	}))
}

func (w *world) receive(to string, raw []byte) Result {
	w.t.Helper()
	// The mailbox decides the member: dad@... is Dad's, anything else is Kairav's.
	member := w.me
	if strings.HasPrefix(strings.ToLower(to), "dad@") {
		member = w.dad
	}
	res, err := w.in.Receive(context.Background(), Envelope{HouseholdID: w.hh, MemberID: member,
		From: "sender@bank.example", To: strings.ToLower(to)}, raw)
	w.must(err)
	return res
}

func (w *world) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	w.must(w.d.Sys.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func bankMail(t *testing.T, subject string) []byte {
	return buildMail("estatement@synthbank.example", subject,
		textPart("Dear Customer,\r\nPlease find your account statement attached.\r\nThe attachment is password protected. The password is your\r\ndate of birth in DDMMYYYY format.\r\n"),
		filePart("Statement.pdf", "application/pdf", fixture(t, "bank_nov_locked.pdf")))
}

func cardMail(t *testing.T) []byte {
	return buildMail("cards@synthcard.example", "Credit card statement for card ending 4417",
		htmlPartQP("<p>Your statement is attached. To open it, enter the first four letters of your name in small letters followed by your date of birth as DDMM.</p>"),
		filePart("CardStatement.pdf", "application/pdf", fixture(t, "card_nov_locked.pdf")))
}

func TestStatementsImportFromEmail(t *testing.T) {
	w := setup(t, true)
	w.accounts(true, true)
	ctx := context.Background()

	// The bank statement opens with Dad's date of birth: every household member's details are tried.
	res := w.receive("kairav@mail.example.in", bankMail(t, "Your account statement"))
	if res.Kind != "statement" || res.Duplicate || len(res.Attachments) != 1 || res.Attachments[0].Status != "imported" {
		t.Fatalf("bank: %+v", res)
	}
	if imp := res.Attachments[0].Import; imp == nil || imp.RowsNew != 6 {
		t.Fatalf("bank import: %+v", imp)
	}
	if n := w.count(`SELECT count(*) FROM raw_event WHERE source = 'email' AND member_id = $1`, w.me); n != 1 {
		t.Fatalf("email raw events: %d", n)
	}
	if _, _, err := w.store.Get(ctx, "mail/raw/"+hexSHA(bankMail(t, "Your account statement"))+".eml"); err != nil {
		t.Fatalf("raw mail not archived: %v", err)
	}

	// The same email again (same Message-ID) changes nothing.
	again := w.receive("kairav@mail.example.in", bankMail(t, "Your account statement"))
	if !again.Duplicate || again.RawEventID != res.RawEventID || again.Attachments[0].Status != "imported" {
		t.Fatalf("duplicate: %+v", again)
	}
	// The same PDF in a different email is recognised by the importer.
	other := w.receive("kairav@mail.example.in", bankMail(t, "Reminder: your account statement"))
	if other.Duplicate || other.Attachments[0].Status != "imported" || !other.Attachments[0].AlreadyImported ||
		other.Attachments[0].Import.ImportID != res.Attachments[0].Import.ImportID {
		t.Fatalf("same pdf, new mail: %+v %+v", other, other.Attachments[0].Import)
	}

	// The card statement opens with "kair" + DDMM, as its HTML-only email says.
	card := w.receive("kairav@mail.example.in", cardMail(t))
	if card.Attachments[0].Status != "imported" || card.Attachments[0].Import.RowsNew != 4 {
		t.Fatalf("card: %+v", card.Attachments)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind LIKE 'statement_%'`); n != 0 {
		t.Fatalf("no inbox items expected, got %d", n)
	}
	// Dad cannot see Kairav's emails; Kairav sees his own.
	for member, want := range map[int64]int{w.dad: 0, w.me: 6} {
		var n int
		w.must(db.AsMember(ctx, w.d.App, w.hh, member, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM email_message) + (SELECT count(*) FROM email_attachment)`).Scan(&n)
		}))
		if n != want {
			t.Fatalf("member %d sees %d email rows, want %d", member, n, want)
		}
	}
}

func TestAlertEmail(t *testing.T) {
	w := setup(t, false)
	alert := buildMail("alerts@synthbank.example", "Debit alert for a/c 50100123452210",
		htmlPartQP(`<p>Rs.1,250.00 debited from a/c 50100123452210 on 01-12-25 to VPA shop@upi.</p><p>Avl Bal Rs 12,345.00. OTP 123456 is not needed.</p>`))
	res := w.receive("KAIRAV@mail.example.in", alert)
	if res.Kind != "alert" || len(res.Attachments) != 0 {
		t.Fatalf("alert: %+v", res)
	}
	var body, sender, subject string
	w.must(w.d.Sys.QueryRow(context.Background(), `SELECT e.body_redacted, e.sender, m.subject FROM raw_event e
		JOIN email_message m ON m.raw_event_id = e.id WHERE e.id = $1`, res.RawEventID).Scan(&body, &sender, &subject))
	if sender != "alerts@synthbank.example" || strings.Contains(body, "50100123452210") || strings.Contains(subject, "50100123452210") ||
		strings.Contains(body, "12,345") || strings.Contains(body, "123456") || !strings.Contains(body, "Rs.1,250.00 debited from a/c XX2210") {
		t.Fatalf("redaction: %q / %q", subject, body)
	}
	if _, err := w.in.Receive(context.Background(), Envelope{To: "stranger@mail.example.in"}, alert); err == nil {
		t.Fatal("mail with no member accepted")
	}
}

func TestLockedThenPassword(t *testing.T) {
	w := setup(t, false) // no SECRETS_KEY: nothing to build passwords from
	w.accounts(true, false)
	res := w.receive("kairav@mail.example.in", bankMail(t, "Your account statement"))
	a := res.Attachments[0]
	if a.Status != "locked" {
		t.Fatalf("locked: %+v", a)
	}
	var payload string
	w.must(w.d.Sys.QueryRow(context.Background(), `SELECT payload::text FROM inbox_item WHERE kind = 'statement_locked' AND member_id = $1 AND status = 'open'`, w.me).Scan(&payload))
	if !strings.Contains(payload, "DDMMYYYY") {
		t.Fatalf("payload should carry the hint: %s", payload)
	}
	ctx := context.Background()
	if _, err := w.in.Import(ctx, w.hh, w.dad, a.ID, Options{Password: "01011990"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another member may not import it: %v", err)
	}
	if r, err := w.in.Import(ctx, w.hh, w.me, a.ID, Options{Password: "wrong"}); err != nil || r.Status != "locked" {
		t.Fatalf("wrong password: %v %+v", err, r)
	}
	r, err := w.in.Import(ctx, w.hh, w.me, a.ID, Options{Password: "01011990"})
	if err != nil || r.Status != "imported" || r.Import.RowsNew != 6 {
		t.Fatalf("with password: %v %+v", err, r)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'statement_locked' AND status = 'open'`); n != 0 {
		t.Fatalf("locked item still open: %d", n)
	}
}

func TestLockedRetriedWhenDetailsSaved(t *testing.T) {
	w := setup(t, false)
	w.accounts(true, false)
	key := bytes.Repeat([]byte{7}, 32)
	w.in.SecretsKey = key // configured, but nobody has saved details yet
	ctx := context.Background()
	if a := w.receive("kairav@mail.example.in", bankMail(t, "Statement")).Attachments[0]; a.Status != "locked" {
		t.Fatalf("locked: %+v", a)
	}
	if n, err := w.in.ProcessPending(ctx, farFuture()); err != nil || n != 0 {
		t.Fatalf("nothing to retry yet: %d %v", n, err)
	}
	w.must(secrets.Save(ctx, w.d.Sys, key, w.dad, secrets.Identity{DOB: "1990-01-01"}))
	if n, err := w.in.ProcessPending(ctx, farFuture()); err != nil || n != 1 {
		t.Fatalf("retry after details saved: %d %v", n, err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'imported'`); n != 1 {
		t.Fatal("not imported after retry")
	}
}

func TestUnmatchedThenChosen(t *testing.T) {
	w := setup(t, true)
	w.accounts(false, true) // only the card: nothing ends in 2210
	res := w.receive("kairav@mail.example.in", bankMail(t, "Statement"))
	a := res.Attachments[0]
	if a.Status != "unmatched" || !strings.Contains(a.Reason, "2210") {
		t.Fatalf("unmatched: %+v", a)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'statement_unmatched' AND payload->'candidates' @> '[{"last4":"4417"}]'`); n != 1 {
		t.Fatal("inbox item should offer the visible accounts")
	}
	// Choosing an account whose number differs from the statement's is refused, and nothing changes.
	if _, err := w.in.Import(context.Background(), w.hh, w.me, a.ID, Options{RegistryID: &w.card.ID}); !errors.Is(err, ingest.ErrBadStatement) {
		t.Fatalf("wrong account chosen: %v", err)
	}
	w.accounts(true, false)
	r, err := w.in.Import(context.Background(), w.hh, w.me, a.ID, Options{RegistryID: &w.bank.ID})
	if err != nil || r.Status != "imported" {
		t.Fatalf("chosen: %v %+v", err, r)
	}
	res = w.receive("kairav@mail.example.in", cardMail(t))
	if res.Attachments[0].Status != "imported" {
		t.Fatalf("card: %+v", res.Attachments[0])
	}
}

func TestCardStatementPicksCardOverBankWithSameDigits(t *testing.T) {
	w := setup(t, true)
	w.accounts(false, true)
	ctx := context.Background()
	w.must(db.AsMember(ctx, w.d.App, w.hh, w.me, func(tx pgx.Tx) error {
		_, err := household.CreateAccount(ctx, tx, w.hh, w.me, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("4417")})
		return err
	}))
	if a := w.receive("kairav@mail.example.in", cardMail(t)).Attachments[0]; a.Status != "imported" {
		t.Fatalf("a card statement goes to the card, not the bank account ending alike: %+v", a)
	}
}

func TestNonStatementAttachmentIgnored(t *testing.T) {
	w := setup(t, true)
	raw := buildMail("orders@shop.example", "Your invoice", textPart("Thanks for shopping"),
		filePart("invoice.pdf", "application/pdf", []byte("%PDF-1.4\nnot really a pdf")))
	res := w.receive("kairav@mail.example.in", raw)
	if res.Kind != "statement" || res.Attachments[0].Status != "ignored" {
		t.Fatalf("invoice: %+v", res)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item`); n != 0 {
		t.Fatal("an invoice should not ask anyone anything")
	}
	raw = buildMail("estatement@synthbank.example", "Your e-statement", textPart("attached"),
		filePart("estatement.pdf", "application/pdf", []byte("%PDF-1.4\nbroken")))
	if res := w.receive("kairav@mail.example.in", raw); res.Attachments[0].Status != "unreadable" {
		t.Fatalf("broken statement: %+v", res)
	}
}

func TestDoclingDeferredToTick(t *testing.T) {
	w := setup(t, true)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(rw, "busy", 500)
	}))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	raw := buildMail("estatement@synthbank.example", "Your e-statement", textPart("attached"),
		filePart("estatement.pdf", "application/pdf", []byte("%PDF-1.4\nbroken")))
	res := w.receive("kairav@mail.example.in", raw)
	if res.Attachments[0].Status != "pending" || calls != 0 {
		t.Fatalf("docling must not run inside the Worker's request: %+v calls=%d", res.Attachments[0], calls)
	}
	n, err := w.in.ProcessPending(context.Background(), farFuture())
	if err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'unreadable'`); n != 1 {
		t.Fatal("should be unreadable after docling fails too")
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'statement_unreadable'`); n != 1 {
		t.Fatal("member should be told")
	}
}

// A non-statement PDF from a broker or exchange never waits for docling: it is named by the rules and
// kept (no model is configured here, so nothing is read from it).
func TestMarketReportSkipsDocling(t *testing.T) {
	w := setup(t, true)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { calls++ }))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	pdf := fixture(t, "../contractnotes/nj_note.pdf")
	for _, m := range [][]byte{
		buildMail("no-reply@reportsmailer.zerodha.net", "Weekly Account Statement for GXX0907 - XX0912", textPart("attached"),
			filePart("GX6889-securities.pdf", "application/pdf", pdf)),
		buildMail("Akasa <invoice@travel-akasaair.in>", "Tax Invoice 091C53Y9P0626001", textPart("attached"),
			filePart("C53Y9P_Sheth.pdf", "application/pdf", pdf)),
	} {
		if res := w.receive("kairav@mail.example.in", m); res.Attachments[0].Status != "read" {
			t.Fatalf("should be kept without docling: %+v", res.Attachments[0])
		}
	}
	if n, err := w.in.ProcessPending(context.Background(), farFuture()); err != nil || n != 0 || calls != 0 {
		t.Fatalf("nothing for docling: n=%d err=%v calls=%d", n, err, calls)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item`); n != 0 {
		t.Fatal("nobody should be asked about these")
	}
}

// Docling cold or over its wait limit (503/504) keeps a statement pending for a later run, up to a
// limit, instead of marking it unreadable for good.
func TestDoclingBusyRetried(t *testing.T) {
	w := setup(t, true)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(rw, `{"detail":"Conversion is taking too long."}`, http.StatusGatewayTimeout)
	}))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	raw := buildMail("estatement@synthbank.example", "Your e-statement", textPart("attached"),
		filePart("estatement.pdf", "application/pdf", fixture(t, "../contractnotes/nj_note.pdf")))
	if res := w.receive("kairav@mail.example.in", raw); res.Attachments[0].Status != "pending" || calls != 0 {
		t.Fatalf("waits for docling: %+v calls=%d", res.Attachments[0], calls)
	}
	ctx := context.Background()
	for i := 1; i < maxDoclingTries-1; i++ {
		if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
			t.Fatal(err)
		}
		if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'pending' AND detail ? 'docling_busy'`); n != 1 || calls != i {
			t.Fatalf("try %d: still pending expected, calls=%d", i, calls)
		}
	}
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'unreadable'`); n != 1 {
		t.Fatal("gives up after the last try")
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'statement_unreadable'`); n != 1 {
		t.Fatal("member told once it gives up")
	}
}

// Files are tried least recently first, and a try is marked before docling is called, so a file
// whose run is cut off mid-call goes to the back of the queue instead of blocking it.
func TestPendingLeastRecentlyTriedFirst(t *testing.T) {
	w := setup(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		cancel() // the run ends while docling works on the first file
		http.Error(rw, "cold", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	pdf := fixture(t, "../contractnotes/nj_note.pdf")
	for _, s := range []string{"Your e-statement 1", "Your e-statement 2"} {
		w.receive("kairav@mail.example.in", buildMail("estatement@synthbank.example", s, textPart(s),
			filePart("estatement.pdf", "application/pdf", append(append([]byte{}, pdf...), []byte(s)...))))
	}
	atts, err := w.in.loadAttachments(context.Background(), `a.status = 'pending'`)
	if err != nil || len(atts) != 2 {
		t.Fatalf("pending: %+v %v", atts, err)
	}
	first := atts[0].id
	w.in.ProcessPending(ctx, farFuture()) // cut off: errors expected
	atts, err = w.in.loadAttachments(context.Background(), `a.status = 'pending'`)
	if err != nil || len(atts) != 2 || atts[0].id == first {
		t.Fatalf("the file cut off should go last: first=%d %+v %v", first, atts, err)
	}
}

// A mail is dated when the mailbox received it, not when it was read (a backfill reads months at once).
func TestReceivedWhenMailboxGotIt(t *testing.T) {
	w := setup(t, false)
	at := func(id int64) time.Time {
		var got time.Time
		w.must(w.d.Sys.QueryRow(context.Background(), `SELECT received_at FROM raw_event WHERE id = $1`, id).Scan(&got))
		return got
	}
	gmail := time.Date(2025, 12, 1, 9, 16, 30, 0, time.UTC)
	res, err := w.in.Receive(context.Background(), Envelope{HouseholdID: w.hh, MemberID: w.me, To: "kairav@gmail.example",
		ReceivedAt: gmail}, buildMail("alerts@synthbank.example", "Debit alert one", "Content-Type: text/plain\r\n\r\nRs.10.00 debited"))
	w.must(err)
	if got := at(res.RawEventID); !got.Equal(gmail) {
		t.Fatalf("gmail time: %s", got)
	}
	// No mailbox time: the Date header (Mon, 01 Dec 2025 09:15:00 +0530).
	res = w.receive("kairav@gmail.example", buildMail("alerts@synthbank.example", "Debit alert two", "Content-Type: text/plain\r\n\r\nRs.20.00 debited"))
	if got := at(res.RawEventID); !got.Equal(time.Date(2025, 12, 1, 9, 15, 0, 0, time.FixedZone("", 19800))) {
		t.Fatalf("date header: %s", got)
	}
}

// An account holder who doesn't use the app (an HUF) has a bank customer ID saved by the admin; the
// bank's statement opens with it (Kairav 2026-12-15: HDFC locks account statements with it).
func TestLockedOpensWithHolderCustomerID(t *testing.T) {
	w := setup(t, false)
	w.accounts(true, false)
	key := bytes.Repeat([]byte{7}, 32)
	w.in.SecretsKey = key
	ctx := context.Background()
	if a := w.receive("kairav@mail.example.in", bankMail(t, "Statement")).Attachments[0]; a.Status != "locked" {
		t.Fatalf("locked: %+v", a)
	}
	_, err := secrets.SaveHolder(ctx, w.d.Sys, key, w.hh, w.dad, secrets.Holder{Name: "Dad HUF",
		Identity: secrets.Identity{CustomerIDs: []secrets.CustomerID{{Bank: "Synth Bank", ID: "01011990"}}}})
	w.must(err)
	if n, err := w.in.ProcessPending(ctx, farFuture()); err != nil || n != 1 {
		t.Fatalf("retry after holder saved: %d %v", n, err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'imported'`); n != 1 {
		t.Fatal("not opened with the holder's customer ID")
	}
}

// A typed password is kept only when the member asks and it opens the file; the sender's next
// statement then opens on its own.
func TestRememberTypedPassword(t *testing.T) {
	w := setup(t, false)
	w.accounts(true, false)
	key := bytes.Repeat([]byte{7}, 32)
	w.in.SecretsKey = key
	ctx := context.Background()
	first := w.receive("kairav@mail.example.in", bankMail(t, "Statement")).Attachments[0]
	second := w.receive("kairav@mail.example.in", bankMail(t, "Statement for next month")).Attachments[0]
	if first.Status != "locked" || second.Status != "locked" {
		t.Fatalf("locked: %+v %+v", first, second)
	}
	// Not asked: nothing kept.
	if r, err := w.in.Import(ctx, w.hh, w.me, first.ID, Options{Password: "wrong", Remember: true}); err != nil || r.Remembered {
		t.Fatalf("wrong password kept: %v %+v", err, r)
	}
	if n := w.count(`SELECT count(*) FROM statement_password`); n != 0 {
		t.Fatalf("kept %d", n)
	}
	r, err := w.in.Import(ctx, w.hh, w.me, first.ID, Options{Password: "01011990", Remember: true})
	if err != nil || r.Status != "imported" || !r.Remembered {
		t.Fatalf("remember: %v %+v", err, r)
	}
	var sealed []byte
	w.must(w.d.Sys.QueryRow(ctx, `SELECT sealed FROM statement_password WHERE member_id = $1 AND sender = 'estatement@synthbank.example' AND registry_id = $2`,
		w.me, w.bank.ID).Scan(&sealed))
	if bytes.Contains(sealed, []byte("01011990")) {
		t.Fatal("stored in the clear")
	}
	if n, err := w.in.ProcessPending(ctx, farFuture()); err != nil || n != 1 {
		t.Fatalf("retry with the kept password: %d %v", n, err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'locked'`); n != 0 {
		t.Fatal("next statement still locked")
	}
	saved, err := secrets.SavedPasswords(ctx, w.d.Sys, w.me)
	if err != nil || len(saved) != 1 || saved[0].Sender != "estatement@synthbank.example" || !strings.Contains(saved[0].Account, "2210") {
		t.Fatalf("saved: %v %+v", err, saved)
	}
	w.must(secrets.Forget(ctx, w.d.Sys, w.me, saved[0].ID))
	if n := w.count(`SELECT count(*) FROM statement_password`); n != 0 {
		t.Fatal("not forgotten")
	}
}

// While a backfill run's processing is external, the backfill processor reads a statement docling
// would have read: the file waits, its masked text is queued, and the answer goes through the
// usual parser and checks.
func TestPDFReadByBackfillProcessor(t *testing.T) {
	w := setup(t, true)
	w.accounts(true, false)
	ctx := context.Background()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { calls++ }))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	w.must(w.d.Sys.QueryRow(ctx, `INSERT INTO backfill_run (household_id, since, requested_by, processing)
		VALUES ($1, '2025-01-01', $2, 'external') RETURNING id`, w.hh, w.me).Scan(new(int64)))
	raw := buildMail("estatement@synthbank.example", "Your e-statement", textPart("attached"),
		filePart("estatement.pdf", "application/pdf", fixture(t, "../contractnotes/nj_note.pdf")))
	if res := w.receive("kairav@mail.example.in", raw); res.Attachments[0].Status != "pending" {
		t.Fatalf("waits: %+v", res.Attachments[0])
	}
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	items, err := external.Pending(ctx, w.d.Sys, w.hh, external.KindPDF, 10)
	if err != nil || len(items) != 1 || calls != 0 {
		t.Fatalf("queued for the processor, not docling: %+v %v calls=%d", items, err, calls)
	}
	var in PDFItem
	w.must(json.Unmarshal(items[0].Input, &in))
	if in.Text == "" || in.Document != "statement" {
		t.Fatalf("item input: %+v", in)
	}
	// Still waiting on the next run.
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'pending'`); n != 1 {
		t.Fatal("waits for the answer")
	}
	if _, _, err := CheckPDFAnswer(json.RawMessage(`{"markdown": "no tables here"}`)); err == nil {
		t.Fatal("an answer without a table is refused")
	}
	md := "Synthetic Bank Ltd\n\nStatement of account for XXXXXXXX2210\n\nPeriod: 01/11/2026 to 30/11/2026\n\n" +
		"| Date | Narration | Chq./Ref.No. | Value Dt | Withdrawal Amt. | Deposit Amt. | Closing Balance |\n" +
		"|---|---|---|---|---|---|---|\n" +
		"| 01/11/2026 | NEFT-ACME PAYROLL-NOV | N305260001 | 01/11/2026 | | 85,000.00 | 1,35,000.00 |\n" +
		"| 02/11/2026 | UPI/Swiggy | 402912345678 | 02/11/2026 | 450.00 | | 1,34,550.00 |\n" +
		"| 15/11/2026 | UPI/Priya S | 402955555555 | 15/11/2026 | | 1,200.50 | 1,35,750.50 |\n"
	ans, _ := json.Marshal(PDFAnswer{Markdown: md})
	st, err := ApplyPDF(ctx, w.d.Sys, items[0], ans, time.Now())
	if err != nil || st != "answered" {
		t.Fatalf("apply: %s %v", st, err)
	}
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'imported'`); n != 1 {
		var det string
		w.must(w.d.Sys.QueryRow(ctx, `SELECT status || ' ' || detail::text FROM email_attachment`).Scan(&det))
		t.Fatalf("imported from the processor's reading: %s", det)
	}
	if n := w.count(`SELECT count(*) FROM external_item WHERE state = 'applied'`); n != 1 || calls != 0 {
		t.Fatalf("item applied, docling never called (calls=%d)", calls)
	}
}

// A combined statement (one file, two accounts) imports each account into its own registry account.
func TestCombinedStatementImportsEachAccount(t *testing.T) {
	w := setup(t, true)
	w.accounts(true, false)
	ctx := context.Background()
	var second household.Account
	w.must(db.AsMember(ctx, w.d.App, w.hh, w.me, func(tx pgx.Tx) (err error) {
		second, err = household.CreateAccount(ctx, tx, w.hh, w.me, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("3310")})
		return
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	w.must(w.d.Sys.QueryRow(ctx, `INSERT INTO backfill_run (household_id, since, requested_by, processing)
		VALUES ($1, '2025-01-01', $2, 'external') RETURNING id`, w.hh, w.me).Scan(new(int64)))
	raw := buildMail("estatement@synthbank.example", "Your combined e-statement", textPart("attached"),
		filePart("estatement.pdf", "application/pdf", fixture(t, "../contractnotes/nj_note.pdf")))
	w.receive("kairav@mail.example.in", raw)
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	items, err := external.Pending(ctx, w.d.Sys, w.hh, external.KindPDF, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("queued: %+v %v", items, err)
	}
	md := "Synthetic Bank Combined Statement\n\nAccount No : XX2210\nStatement From : 01/11/2026 To: 30/11/2026\n\n" +
		"| Date | Narration | Chq/Ref No | Withdrawal Amt | Deposit Amt | Closing Balance |\n|---|---|---|---|---|---|\n" +
		"| 01/11/2026 | NEFT-ACME PAYROLL-NOV | N1 | | 85,000.00 | 1,35,000.00 |\n" +
		"| 02/11/2026 | UPI/Swiggy | U1 | 450.00 | | 1,34,550.00 |\n\n" +
		"Account No : XX3310\nStatement From : 01/11/2026 To: 30/11/2026\n\n" +
		"| Date | Narration | Chq/Ref No | Withdrawal Amt | Deposit Amt | Closing Balance |\n|---|---|---|---|---|---|\n" +
		"| 03/11/2026 | UPI/Priya S | U2 | | 1,200.50 | 11,200.50 |\n" +
		"| 04/11/2026 | ATM CASH | A1 | 2,000.00 | | 9,200.50 |\n"
	ans, _ := json.Marshal(PDFAnswer{Markdown: md})
	if _, err := ApplyPDF(ctx, w.d.Sys, items[0], ans, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	var det string
	w.must(w.d.Sys.QueryRow(ctx, `SELECT status || ' ' || detail::text FROM email_attachment`).Scan(&det))
	if !strings.HasPrefix(det, "imported") {
		t.Fatalf("combined statement: %s", det)
	}
	for _, id := range []int64{w.bank.ID, second.ID} {
		if n := w.count(`SELECT count(*) FROM statement_import WHERE registry_id = $1`, id); n != 1 {
			t.Fatalf("account %d: %d imports", id, n)
		}
	}
}

// A statement whose reading doesn't add up (a line dropped: the running balance jumps) is never
// imported, even with no backfill run open: the processor reads it, and its reading is imported.
func TestStatementThatDoesNotAddUpGoesToProcessor(t *testing.T) {
	w := setup(t, true)
	w.accounts(true, false)
	ctx := context.Background()
	head := "Synthetic Bank Ltd\n\nStatement of account for XXXXXXXX2210\n\nPeriod: 01/11/2026 to 30/11/2026\n\n" +
		"| Date | Narration | Chq./Ref.No. | Value Dt | Withdrawal Amt. | Deposit Amt. | Closing Balance |\n" +
		"|---|---|---|---|---|---|---|\n" +
		"| 01/11/2026 | NEFT-ACME PAYROLL-NOV | N305260001 | 01/11/2026 | | 85,000.00 | 1,35,000.00 |\n"
	sweep := "| 01/11/2026 | SWEEP-IN CREDIT | | 01/11/2026 | | 5,000.00 | 1,40,000.00 |\n"
	tail := "| 02/11/2026 | UPI/Swiggy | 402912345678 | 02/11/2026 | 450.00 | | 1,39,550.00 |\n"
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		json.NewEncoder(rw).Encode(map[string]any{"document": map[string]any{"md_content": head + tail}})
	}))
	defer srv.Close()
	w.in.Docling = &statement.Docling{URL: srv.URL}
	raw := buildMail("estatement@synthbank.example", "Your e-statement", textPart("attached"),
		filePart("estatement.pdf", "application/pdf", fixture(t, "../contractnotes/nj_note.pdf")))
	w.receive("kairav@mail.example.in", raw)
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'pending'`); n != 1 {
		var det string
		w.must(w.d.Sys.QueryRow(ctx, `SELECT status || ' ' || detail::text FROM email_attachment`).Scan(&det))
		t.Fatalf("a reading that doesn't add up must wait for the processor: %s", det)
	}
	if n := w.count(`SELECT count(*) FROM journal_entry`); n != 0 {
		t.Fatal("nothing imported")
	}
	items, err := external.Pending(ctx, w.d.Sys, w.hh, external.KindPDF, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("queued: %+v %v", items, err)
	}
	ans, _ := json.Marshal(PDFAnswer{Markdown: head + sweep + tail})
	if _, err := ApplyPDF(ctx, w.d.Sys, items[0], ans, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := w.in.ProcessPending(ctx, farFuture()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE status = 'imported'`); n != 1 {
		var det string
		w.must(w.d.Sys.QueryRow(ctx, `SELECT status || ' ' || detail::text FROM email_attachment`).Scan(&det))
		t.Fatalf("imported from the processor's reading: %s", det)
	}
}
