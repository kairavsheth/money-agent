package backfill_test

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

	"github.com/kairavsheth/money-agent/backend/backfill"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail/gmailtest"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func alert(id string) []byte {
	return []byte("From: HDFC Bank <alerts@hdfcbank.net>\r\nTo: kairav@gmail.example\r\nSubject: Rs.100.00 debited from a/c XX2210\r\n" +
		"Message-ID: <" + id + "@test.example>\r\nDate: Mon, 01 Dec 2026 10:00:00 +0530\r\nContent-Type: text/plain\r\n\r\n" +
		"Rs.100.00 debited from a/c XX2210.\r\n")
}

func chat(id string) []byte {
	return []byte("From: Friend <friend@gmail.com>\r\nTo: kairav@gmail.example\r\nSubject: Dinner?\r\n" +
		"Message-ID: <" + id + "@test.example>\r\nDate: Mon, 01 Dec 2026 10:00:00 +0530\r\nContent-Type: text/plain\r\n\r\nSee you.\r\n")
}

type noModel struct{}

func (noModel) Triage(ctx context.Context, hh int64, items []gmail.TriageItem) ([]gmail.Verdict, error) {
	return make([]gmail.Verdict, len(items)), nil
}

func TestBackfillEverySource(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	now := time.Now()
	var hh, dad, me, phone int64
	must(t, db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad"); err != nil {
			return err
		}
		code, err := household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		pub := make([]byte, 32)
		rand.Read(pub)
		dev, err := household.RegisterDevice(ctx, tx, code, pub, "Pixel", nil)
		me, phone = dev.MemberID, dev.DeviceID
		return err
	}))

	// A mailbox with mail from 10, 100 and 200 days ago.
	g := gmailtest.New(t, "kairav@gmail.example")
	g.AddOld("d10", alert("d10"), now.AddDate(0, 0, -10))
	g.AddOld("d100", alert("d100"), now.AddDate(0, 0, -100))
	g.AddOld("d100chat", chat("d100chat"), now.AddDate(0, 0, -100))
	g.AddOld("d200", alert("d200"), now.AddDate(0, 0, -200))
	key := bytes.Repeat([]byte{7}, 32)
	link := &gmail.Linker{Sys: d.Sys, Google: g.Client(), Key: key}
	sync := &gmail.Syncer{Sys: d.Sys, Google: g.Client(), Key: key, LLM: noModel{},
		Intake: &email.Intake{Sys: d.Sys, App: d.App, Store: storage.Local{Dir: t.TempDir()}}}
	u, err := link.Start(ctx, hh, me, gmail.LinkRequest{})
	must(t, err)
	p, _ := url.Parse(u)
	mb, err := link.Finish(ctx, p.Query().Get("state"), "good")
	must(t, err)
	drain := func() {
		t.Helper()
		for i := 0; i < 10; i++ {
			res, err := sync.Sync(ctx, mb.ID, time.Now().Add(time.Minute))
			must(t, err)
			if !res.More {
				return
			}
		}
		t.Fatal("sync never finished")
	}
	stored := func(id string) bool {
		var n int
		must(t, d.Sys.QueryRow(ctx, `SELECT count(*) FROM email_message WHERE gmail_id = $1`, id).Scan(&n))
		return n == 1
	}
	drain()
	if !stored("d10") || stored("d100") || stored("d200") {
		t.Fatal("the link's 45-day look back read the wrong mail")
	}

	// Splitwise: a member's cursor is today.
	_, err = d.Sys.Exec(ctx, `INSERT INTO splitwise_connection (household_id, member_id, splitwise_user_id, token_env, provider, status)
		VALUES ($1, $2, 42, 'SPLITWISE_KEY', 'env', 'active')`, hh, me)
	must(t, err)
	_, err = d.Sys.Exec(ctx, `INSERT INTO sync_cursor (source, scope, household_id, cursor) VALUES ('splitwise', $1, $2, $3)`,
		"member:"+itoa(me), hh, now.UTC().Format(time.RFC3339Nano))
	must(t, err)

	// Bad dates are refused.
	for _, bad := range []string{"", "2026-13-01", now.In(backfill.IST).AddDate(0, 0, 1).Format("2006-01-02"), "2001-01-01"} {
		if _, err := backfill.Start(ctx, d.Sys, hh, me, bad, now, "model"); !errors.Is(err, backfill.ErrInvalid) {
			t.Fatalf("since %q: %v", bad, err)
		}
	}

	since := now.AddDate(0, 0, -150).In(backfill.IST).Format("2006-01-02")
	run, err := backfill.Start(ctx, d.Sys, hh, me, since, now, "model")
	must(t, err)
	st, err := backfill.Latest(ctx, d.Sys, hh)
	must(t, err)
	if st.Run == nil || st.Run.ID != run.ID || st.Done || len(st.Mailboxes) != 1 || st.Mailboxes[0].State != "reading" {
		t.Fatalf("status at start: %+v", st)
	}
	if len(st.Phones) != 1 || st.Phones[0].State != "waiting" || st.Phones[0].Label != "Pixel" {
		t.Fatalf("phones at start: %+v", st.Phones)
	}
	if len(st.Splitwise) != 1 || st.Splitwise[0].State != "waiting" {
		t.Fatalf("splitwise at start: %+v", st.Splitwise)
	}
	var cursor string
	must(t, d.Sys.QueryRow(ctx, `SELECT cursor FROM sync_cursor WHERE source = 'splitwise'`).Scan(&cursor))
	if c, _ := time.Parse(time.RFC3339Nano, cursor); c.After(now.AddDate(0, 0, -149)) {
		t.Fatalf("splitwise cursor not moved back: %s", cursor)
	}

	g.Fetched = nil
	drain()
	if !stored("d100") || stored("d200") || stored("d100chat") {
		t.Fatal("backfill read the wrong mail")
	}
	// Only what wasn't read before was listed, and mail stored before wasn't fetched again.
	last := g.Queries[len(g.Queries)-1]
	if !strings.Contains(last, "before:") {
		t.Fatalf("look back not bounded by what was read: %q", last)
	}
	for _, f := range g.Fetched {
		if strings.Contains(f, "d10") && !strings.Contains(f, "d100") {
			t.Fatalf("fetched again: %v", g.Fetched)
		}
	}

	// The phone reports, Splitwise syncs: everything is done.
	must(t, backfill.Report(ctx, d.Sys, hh, phone, run.ID, backfill.DeviceReport{Scanned: 300, Captured: 41, Done: true}, now))
	if err := backfill.Report(ctx, d.Sys, hh+1, phone, run.ID, backfill.DeviceReport{}, now); !errors.Is(err, backfill.ErrNotFound) {
		t.Fatalf("report for another household's run: %v", err)
	}
	_, err = d.Sys.Exec(ctx, `UPDATE splitwise_connection SET last_synced_at = now() + interval '1 second'`)
	must(t, err)
	st, err = backfill.Latest(ctx, d.Sys, hh)
	must(t, err)
	if !st.Done || st.Mailboxes[0].State != "done" || st.Phones[0].Captured != 41 || st.Splitwise[0].State != "done" {
		t.Fatalf("status at the end: %+v", st)
	}

	// A second run to a later date reads nothing new; one further back reads only the gap.
	_, err = backfill.Start(ctx, d.Sys, hh, me, now.AddDate(0, 0, -120).Format("2006-01-02"), now, "model")
	must(t, err)
	st, _ = backfill.Latest(ctx, d.Sys, hh)
	if st.Mailboxes[0].State != "done" {
		t.Fatalf("covered date read again: %+v", st.Mailboxes[0])
	}
	_, err = backfill.Start(ctx, d.Sys, hh, me, now.AddDate(0, 0, -250).Format("2006-01-02"), now, "model")
	must(t, err)
	drain()
	if !stored("d200") {
		t.Fatal("older backfill missed mail")
	}

	// Members see their household's runs.
	var n int
	must(t, db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM backfill_run`).Scan(&n)
	}))
	if n != 3 {
		t.Fatalf("dad sees %d runs", n)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
