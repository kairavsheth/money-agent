package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestIngestEmail(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		if err := email.AddRoute(ctx, tx, dad, "dad@mail.example.in"); err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	secret := []byte("worker-secret")
	in := &email.Intake{Sys: d.Sys, App: d.App, Store: storage.Local{Dir: t.TempDir()}}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Email: in, EmailSecret: secret}).Handler())
	defer srv.Close()

	raw := []byte("From: alerts@synthbank.example\r\nSubject: Debit alert\r\nMessage-ID: <a1@synthbank.example>\r\n\r\nRs 500 debited from a/c XX2210.\r\n")
	post := func(to string, key []byte, body []byte, ts time.Time) (int, map[string]any) {
		t.Helper()
		sum := sha256.Sum256(body)
		sec := strconv.FormatInt(ts.Unix(), 10)
		req, _ := http.NewRequest("POST", srv.URL+"/ingest/email", bytes.NewReader(body))
		req.Header.Set("Content-Type", "message/rfc822")
		req.Header.Set("X-Email-Timestamp", sec)
		req.Header.Set("X-Envelope-From", "dad@gmail.example")
		req.Header.Set("X-Envelope-To", to)
		req.Header.Set("X-Email-Signature", email.Sign(key, sec, "dad@gmail.example", to, hex.EncodeToString(sum[:])))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	now := time.Now()
	if st, _ := post("dad@mail.example.in", []byte("wrong"), raw, now); st != 401 {
		t.Fatalf("wrong secret: %d", st)
	}
	if st, _ := post("dad@mail.example.in", secret, raw, now.Add(-time.Hour)); st != 401 {
		t.Fatalf("replayed: %d", st)
	}
	if st, _ := post("someone@mail.example.in", secret, raw, now); st != 422 {
		t.Fatalf("unknown recipient: %d", st)
	}
	if st, out := post("dad@mail.example.in", secret, []byte("not mail"), now); st != 400 {
		t.Fatalf("garbage: %d %v", st, out)
	}
	st, out := post("dad@mail.example.in", secret, raw, now)
	if st != 200 || out["kind"] != "alert" || out["raw_event_id"] == nil {
		t.Fatalf("alert: %d %v", st, out)
	}
	if st, out := post("dad@mail.example.in", secret, raw, now); st != 200 || out["duplicate"] != true {
		t.Fatalf("again: %d %v", st, out)
	}

	// Retrying an attachment needs a signed phone; an unknown attachment is 404.
	dad := register(t, srv, code)
	if st, out := dad.json("POST", "/email/attachments/999/import", map[string]any{"password": "x"}); st != 404 {
		t.Fatalf("missing attachment: %d %v", st, out)
	}
	if st, _ := (&phone{t: t, srv: srv}).json("POST", "/email/attachments/1/import", map[string]any{}); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}

	off := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App}).Handler())
	defer off.Close()
	resp, err := http.Post(off.URL+"/ingest/email", "message/rfc822", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("not configured: %d", resp.StatusCode)
	}
}
