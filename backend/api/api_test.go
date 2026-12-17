package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/books"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/testdb"
	"github.com/kairavsheth/money-agent/backend/tick"
)

type phone struct {
	t      *testing.T
	srv    *httptest.Server
	priv   ed25519.PrivateKey
	device int64
}

func (p *phone) do(method, path, contentType string, body []byte) (int, map[string]any) {
	p.t.Helper()
	req, _ := http.NewRequest(method, p.srv.URL+path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if p.priv != nil {
		req.Header.Set(auth.HeaderDevice, strconv.FormatInt(p.device, 10))
		auth.Sign(p.priv, req, body, time.Now())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (p *phone) json(method, path string, v any) (int, map[string]any) {
	b, _ := json.Marshal(v)
	return p.do(method, path, "application/json", b)
}

func register(t *testing.T, srv *httptest.Server, code string) *phone {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	p := &phone{t: t, srv: srv}
	st, out := p.json("POST", "/devices/register", map[string]any{
		"invite_code": code, "public_key": base64.StdEncoding.EncodeToString(pub), "label": "test"})
	if st != 201 {
		t.Fatalf("register: %d %v", st, out)
	}
	p.priv, p.device = priv, int64(out["device_id"].(float64))
	return p
}

type okScheduler struct{}

func (okScheduler) Verify(_ context.Context, r *http.Request) error {
	if r.Header.Get("Authorization") != "Bearer good" {
		return auth.ErrUnauthorized
	}
	return nil
}

func TestAPI(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var adminCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	py := os.Getenv("BEANCHECK_PYTHON")
	if py == "" {
		py = "python3"
	}
	runner := &tick.Runner{Sys: d.Sys, App: d.App, Store: storage.Local{Dir: t.TempDir()},
		Checker: books.Checker{Command: []string{py, "../books/beancheck.py"}}}
	s := &api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Tick: runner}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	dad := register(t, srv, adminCode)
	if st, _ := (&phone{t: t, srv: srv}).json("GET", "/accounts", nil); st != 401 {
		t.Fatalf("unsigned request: %d", st)
	}
	// A tampered signature fails.
	bad := *dad
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	bad.priv = otherKey
	if st, _ := bad.do("GET", "/accounts", "", nil); st != 401 {
		t.Fatalf("bad signature: %d", st)
	}

	st, out := dad.json("POST", "/household/invite", map[string]any{"display_name": "Kairav"})
	if st != 201 {
		t.Fatalf("invite: %d %v", st, out)
	}
	kairav := register(t, srv, out["code"].(string))
	if st, _ := kairav.json("POST", "/household/invite", map[string]any{"display_name": "Stranger"}); st != 403 {
		t.Fatalf("member inviting: %d", st)
	}

	st, acct := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"})
	if st != 201 {
		t.Fatalf("create account: %d %v", st, acct)
	}
	if st, out := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"}); st != 409 {
		t.Fatalf("duplicate account: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/accounts", map[string]any{"kind": "boat", "institution": "X"}); st != 400 {
		t.Fatalf("bad kind: %d %v", st, out)
	}

	// Statement upload.
	csvData, _ := os.ReadFile("../../testdata/statements/bank_nov.csv")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("account_id", strconv.Itoa(int(acct["id"].(float64))))
	fw, _ := mw.CreateFormFile("file", "nov.csv")
	fw.Write(csvData)
	mw.Close()
	st, out = kairav.do("POST", "/statements", mw.FormDataContentType(), body.Bytes())
	if st != 201 || out["rows_new"].(float64) != 6 {
		t.Fatalf("statement: %d %v", st, out)
	}
	// Dad cannot see it.
	if st, out := dad.json("GET", "/accounts", nil); st != 200 || len(out["accounts"].([]any)) != 0 {
		t.Fatalf("Dad's accounts: %d %v", st, out)
	}

	// The admin runs one job now; its schedule stays as it was.
	if st, out := dad.json("POST", "/admin/jobs/settlements/run", nil); st != 200 || out["ok"] != true {
		t.Fatalf("run now: %d %v", st, out)
	}
	var before, after time.Time
	if err := d.Sys.QueryRow(ctx, `SELECT next_run_at FROM job WHERE kind = 'settlements'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if st, _ := dad.json("POST", "/admin/jobs/settlements/run", nil); st != 200 {
		t.Fatalf("second run now: %d", st)
	}
	if err := d.Sys.QueryRow(ctx, `SELECT next_run_at FROM job WHERE kind = 'settlements'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !before.Equal(after) {
		t.Fatalf("schedule moved: %v -> %v", before, after)
	}
	var claimedAfter *time.Time
	if err := d.Sys.QueryRow(ctx, `SELECT claimed_until FROM job WHERE kind = 'settlements'`).Scan(&claimedAfter); err != nil || claimedAfter != nil {
		t.Fatalf("run now left the job claimed: %v %v", claimedAfter, err)
	}
	// A job the tick is running right now (claimed, not finished) is refused, and nothing moves.
	if _, err := d.Sys.Exec(ctx, `UPDATE job SET claimed_until = now() + interval '10 minutes' WHERE kind = 'settlements'`); err != nil {
		t.Fatal(err)
	}
	if st, _ := dad.json("POST", "/admin/jobs/settlements/run", nil); st != 409 {
		t.Fatalf("run now on a running job: %d", st)
	}
	if err := d.Sys.QueryRow(ctx, `SELECT next_run_at FROM job WHERE kind = 'settlements'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !before.Equal(after) {
		t.Fatalf("schedule moved while running: %v -> %v", before, after)
	}
	// A lease that ran out (a crashed tick) doesn't block it.
	if _, err := d.Sys.Exec(ctx, `UPDATE job SET claimed_until = now() - interval '1 minute' WHERE kind = 'settlements'`); err != nil {
		t.Fatal(err)
	}
	if st, _ := dad.json("POST", "/admin/jobs/settlements/run", nil); st != 200 {
		t.Fatalf("run now after an old lease: %d", st)
	}
	if st, _ := dad.json("GET", "/funds/999999", nil); st != 404 {
		t.Fatalf("funds view of no account: %d", st)
	}
	if st, _ := dad.json("POST", "/admin/jobs/no_such_job/run", nil); st != 409 {
		t.Fatalf("unknown job: %d", st)
	}

	// /tick needs the scheduler's token.
	req, _ := http.NewRequest("POST", srv.URL+"/tick", nil)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated tick: %d", resp.StatusCode)
	}
	if err := exec.Command(py, "-c", "import beancount").Run(); err != nil {
		t.Log("beancount not installed: skipping the /tick books run")
		return
	}
	req, _ = http.NewRequest("POST", srv.URL+"/tick", nil)
	req.Header.Set("Authorization", "Bearer good")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tr struct{ Jobs []tick.JobResult }
	json.NewDecoder(resp.Body).Decode(&tr)
	resp.Body.Close()
	kinds := map[string]tick.JobResult{}
	for _, j := range tr.Jobs {
		kinds[j.Kind] = j
	}
	if !kinds["books_check"].OK {
		t.Fatalf("books job: %+v", kinds["books_check"])
	}
	if b := kinds["backup"]; b.OK || b.Error == "" {
		t.Fatalf("backup without a key should fail loudly: %+v", b)
	}
	// Nothing is due on a second tick.
	req, _ = http.NewRequest("POST", srv.URL+"/tick", nil)
	req.Header.Set("Authorization", "Bearer good")
	resp, _ = http.DefaultClient.Do(req)
	json.NewDecoder(resp.Body).Decode(&tr)
	if len(tr.Jobs) != 0 {
		t.Fatalf("second tick ran %d jobs", len(tr.Jobs))
	}
}
