package gmail_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail/gmailtest"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type world struct {
	t       *testing.T
	d       *testdb.DB
	hh      int64
	dad, me int64
	key     []byte
	link    *gmail.Linker
	sync    *gmail.Syncer
	llm     *fakeLLM
}

type fakeLLM struct {
	seen [][]gmail.TriageItem
	keep map[string]bool // by sender substring
	err  error
}

func (f *fakeLLM) Triage(ctx context.Context, hh int64, items []gmail.TriageItem) ([]gmail.Verdict, error) {
	f.seen = append(f.seen, items)
	if f.err != nil {
		return nil, f.err
	}
	out := make([]gmail.Verdict, len(items))
	for i, it := range items {
		for k, v := range f.keep {
			if strings.Contains(it.From, k) {
				out[i] = gmail.Verdict{Keep: v, Kind: "other"}
			}
		}
	}
	return out, nil
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func setup(t *testing.T, g *gmailtest.Google) *world {
	d := testdb.New(t)
	ctx := context.Background()
	w := &world{t: t, d: d, key: bytes.Repeat([]byte{9}, 32), llm: &fakeLLM{keep: map[string]bool{}}}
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
	in := &email.Intake{Sys: d.Sys, App: d.App, Store: storage.Local{Dir: t.TempDir()}}
	w.link = &gmail.Linker{Sys: d.Sys, Google: g.Client(), Key: w.key}
	w.sync = &gmail.Syncer{Sys: d.Sys, Google: g.Client(), Key: w.key, Intake: in, LLM: w.llm}
	return w
}

// signIn runs the browser's part: start, then Google's redirect with the state.
func (w *world) signIn(by int64, req gmail.LinkRequest) gmail.Mailbox {
	w.t.Helper()
	ctx := context.Background()
	u, err := w.link.Start(ctx, w.hh, by, req)
	w.must(err)
	p, err := url.Parse(u)
	w.must(err)
	q := p.Query()
	if q.Get("scope") != gmail.Scope || q.Get("access_type") != "offline" || q.Get("redirect_uri") != "https://app.example/gmail/callback" {
		w.t.Fatalf("consent url: %s", u)
	}
	m, err := w.link.Finish(ctx, q.Get("state"), "good")
	w.must(err)
	if _, err := w.link.Finish(ctx, q.Get("state"), "good"); !errors.Is(err, gmail.ErrLinkExpired) {
		w.t.Fatalf("state reused: %v", err)
	}
	return m
}

func (w *world) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	w.must(w.d.Sys.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func mail(from, to, subject, id, body string) []byte {
	return []byte("From: " + from + "\r\nTo: " + to + "\r\nSubject: " + subject + "\r\nMessage-ID: <" + id +
		"@test.example>\r\nDate: Mon, 01 Dec 2026 10:00:00 +0530\r\nContent-Type: text/plain\r\n\r\n" + body + "\r\n")
}

func far() time.Time { return time.Now().Add(time.Minute) }

func TestSyncKeepsOnlyMoneyMail(t *testing.T) {
	g := gmailtest.New(t, "Kairav@Gmail.example")
	// Mail from before the link: read once by the look back.
	g.Add("old1", mail("HDFC Bank <alerts@hdfcbank.net>", "kairav@gmail.example", "Rs.1,250.00 debited from a/c XX2210", "old1",
		"Rs.1,250.00 debited from a/c 50100123452210 to VPA shop@upi. Avl Bal Rs 12,345.00"))
	w := setup(t, g)
	ctx := context.Background()
	mb := w.signIn(w.me, gmail.LinkRequest{Label: "Personal"})
	if mb.Address != "kairav@gmail.example" || mb.Status != "active" || mb.MemberID == nil || *mb.MemberID != w.me || mb.Shared {
		t.Fatalf("mailbox: %+v", mb)
	}
	var sealed []byte
	w.must(w.d.Sys.QueryRow(ctx, `SELECT refresh_token_sealed FROM gmail_connection WHERE id = $1`, mb.ID).Scan(&sealed))
	if bytes.Contains(sealed, []byte("refresh-")) {
		t.Fatal("refresh token stored in the clear")
	}
	if tok, err := secrets.OpenBytes(w.key, "gmail_connection:"+itoa(mb.ID), sealed); err != nil || string(tok) != "refresh-1" {
		t.Fatalf("sealed token: %q %v", tok, err)
	}

	// New mail after the link.
	g.Add("m1", mail("Friend <friend@gmail.com>", "kairav@gmail.example", "Dinner on Friday?", "m1", "See you at 8."))
	g.Add("m2", mail("Amazon.in <auto-confirm@amazon.in>", "kairav@gmail.example", "Your Amazon.in order #403-1234 has shipped", "m2", "Order total Rs 899."))
	g.Add("m3", mail("Weekly <news@newsletter.example>", "kairav@gmail.example", "This week in tech", "m3", "Stories."))
	g.Add("m4", mail("Streaming <billing@stream.example>", "kairav@gmail.example", "Thanks for staying with us", "m4", "Your plan renews on 5 Jan for Rs 199."))
	g.Add("m5", mail("deals@shop.example", "kairav@gmail.example", "Order now: 50% off", "m5", "Sale."), "CATEGORY_PROMOTIONS")
	w.llm.keep["stream.example"] = true

	res, err := w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Checked != 6 || res.Kept != 3 || res.Skipped != 3 || res.Queued != 0 {
		t.Fatalf("sync: %+v", res)
	}
	// The model saw only the two undecided headers, redacted, and nothing of personal mail.
	if len(w.llm.seen) != 1 || len(w.llm.seen[0]) != 2 {
		t.Fatalf("model saw %+v", w.llm.seen)
	}
	for _, it := range w.llm.seen[0] {
		if strings.Contains(it.From, "friend@") {
			t.Fatal("personal mail went to the model")
		}
	}
	// Only kept mail was fetched in full.
	for _, f := range g.Fetched {
		if strings.HasPrefix(f, "raw:") && f != "raw:old1" && f != "raw:m2" && f != "raw:m4" {
			t.Fatalf("fetched skipped mail in full: %v", g.Fetched)
		}
	}
	if n := w.count(`SELECT count(*) FROM email_message WHERE gmail_connection_id = $1`, mb.ID); n != 3 {
		t.Fatalf("stored %d", n)
	}
	var kind, body string
	w.must(w.d.Sys.QueryRow(ctx, `SELECT m.kind, e.body_redacted FROM email_message m JOIN raw_event e ON e.id = m.raw_event_id
		WHERE m.gmail_id = 'old1'`).Scan(&kind, &body))
	if kind != "alert" || strings.Contains(body, "50100123452210") || strings.Contains(body, "12,345") {
		t.Fatalf("alert stored as %s: %q", kind, body)
	}
	w.must(w.d.Sys.QueryRow(ctx, `SELECT kind FROM email_message WHERE gmail_id = 'm2'`).Scan(&kind))
	if kind != "other" {
		t.Fatalf("order kind %s", kind)
	}
	if n := w.count(`SELECT count(*) FROM raw_event WHERE body_redacted LIKE '%Dinner%' OR body_redacted LIKE '%Stories%'`); n != 0 {
		t.Fatal("skipped mail stored")
	}

	// Nothing new: nothing checked again. A sender rule turns a sender off.
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Checked != 0 || res.Found != 0 {
		t.Fatalf("second sync: %+v", res)
	}
	_, err = gmail.PutSender(ctx, w.d.Sys, w.hh, w.me, "Amazon.in <auto-confirm@amazon.in>", "never")
	w.must(err)
	g.Add("m6", mail("Amazon.in <auto-confirm@amazon.in>", "kairav@gmail.example", "Your order has shipped", "m6", "x"))
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Kept != 0 || res.Why["never rule"] != 1 {
		t.Fatalf("never rule: %+v", res)
	}

	// The model failing still reads the mail the rules decide; only the undecided mail waits,
	// queued for the next tick, and the model is called once per run, not once per batch.
	w.llm.err = errors.New("down")
	g.Add("m7", mail("hello@unknown.example", "kairav@gmail.example", "Quick note", "m7", "x"))
	g.Add("m7b", mail("alerts@hdfcbank.net", "kairav@gmail.example", "Rs 20 debited from a/c XX2210", "m7b", "Rs 20 debited."))
	calls := len(w.llm.seen)
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Deferred != 1 || res.Kept != 1 || res.Queued != 1 || res.More || len(w.llm.seen) != calls+1 {
		t.Fatalf("model down: %+v", res)
	}
	if n := w.count(`SELECT cardinality(queue) FROM gmail_connection WHERE id = $1`, mb.ID); n != 1 {
		t.Fatalf("queue after failure: %d", n)
	}
	if w.count(`SELECT count(*) FROM email_message WHERE gmail_id = 'm7b'`) != 1 {
		t.Fatal("bank alert not read while the model was down")
	}
	w.llm.err = nil
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Checked != 1 || res.Queued != 0 {
		t.Fatalf("retry: %+v", res)
	}

	// An expired history cursor falls back to reading by date.
	g.HistoryGone = true
	g.Add("m8", mail("alerts@hdfcbank.net", "kairav@gmail.example", "Rs 10 credited to a/c XX2210", "m8", "Rs 10 credited."))
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if w.count(`SELECT count(*) FROM email_message WHERE gmail_id = 'm8'`) != 1 {
		t.Fatalf("mail after an expired cursor missed: %+v", res)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestSharedMailboxWithAliases(t *testing.T) {
	g := gmailtest.New(t, "family@family.example")
	w := setup(t, g)
	ctx := context.Background()
	mb := w.signIn(w.me, gmail.LinkRequest{Shared: true, Label: "Family banking"})
	if !mb.Shared || mb.MemberID != nil || mb.LinkedBy != w.me {
		t.Fatalf("shared mailbox: %+v", mb)
	}
	aliases := []gmail.Alias{{Address: "Dad.Bank@family.example", MemberID: w.dad}, {Address: "kairav.bank@family.example", MemberID: w.me}}
	mb, err := w.link.Edit(ctx, w.hh, mb.ID, gmail.Update{Aliases: &aliases})
	w.must(err)
	if len(mb.Aliases) != 2 || mb.Aliases[0].Address != "dad.bank@family.example" {
		t.Fatalf("aliases: %+v", mb.Aliases)
	}
	if _, err := w.link.Edit(ctx, w.hh, mb.ID, gmail.Update{Aliases: &[]gmail.Alias{{Address: "x@y.example", MemberID: 99999}}}); !errors.Is(err, gmail.ErrInvalid) {
		t.Fatalf("alias for a stranger: %v", err)
	}
	g.Add("a1", mail("alerts@hdfcbank.net", "dad.bank@family.example", "Rs 500 debited from a/c XX1111", "a1", "Rs 500 debited."))
	g.Add("a2", mail("alerts@icicibank.com", "Kairav <kairav.bank+icici@family.example>", "Rs 700 debited from a/c XX2222", "a2", "Rs 700 debited."))
	g.Add("a3", mail("billing@stream.example", "subs@family.example", "Your payment receipt", "a3", "Rs 199 paid."))
	_, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	who := func(id string) (int64, bool) {
		var m int64
		var shared bool
		w.must(w.d.Sys.QueryRow(ctx, `SELECT member_id, household_shared FROM email_message WHERE gmail_id = $1`, id).Scan(&m, &shared))
		return m, shared
	}
	if m, sh := who("a1"); m != w.dad || sh {
		t.Fatalf("dad's alias: %d %v", m, sh)
	}
	if m, sh := who("a2"); m != w.me || sh {
		t.Fatalf("kairav's alias: %d %v", m, sh)
	}
	if m, sh := who("a3"); m != w.me || !sh {
		t.Fatalf("household mail: %d %v", m, sh)
	}
	// Each mail keeps the address it came to: the alias, else the first address it names.
	sentTo := func(id string) string {
		var to *string
		w.must(w.d.Sys.QueryRow(ctx, `SELECT sent_to FROM email_message WHERE gmail_id = $1`, id).Scan(&to))
		if to == nil {
			return ""
		}
		return *to
	}
	if a1, a2, a3 := sentTo("a1"), sentTo("a2"), sentTo("a3"); a1 != "dad.bank@family.example" ||
		a2 != "kairav.bank@family.example" || a3 != "subs@family.example" {
		t.Fatalf("sent to: %q %q %q", a1, a2, a3)
	}
	// Mail stored before sent_to existed is filled from its raw copy on the next sync.
	_, err = w.d.Sys.Exec(ctx, `UPDATE email_message SET sent_to = NULL WHERE gmail_id = 'a1'`)
	w.must(err)
	_, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if a1 := sentTo("a1"); a1 != "dad.bank@family.example" {
		t.Fatalf("filled sent to: %q", a1)
	}
	// Dad sees the household's mail and his own, not Kairav's.
	var n int
	w.must(db.AsMember(ctx, w.d.App, w.hh, w.dad, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM email_message`).Scan(&n)
	}))
	if n != 2 {
		t.Fatalf("dad sees %d emails", n)
	}
	// An alias added late moves the mail already read; an alias not read drops new mail before it
	// is fetched.
	aliases = []gmail.Alias{{Address: "dad.bank@family.example", MemberID: w.dad}, {Address: "subs@family.example", MemberID: w.dad},
		{Address: "kairav.bank@family.example", Skip: true}}
	mb, err = w.link.Edit(ctx, w.hh, mb.ID, gmail.Update{Aliases: &aliases})
	w.must(err)
	if !mb.Aliases[1].Skip || mb.Aliases[1].MemberID != 0 {
		t.Fatalf("skip alias: %+v", mb.Aliases)
	}
	g.Add("a4", mail("alerts@icicibank.com", "kairav.bank@family.example", "Rs 900 debited from a/c XX2222", "a4", "Rs 900 debited."))
	res, err := w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Moved != 1 {
		t.Fatalf("moved %+v", res)
	}
	if m, sh := who("a3"); m != w.dad || sh {
		t.Fatalf("moved to dad: %d %v", m, sh)
	}
	var stored int
	w.must(w.d.Sys.QueryRow(ctx, `SELECT count(*) FROM email_message WHERE gmail_id = 'a4'`).Scan(&stored))
	if stored != 0 || res.Why["alias not read"] != 1 {
		t.Fatalf("skipped alias stored %d, %+v", stored, res)
	}
	// Relabel and hand it to Dad.
	mb, err = w.link.Edit(ctx, w.hh, mb.ID, gmail.Update{Label: ptr("Family"), MemberID: &w.dad, Shared: ptr(false)})
	w.must(err)
	if mb.Label != "Family" || mb.Shared || *mb.MemberID != w.dad {
		t.Fatalf("edit: %+v", mb)
	}
}

func TestExpiredGrantAndRelink(t *testing.T) {
	g := gmailtest.New(t, "kairav@work.example")
	w := setup(t, g)
	ctx := context.Background()
	mb := w.signIn(w.me, gmail.LinkRequest{})
	g.Revoked["refresh-1"] = true
	res, err := w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Status != "expired" {
		t.Fatalf("revoked grant: %+v", res)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'gmail_relink' AND status = 'open' AND member_id = $1`, w.me); n != 1 {
		t.Fatalf("relink items %d", n)
	}
	if mbs, _ := w.link.List(ctx, w.hh); mbs[0].Status != "expired" || mbs[0].Reason == "" {
		t.Fatalf("listed: %+v", mbs)
	}
	// Signing in again keeps the mailbox (same id) and closes the item.
	again := w.signIn(w.dad, gmail.LinkRequest{ConnectionID: &mb.ID})
	if again.ID != mb.ID || again.Status != "active" || *again.MemberID != w.me {
		t.Fatalf("relinked: %+v", again)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'gmail_relink' AND status = 'open'`); n != 0 {
		t.Fatalf("relink item still open")
	}
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Status != "" {
		t.Fatalf("after relink: %+v", res)
	}
	// Removing it revokes the grant at Google and stops syncing.
	gone, err := w.link.Remove(ctx, w.hh, mb.ID)
	w.must(err)
	if gone.Status != "revoked" || len(g.Revokes) == 0 || g.Revokes[len(g.Revokes)-1] != "refresh-2" {
		t.Fatalf("removed: %+v %v", gone, g.Revokes)
	}
	if res, _ := w.sync.Sync(ctx, mb.ID, far()); res.Status != "revoked" {
		t.Fatalf("removed mailbox synced: %+v", res)
	}
	if _, err := w.link.Remove(ctx, w.hh+1000, mb.ID); !errors.Is(err, gmail.ErrNotFound) {
		t.Fatalf("other household: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

// A mailbox that can't be read says why (the app shows it) until a read goes through.
func TestSyncErrorIsShown(t *testing.T) {
	g := gmailtest.New(t, "Kairav@Gmail.example")
	w := setup(t, g)
	ctx := context.Background()
	mb := w.signIn(w.me, gmail.LinkRequest{Label: "Personal"})
	g.Add("m1", mail("Streaming <billing@stream.example>", "kairav@gmail.example", "Thanks for staying with us", "m1", "Renews for Rs 199."))
	w.llm.err = errors.New("router: unknown task \"email_triage\"")
	res, err := w.sync.Sync(ctx, mb.ID, far())
	w.must(err) // the mailbox is still read; the undecided mail waits for the model
	if res.Deferred != 1 {
		t.Fatalf("deferred: %+v", res)
	}
	got, err := w.link.Get(ctx, w.hh, mb.ID)
	w.must(err)
	if got.Status != "active" || !strings.Contains(got.Reason, "email_triage") {
		t.Fatalf("after a failed triage: %+v", got)
	}
	w.llm.err = nil
	_, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	got, err = w.link.Get(ctx, w.hh, mb.ID)
	w.must(err)
	if got.Reason != "" || got.LastSyncedAt == nil {
		t.Fatalf("after a good read: %+v", got)
	}
}
