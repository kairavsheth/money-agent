package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail/gmailtest"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestGmailMailboxes(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	var dadID int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Sheth", "Dad")
		dadID = dad
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	g := gmailtest.New(t, "subscriptions@family.example")
	key := []byte(strings.Repeat("k", 32))
	in := &email.Intake{Sys: d.Sys, App: d.App, Store: storage.Local{Dir: t.TempDir()}}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Email: in,
		Gmail: &gmail.Linker{Sys: d.Sys, Google: g.Client(), Key: key}}).Handler())
	defer srv.Close()
	dad := register(t, srv, code)

	if st, out := dad.json("GET", "/gmail/mailboxes", nil); st != 200 || out["configured"] != true || len(out["mailboxes"].([]any)) != 0 {
		t.Fatalf("empty list: %d %v", st, out)
	}
	if st, _ := (&phone{t: t, srv: srv}).json("POST", "/gmail/link", map[string]any{}); st != 401 {
		t.Fatalf("unsigned link: %d", st)
	}
	st, out := dad.json("POST", "/gmail/link", map[string]any{"shared": true, "label": "Subscriptions"})
	if st != 201 {
		t.Fatalf("start: %d %v", st, out)
	}
	u, _ := url.Parse(out["url"].(string))
	state := u.Query().Get("state")

	get := func(q string) (int, string) {
		resp, err := http.Get(srv.URL + "/gmail/callback?" + q)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if _, page := get("error=access_denied&state=" + state); !strings.Contains(page, "was not linked") {
		t.Fatalf("denied: %s", page)
	}
	if _, page := get("state=" + state + "&code=good"); !strings.Contains(page, "subscriptions@family.example is linked") {
		t.Fatalf("callback: %s", page)
	}
	if _, page := get("state=" + state + "&code=good"); !strings.Contains(page, "expired") {
		t.Fatalf("reused state: %s", page)
	}
	st, out = dad.json("GET", "/gmail/mailboxes", nil)
	mbs := out["mailboxes"].([]any)
	if st != 200 || len(mbs) != 1 {
		t.Fatalf("list: %d %v", st, out)
	}
	mb := mbs[0].(map[string]any)
	if mb["shared"] != true || mb["label"] != "Subscriptions" || mb["status"] != "active" || mb["refresh_token_sealed"] != nil {
		t.Fatalf("mailbox: %v", mb)
	}
	id := int64(mb["id"].(float64))
	path := "/gmail/mailboxes/" + strconv.FormatInt(id, 10)
	if st, out := dad.json("PUT", path, map[string]any{"aliases": []any{map[string]any{"address": "dad.subs@family.example", "member_id": dadID}}}); st != 200 ||
		len(out["aliases"].([]any)) != 1 {
		t.Fatalf("aliases: %d %v", st, out)
	}
	if st, out := dad.json("PUT", path, map[string]any{"member_id": 999999}); st != 400 {
		t.Fatalf("stranger as owner: %d %v", st, out)
	}
	if st, _ := dad.json("PUT", "/gmail/mailboxes/999999", map[string]any{"label": "x"}); st != 404 {
		t.Fatalf("missing mailbox: %d", st)
	}

	// Sender rules.
	if st, out := dad.json("PUT", "/email/senders", map[string]any{"pattern": "@news.example", "action": "never"}); st != 200 || out["pattern"] != "news.example" {
		t.Fatalf("put sender: %d %v", st, out)
	}
	if st, _ := dad.json("PUT", "/email/senders", map[string]any{"pattern": "nonsense", "action": "never"}); st != 400 {
		t.Fatalf("bad pattern: %d", st)
	}
	st, out = dad.json("GET", "/email/senders", nil)
	rules := out["senders"].([]any)
	if st != 200 || len(rules) != 1 {
		t.Fatalf("senders: %d %v", st, out)
	}
	rid := int64(rules[0].(map[string]any)["id"].(float64))
	if st, _ := dad.json("DELETE", "/email/senders/"+strconv.FormatInt(rid, 10), nil); st != 200 {
		t.Fatalf("delete sender: %d", st)
	}

	if st, out := dad.json("DELETE", path, nil); st != 200 || out["status"] != "revoked" {
		t.Fatalf("remove: %d %v", st, out)
	}

	// Retrying an attachment needs a signed phone; an unknown attachment is 404.
	if st, out := dad.json("POST", "/email/attachments/999/import", map[string]any{"password": "x"}); st != 404 {
		t.Fatalf("missing attachment: %d %v", st, out)
	}
	if st, _ := (&phone{t: t, srv: srv}).json("POST", "/email/attachments/1/import", map[string]any{}); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}

	// Without Google configured the list says so and linking is 503.
	off := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App}).Handler())
	defer off.Close()
	dadOff := &phone{t: t, srv: off, priv: dad.priv, device: dad.device}
	if st, out := dadOff.json("GET", "/gmail/mailboxes", nil); st != 200 || out["configured"] != false {
		t.Fatalf("not configured list: %d %v", st, out)
	}
	if st, _ := dadOff.json("POST", "/gmail/link", map[string]any{}); st != 503 {
		t.Fatalf("not configured link: %d", st)
	}
}
