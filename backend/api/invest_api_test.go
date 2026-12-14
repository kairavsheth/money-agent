package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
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
	t.Setenv("TAX_FEATURES", "on")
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
	investScreen(t, ctx, d, dad, asha)
}

// investScreen: the investments and tax screen, and the admin's rule approvals.
func investScreen(t *testing.T, ctx context.Context, d *testdb.DB, dad, asha *phone) {
	st, raw := asha.raw("GET", "/invest/overview?fy=2025-26")
	var o struct {
		FY        string `json:"fy"`
		CurrentFY string `json:"current_fy"`
		Holdings  []struct {
			ISIN       string `json:"isin"`
			ValuePaise *int64 `json:"value_paise"`
		} `json:"holdings"`
		Gains struct {
			Sales    int  `json:"sales"`
			Complete bool `json:"complete"`
		} `json:"capital_gains"`
		Rules struct {
			Drafts     int  `json:"drafts"`
			Approved   int  `json:"approved"`
			CanApprove bool `json:"can_approve"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(raw, &o); st != 200 || err != nil || len(o.Holdings) == 0 || o.Rules.CanApprove || o.Rules.Drafts == 0 {
		t.Fatalf("overview: %d %s", st, raw)
	}
	if o.FY != "2025-26" || o.CurrentFY == "" || o.CurrentFY == o.FY {
		t.Fatalf("years: %q %q", o.FY, o.CurrentFY)
	}
	priced := false
	for _, h := range o.Holdings {
		priced = priced || h.ValuePaise != nil
	}
	if !priced {
		t.Fatalf("the priced holding has no value: %s", raw)
	}
	if st, out := asha.json("POST", "/invest/instruments/INF000A01AB1/confirm", map[string]any{}); st != 200 {
		t.Fatalf("confirm facts: %d %v", st, out)
	}
	if st, out := asha.json("POST", "/invest/instruments/INE000000000/confirm", map[string]any{}); st != 404 {
		t.Fatalf("confirm an instrument Asha never held: %d %v", st, out)
	}
	if st, out := asha.do("GET", "/invest/overview?fy=bad", "", nil); st != 400 {
		t.Fatalf("bad fy: %d %v", st, out)
	}

	type draft struct {
		ID           int64   `json:"id"`
		Key          string  `json:"rule_key"`
		From         string  `json:"from"`
		Until        *string `json:"until"`
		Value        json.RawMessage
		Cited        bool    `json:"cited"`
		Alternatives []int64 `json:"alternatives"`
		Golden       struct {
			Failed []string `json:"failed"`
		} `json:"golden"`
	}
	var list struct {
		Drafts     []draft `json:"drafts"`
		CanApprove bool    `json:"can_approve"`
	}
	st, raw = dad.raw("GET", "/tax/rules")
	if err := json.Unmarshal(raw, &list); st != 200 || err != nil || !list.CanApprove || len(list.Drafts) == 0 {
		t.Fatalf("rules: %d %s", st, raw)
	}
	first := list.Drafts[0]
	// A member who is not the admin can't approve or reject; nothing approves without a citation.
	if st, out := asha.json("POST", fmt.Sprintf("/tax/rules/%d/approve", first.ID), map[string]any{}); st != 403 {
		t.Fatalf("Asha approving: %d %v", st, out)
	}
	if st, out := asha.json("POST", fmt.Sprintf("/tax/rules/%d/reject", first.ID), map[string]any{}); st != 403 {
		t.Fatalf("Asha rejecting: %d %v", st, out)
	}
	if st, out := dad.json("POST", fmt.Sprintf("/tax/rules/%d/approve", first.ID), map[string]any{}); st != 422 {
		t.Fatalf("approving uncited: %d %v", st, out)
	}
	// The home card asks the admin, and only the admin.
	hasCard := func(p *phone) bool {
		_, out := p.do("GET", "/home", "", nil)
		cards, _ := out["cards"].([]any)
		for _, c := range cards {
			if c.(map[string]any)["kind"] == "tax_rules" {
				return true
			}
		}
		return false
	}
	if !hasCard(dad) || hasCard(asha) {
		t.Fatalf("tax rules card: dad %v asha %v", hasCard(dad), hasCard(asha))
	}

	cite := map[string]any{"citation": map[string]any{"kind": "act", "title": "Synthetic Act for tests", "ref": "s.1",
		"passage": "SYNTHETIC PASSAGE FOR TESTS: the values in this rule."}}
	for _, x := range list.Drafts {
		// The listed-only equity fund seeds are the alternatives to 031's drafts: set them aside.
		if x.Key == "cg.rate.equity_oriented_fund_unit" && !bytes.Contains(x.Value, []byte("unlisted")) {
			if st, out := dad.json("POST", fmt.Sprintf("/tax/rules/%d/reject", x.ID), map[string]any{}); st != 200 {
				t.Fatalf("reject %d: %d %v", x.ID, st, out)
			}
			continue
		}
		if len(x.Golden.Failed) > 0 {
			t.Fatalf("golden fails on draft %+v", x)
		}
		st, out := dad.json("POST", fmt.Sprintf("/tax/rules/%d/approve", x.ID), cite)
		if st != 200 || !strings.Contains(out["approved_by"].(string), "Dad") {
			t.Fatalf("approve %s: %d %v", x.Key, st, out)
		}
	}
	if st, out := dad.json("POST", fmt.Sprintf("/tax/rules/%d/approve", first.ID), cite); st != 409 {
		t.Fatalf("approving twice: %d %v", st, out)
	}
	if hasCard(dad) {
		t.Fatal("the card stays after every rule is approved")
	}
	var bad int
	if err := d.Sys.QueryRow(ctx, `SELECT count(*) FROM rule_version WHERE status = 'approved' AND (source_quote IS NULL OR approved_by IS NULL)`).Scan(&bad); err != nil || bad != 0 {
		t.Fatalf("approved without a citation: %d %v", bad, err)
	}
	st, raw = asha.raw("GET", "/invest/overview?fy=2025-26")
	if err := json.Unmarshal(raw, &o); st != 200 || err != nil || o.Rules.Drafts != 0 || o.Rules.Approved == 0 {
		t.Fatalf("overview after approval: %d %s", st, raw)
	}
}
