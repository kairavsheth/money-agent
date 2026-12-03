package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func uploadForm(fields map[string]string, name string, data []byte) (string, []byte) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	fw, _ := mw.CreateFormFile("file", name)
	fw.Write(data)
	mw.Close()
	return mw.FormDataContentType(), body.Bytes()
}

func (p *phone) raw(method, path string) (int, []byte) {
	p.t.Helper()
	req, _ := http.NewRequest(method, p.srv.URL+path, nil)
	req.Header.Set(auth.HeaderDevice, strconv.FormatInt(p.device, 10))
	auth.Sign(p.priv, req, nil, time.Now())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestInvestAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{7}, 32)
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, SecretsKey: key}).Handler())
	defer srv.Close()
	dad := register(t, srv, code)
	st, out := dad.json("POST", "/household/invite", map[string]any{"display_name": "Asha"})
	if st != 201 {
		t.Fatalf("invite: %d %v", st, out)
	}
	asha := register(t, srv, out["code"].(string))
	// Asha's PAN opens her CAS and is checked against her contract notes and statements.
	var ashaID int64
	if err := d.Sys.QueryRow(ctx, `SELECT id FROM member WHERE display_name = 'Asha'`).Scan(&ashaID); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Save(ctx, d.Sys, key, ashaID, secrets.Identity{PAN: "ABCDE1234F"}); err != nil {
		t.Fatal(err)
	}

	st, acct := asha.json("POST", "/accounts", map[string]any{"kind": "demat", "institution": "Zerodha", "last4": "1234"})
	if st != 201 {
		t.Fatalf("demat: %d %v", st, acct)
	}
	regID := strconv.Itoa(int(acct["id"].(float64)))
	xml, _ := os.ReadFile("../../testdata/contractnotes/zerodha_note.xml")

	// Dad neither owns nor manages Asha's demat account.
	ct, body := uploadForm(map[string]string{"account_id": regID}, "note.xml", xml)
	if st, out := dad.do("POST", "/invest/contract-notes", ct, body); st != 404 {
		t.Fatalf("Dad importing into Asha's demat: %d %v", st, out)
	}
	st, out = asha.do("POST", "/invest/contract-notes", ct, body)
	if st != 201 || out["notes_new"].(float64) != 1 || out["trades_new"].(float64) == 0 {
		t.Fatalf("contract note: %d %v", st, out)
	}
	if st, out := asha.do("POST", "/invest/contract-notes", ct, body); st != 201 || out["already_imported"] != true {
		t.Fatalf("re-import: %d %v", st, out)
	}
	// Not a contract note.
	ct2, body2 := uploadForm(map[string]string{"account_id": regID}, "x.csv", []byte("a,b\n1,2\n"))
	if st, out := asha.do("POST", "/invest/contract-notes", ct2, body2); st != 400 {
		t.Fatalf("garbage: %d %v", st, out)
	}

	cas, _ := os.ReadFile("../../testdata/cas/cas_2025h1.pdf")
	ct, body = uploadForm(map[string]string{"password_hint": "Your PAN in capitals"}, "cas.pdf", cas)
	st, out = asha.do("POST", "/invest/cas", ct, body)
	if st != 201 || out["trades_new"].(float64) == 0 {
		t.Fatalf("CAS: %d %v", st, out)
	}

	st, raw := asha.raw("GET", "/invest/holdings")
	var hs []map[string]any
	if err := json.Unmarshal(raw, &hs); st != 200 || err != nil || len(hs) == 0 {
		t.Fatalf("holdings: %d %s", st, raw)
	}
	if st, raw := dad.raw("GET", "/invest/holdings"); st != 200 || string(bytes.TrimSpace(raw)) != "[]" {
		t.Fatalf("Dad sees Asha's holdings: %d %s", st, raw)
	}

	if st, out := asha.do("POST", "/tax/capital-gains?fy=2025", "", nil); st != 400 {
		t.Fatalf("bad fy: %d %v", st, out)
	}
	st, out = asha.do("POST", "/tax/capital-gains?fy=2025-26", "", nil)
	if st != 201 || out["id"] == nil {
		t.Fatalf("tax run: %d %v", st, out)
	}

	// Planning: a price, the harvesting plan (blocked until rules are approved), advance tax (no
	// approved schedule: 409), and the filing pack as JSON and CSV.
	if st, out := asha.json("POST", "/invest/prices", map[string]any{"isin": "INE700A01033", "as_of": "2026-03-01", "price_paise": "45000"}); st != 201 {
		t.Fatalf("price: %d %v", st, out)
	}
	if st, out := asha.json("POST", "/invest/prices", map[string]any{"isin": "INE000000000", "as_of": "2026-03-01", "price_paise": "1"}); st != 400 {
		t.Fatalf("unknown ISIN: %d %v", st, out)
	}
	// No rule is approved, so the plan is blocked rather than guessing the exemption.
	if st, out := asha.do("GET", "/tax/harvest", "", nil); st != 200 || out["complete"] != false {
		t.Fatalf("harvest: %d %v", st, out)
	}
	if st, out := asha.do("GET", "/tax/advance-tax", "", nil); st != 409 {
		t.Fatalf("advance tax without a schedule: %d %v", st, out)
	}
	st, out = asha.do("POST", "/tax/filing-pack?fy=2025-26", "", nil)
	if st != 201 || out["tax_run_id"] == nil || out["owner"] != "Asha" {
		t.Fatalf("filing pack: %d %v", st, out)
	}
	st, raw = asha.raw("POST", "/tax/filing-pack?fy=2025-26&format=csv")
	if st != 201 || !bytes.HasPrefix(raw, []byte("isin,instrument,qty")) {
		t.Fatalf("filing pack CSV: %d %s", st, raw)
	}
}
