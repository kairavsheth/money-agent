package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Sources health: each member's phone, SMS, notifications, mailboxes and Splitwise, with the phone's
// permissions from its heartbeat, an expired mailbox and a failing Splitwise read.
func TestSourcesHealth(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		memberCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	// Kairav's phone reads SMS; notification access is off. Dad's phone never checked in.
	if st, out := kairav.json("POST", "/heartbeat", map[string]any{"app_version": "0.25.0", "sms_permission": true, "listener_enabled": false}); st != 200 {
		t.Fatalf("heartbeat: %d %v", st, out)
	}
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if st, out := kairav.json("POST", "/events", map[string]any{"events": []any{map[string]any{"client_id": "h-1", "source": "sms",
		"sender": "VM-SYNBNK", "received_at": at, "text_redacted": "Your OTP is redacted"}}}); st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	var kID int64
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(d.Sys.QueryRow(ctx, `SELECT id FROM member WHERE household_id = $1 AND display_name = 'Kairav'`, hh).Scan(&kID))
	// An expired mailbox of Kairav's, a shared one read just now, and Dad's Splitwise failing.
	_, err := d.Sys.Exec(ctx, `INSERT INTO gmail_connection (household_id, address, member_id, linked_by, status, status_reason)
		VALUES ($1, 'kairav@example.com', $2, $2, 'expired', 'invalid_grant')`, hh, kID)
	must(err)
	_, err = d.Sys.Exec(ctx, `INSERT INTO gmail_connection (household_id, address, shared, linked_by, status, refresh_token_sealed, last_synced_at)
		VALUES ($1, 'home@example.com', true, $2, 'active', '\x00', now())`, hh, dadID)
	must(err)
	// Two bank alert mails in Kairav's mailbox: one the readers haven't got to, one waiting for the
	// backfill processor. They show on the mailbox, never on the phone's SMS line.
	for i, state := range []string{"pending", "external"} {
		var ev int64
		must(d.Sys.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'email', $3, now(), 'alerts@bank.example', 'Rs.10 debited', 'x') RETURNING id`, hh, kID, fmt.Sprintf("alert-%d", i)).Scan(&ev))
		_, err = d.Sys.Exec(ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
			subject, sent_at, object_key, size_bytes, kind, gmail_connection_id)
			VALUES ($1, $2, $3, 'alerts@bank.example', 'kairav@example.com', 'alerts@bank.example', 'x', now(), 'mail/raw/x', 100, 'alert',
			(SELECT id FROM gmail_connection WHERE address = 'kairav@example.com'))`, ev, hh, kID)
		must(err)
		_, err = d.Sys.Exec(ctx, `INSERT INTO parse_attempt (raw_event_id, household_id, member_id, state) VALUES ($1, $2, $3, $4)`, ev, hh, kID, state)
		must(err)
	}
	_, err = d.Sys.Exec(ctx, `INSERT INTO splitwise_connection (household_id, member_id, splitwise_user_id, token_env, last_synced_at)
		VALUES ($1, $2, 1, 'SW_TEST', now())`, hh, dadID)
	must(err)
	_, err = d.Sys.Exec(ctx, `INSERT INTO job (kind, household_id, scope, last_ok, last_error) VALUES ('splitwise_poll', $1, $2, false, 'timeout')`, hh, fmt.Sprintf("member:%d", dadID))
	must(err)

	st, out := dad.json("GET", "/sources/health", nil)
	if st != 200 {
		t.Fatalf("health: %d %v", st, out)
	}
	if out["state"] != "failing" {
		t.Fatalf("household state %v", out["state"])
	}
	feeds := map[string]map[string]map[string]any{}
	for _, m := range out["members"].([]any) {
		m := m.(map[string]any)
		feeds[m["name"].(string)] = map[string]map[string]any{}
		for _, s := range m["sources"].([]any) {
			s := s.(map[string]any)
			feeds[m["name"].(string)][s["kind"].(string)] = s
		}
	}
	k, dd := feeds["Kairav"], feeds["Dad"]
	check := func(who string, f map[string]any, state, fix string) {
		t.Helper()
		if f == nil || f["state"] != state || (fix != "" && f["fix"] != fix) {
			t.Fatalf("%s: want %s/%s, got %v", who, state, fix, f)
		}
	}
	check("kairav phone", k["phone"], "failing", "phone_permissions")
	check("kairav sms", k["sms"], "ok", "")
	check("kairav notifications", k["notification"], "failing", "phone_permissions")
	check("kairav gmail", k["gmail"], "failing", "relink_gmail")
	check("kairav splitwise", k["splitwise"], "off", "link_splitwise")
	check("dad phone", dd["phone"], "stale", "open_app")
	check("dad gmail", dd["gmail"], "off", "link_gmail")
	check("dad splitwise", dd["splitwise"], "failing", "")
	if dd["splitwise"]["error"] != "timeout" || k["sms"]["count_7d"].(float64) != 1 || k["phone"]["app_version"] != "0.25.0" {
		t.Fatalf("details: %v %v %v", dd["splitwise"], k["sms"], k["phone"])
	}
	if det := k["sms"]["detail"].(string); !strings.HasSuffix(det, "· 1 not read yet") { // the OTP SMS only
		t.Fatalf("alert mails counted as SMS: %v", k["sms"]["detail"])
	}
	if det := k["gmail"]["detail"].(string); !strings.Contains(det, "1 bank alerts not read yet") || !strings.Contains(det, "1 old alerts waiting") {
		t.Fatalf("mailbox detail %q", det)
	}
	shared := out["shared"].([]any)
	if len(shared) != 1 || shared[0].(map[string]any)["state"] != "ok" {
		t.Fatalf("shared %v", shared)
	}
}
