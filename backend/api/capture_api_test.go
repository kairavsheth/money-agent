package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type p256Phone struct {
	t      *testing.T
	srv    *httptest.Server
	priv   *ecdsa.PrivateKey
	device int64
}

func (p *p256Phone) do(method, path string, body []byte, priv *ecdsa.PrivateKey) (int, map[string]any) {
	p.t.Helper()
	req, _ := http.NewRequest(method, p.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	h := sha256.Sum256(auth.SigningString(method, req.URL.RequestURI(), ts, body))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, h[:])
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set(auth.HeaderDevice, strconv.FormatInt(p.device, 10))
	req.Header.Set(auth.HeaderTimestamp, ts)
	req.Header.Set(auth.HeaderSignature, base64.StdEncoding.EncodeToString(sig))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (p *p256Phone) json(method, path string, v any) (int, map[string]any) {
	var b []byte
	if v != nil {
		b, _ = json.Marshal(v)
	}
	return p.do(method, path, b, p.priv)
}

func TestCaptureAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := priv.PublicKey.Bytes()
	if err != nil || len(pub) != 65 {
		t.Fatalf("public key: %d %v", len(pub), err)
	}
	reg := &phone{t: t, srv: srv}
	st, out := reg.json("POST", "/devices/register", map[string]any{"invite_code": code, "key_alg": "p256",
		"public_key": base64.StdEncoding.EncodeToString(pub), "label": "test"})
	if st != 201 {
		t.Fatalf("register: %d %v", st, out)
	}
	p := &p256Phone{t: t, srv: srv, priv: priv, device: int64(out["device_id"].(float64))}

	// The bank account lives in the registry; create it through the API.
	if st, out := p.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"}); st != 201 {
		t.Fatalf("account: %d %v", st, out)
	}

	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	ev := map[string]any{"client_id": "sms-1", "source": "sms", "sender": "VM-SYNBNK", "received_at": at,
		"text_redacted": "Rs.450.00 debited from a/c XX2210 to VPA sharmatraders@icici",
		"parsed": map[string]any{"amount_paise": 45000, "direction": "debit", "account_last4": "2210", "account_kind": "bank",
			"reference": "402912345678", "counterparty": "Sharma Traders", "vpa": "sharmatraders@icici"}}
	st, out = p.json("POST", "/events", map[string]any{"events": []any{ev}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	res := out["results"].([]any)[0].(map[string]any)
	if res["status"] != "new" || res["proposal_id"] == nil || res["nudge_id"] == nil {
		t.Fatalf("event result: %v", res)
	}
	pid := res["proposal_id"].(float64)

	st, out = p.json("GET", "/proposals?status=pending", nil)
	list, _ := out["proposals"].([]any)
	if st != 200 || len(list) != 1 || list[0].(map[string]any)["id"].(float64) != pid {
		t.Fatalf("proposals: %d %v", st, out)
	}

	st, out = p.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change", "category": "Expenses:Food:Groceries"})
	if st != 200 || out["status"] != "confirmed" || out["entry_id"] == nil {
		t.Fatalf("answer: %d %v", st, out)
	}
	if st, _ := p.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "reject"}); st != 409 {
		t.Fatalf("second answer: %d", st)
	}
	if st, _ := p.json("POST", "/answers", map[string]any{"proposal_id": 999999, "action": "reject"}); st != 404 {
		t.Fatalf("unknown proposal: %d", st)
	}
	st, out = p.json("GET", "/proposals", nil)
	if l, _ := out["proposals"].([]any); st != 200 || len(l) != 0 {
		t.Fatalf("pending after answer: %d %v", st, out)
	}

	st, out = p.json("GET", "/categories", nil)
	exp, _ := out["expense"].([]any)
	found := false
	for _, c := range exp {
		found = found || c == "Expenses:Food:Groceries"
	}
	if st != 200 || !found {
		t.Fatalf("categories: %d %v", st, out)
	}

	if st, out := p.json("POST", "/heartbeat", map[string]any{"app_version": "0.1.0", "sms_permission": true, "listener_enabled": true}); st != 200 || out["ok"] != true {
		t.Fatalf("heartbeat: %d %v", st, out)
	}

	// A signature from another key, and a tampered body, are refused.
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if st, _ := p.do("GET", "/proposals", nil, other); st != 401 {
		t.Fatalf("wrong key: %d", st)
	}
	body := []byte(`{"events":[]}`)
	req, _ := http.NewRequest("POST", srv.URL+"/events", bytes.NewReader(body))
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	h := sha256.Sum256(auth.SigningString("POST", "/events", ts, body))
	sig, _ := ecdsa.SignASN1(rand.Reader, priv, h[:])
	req.Header.Set(auth.HeaderDevice, strconv.FormatInt(p.device, 10))
	req.Header.Set(auth.HeaderTimestamp, ts)
	req.Header.Set(auth.HeaderSignature, base64.StdEncoding.EncodeToString(sig))
	req.Body = http.NoBody
	req.ContentLength = 0
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("tampered body: %d", resp.StatusCode)
	}
}
