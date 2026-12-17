package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestScrub(t *testing.T) {
	cases := map[string]string{
		"paid Rs. 1,234.50 to ravi@okhdfc":                    "paid <amount> to <email>",
		"a/c XX1234 debited ₹500":                             "a/c XX# debited <amount>",
		`invalid input syntax for type bigint: "SWIGGY 9876"`: `invalid input syntax for type bigint: "…"`,
		"Key (utr)=(412345678901) already exists":             "Key (utr)=(…) already exists",
		"call 9876543210 on 2026-12-15":                       "call # on #",
		"timeout after 30s":                                   "timeout after 30s",
	}
	for in, want := range cases {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Scrub(strings.Repeat("x", 400)); len([]rune(got)) != 301 {
		t.Errorf("not clipped: %d", len([]rune(got)))
	}
}

// fake collects what the client posts to /batch/.
type fake struct {
	mu     sync.Mutex
	events []map[string]any
}

func (f *fake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/batch/" {
			t.Errorf("path %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		var body struct {
			APIKey string           `json:"api_key"`
			Batch  []map[string]any `json:"batch"`
		}
		if err := json.Unmarshal(b, &body); err != nil {
			t.Error(err)
		}
		if body.APIKey != "phc_test" {
			t.Errorf("api_key %q", body.APIKey)
		}
		f.mu.Lock()
		f.events = append(f.events, body.Batch...)
		f.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setup(t *testing.T) (*fake, *Client) {
	f := &fake{}
	srv := f.server(t)
	// No sender loop: the test flushes by hand, so nothing races it.
	c := &Client{Key: "phc_test", Host: srv.URL, HTTP: srv.Client()}
	defMu.Lock()
	def = c
	defMu.Unlock()
	t.Cleanup(func() { Init(nil) })
	return f, c
}

func (f *fake) take(c *Client) []map[string]any {
	c.Flush(context.Background())
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.events
	f.events = nil
	return out
}

func props(ev map[string]any) map[string]any { return ev["properties"].(map[string]any) }

func TestAIEvent(t *testing.T) {
	f, c := setup(t)
	AI(context.Background(), AICall{HouseholdID: 1, Task: "sms_parse", Model: "gemma", Provider: "workers_ai", TokensIn: 100, TokensOut: 20,
		CostNanoUSD: 1500, LatencyMS: 2500, Outcome: "invalid", Error: `bad amount "₹4,999"`})
	evs := f.take(c)
	if len(evs) != 1 || evs[0]["event"] != "$ai_generation" {
		t.Fatalf("events %v", evs)
	}
	p := props(evs[0])
	if p["distinct_id"] != "household:1" || p["$ai_model"] != "gemma" || p["$ai_latency"] != 2.5 ||
		p["$ai_is_error"] != true || p["$process_person_profile"] != false {
		t.Errorf("props %v", p)
	}
	if p["$ai_total_cost_usd"].(float64) != 1.5e-6 {
		t.Errorf("cost %v", p["$ai_total_cost_usd"])
	}
	if strings.Contains(p["$ai_error"].(string), "4,999") {
		t.Errorf("amount leaked: %v", p["$ai_error"])
	}
	for k := range p {
		if k == "$ai_input" || k == "$ai_output_choices" {
			t.Errorf("prompt or answer sent: %s", k)
		}
	}
}

func TestMiddleware(t *testing.T) {
	f, c := setup(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) {
		Note(w, 7, nil)
		Note(w, 0, errors.New(`insert failed for 9876543210`))
		w.WriteHeader(500)
	})
	mux.HandleFunc("GET /panic", func(w http.ResponseWriter, r *http.Request) { panic("nil map") })
	mux.HandleFunc("GET /ok", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	h := Middleware(mux)
	for _, path := range []string{"/boom", "/panic", "/ok"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if want := map[string]int{"/boom": 500, "/panic": 500, "/ok": 200}[path]; rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	evs := f.take(c)
	if len(evs) != 2 {
		t.Fatalf("want 2 exceptions, got %v", evs)
	}
	boom := props(evs[0])
	ex := boom["$exception_list"].([]any)[0].(map[string]any)
	if boom["distinct_id"] != "member:7" || boom["route"] != "GET /boom" || ex["value"] != "insert failed for #" {
		t.Errorf("boom %v", boom)
	}
	if ex["type"] != "request failed: GET /boom" {
		t.Errorf("type %v", ex["type"])
	}
	pan := props(evs[1])
	pex := pan["$exception_list"].([]any)[0].(map[string]any)
	if pex["type"] != "panic" || pex["mechanism"].(map[string]any)["handled"] != false {
		t.Errorf("panic %v", pex)
	}
}

func TestSlogHandler(t *testing.T) {
	f, c := setup(t)
	log := slog.New(Handler(slog.NewTextHandler(io.Discard, nil)))
	log.Error("gmail link callback", "err", errors.New("token for a@b.com refused"), "merchant", "SWIGGY")
	log.Error("request failed", "err", "x", NoCapture)
	log.Warn("only a warning", "err", "y")
	evs := f.take(c)
	if len(evs) != 1 {
		t.Fatalf("want 1, got %v", evs)
	}
	p := props(evs[0])
	ex := p["$exception_list"].([]any)[0].(map[string]any)
	if ex["type"] != "gmail link callback" || ex["value"] != "token for <email> refused" {
		t.Errorf("ex %v", ex)
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "SWIGGY") {
		t.Error("other log attributes must not be sent")
	}
}

func TestOff(t *testing.T) {
	Init(nil)
	AI(context.Background(), AICall{Task: "x"})
	Capture("a", "b", nil)
	Exception("a", "b", errors.New("c"), nil, 0)
	rec := httptest.NewRecorder()
	Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })).
		ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if k, _ := PublicConfig(); k != "" {
		t.Error("key while off")
	}
}

func TestMiddlewareClientErrors(t *testing.T) {
	f, c := setup(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /txn/{id}", func(w http.ResponseWriter, r *http.Request) {
		Note(w, 3, errors.New("no rows in result set"))
		w.WriteHeader(404)
	})
	mux.HandleFunc("POST /busy", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(409) })
	h := Middleware(mux)
	for _, req := range []*http.Request{httptest.NewRequest("GET", "/txn/42", nil),
		httptest.NewRequest("POST", "/busy", nil), httptest.NewRequest("GET", "/wp-login.php", nil)} {
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	evs := f.take(c)
	if len(evs) != 1 {
		t.Fatalf("want only the known route's 404, got %v", evs)
	}
	p := props(evs[0])
	ex := p["$exception_list"].([]any)[0].(map[string]any)
	if p["$exception_level"] != "warning" || p["route"] != "GET /txn/{id}" || p["distinct_id"] != "member:3" ||
		ex["type"] != "HTTP 404: GET /txn/{id}" || ex["value"] != "no rows in result set" {
		t.Errorf("404 %v", p)
	}
}

func TestTrace(t *testing.T) {
	f, c := setup(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ask", func(w http.ResponseWriter, r *http.Request) {
		Note(w, 5, nil)
		gen := NewID()
		AI(r.Context(), AICall{HouseholdID: 1, Task: "chat", Model: "haiku", Outcome: "ok", SpanID: gen, Step: 1,
			Tools: []string{"list_txns"}, ToolCalls: []string{"list_txns"}, Conversation: true, Input: "what did I spend"})
		ToolSpan(r.Context(), 1, "list_txns", gen, time.Now(), nil)
		AI(r.Context(), AICall{HouseholdID: 1, Task: "chat", Model: "haiku", Outcome: "ok", Step: 2, Conversation: true})
		w.Write([]byte("{}"))
	})
	Middleware(mux).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/ask", nil))
	evs := f.take(c)
	if len(evs) != 4 {
		t.Fatalf("want 2 generations, a span and a trace, got %d: %v", len(evs), evs)
	}
	byName := map[string][]map[string]any{}
	for _, e := range evs {
		byName[e["event"].(string)] = append(byName[e["event"].(string)], props(e))
	}
	tr := byName["$ai_trace"][0]
	id := tr["$ai_trace_id"]
	if tr["$ai_span_name"] != "POST /ask" || tr["ai_calls"] != float64(2) || tr["distinct_id"] != "member:5" {
		t.Errorf("trace %v", tr)
	}
	g := byName["$ai_generation"][0]
	if g["$ai_trace_id"] != id || g["$ai_stop_reason"] != "tool_use" || g["distinct_id"] != "member:5" {
		t.Errorf("generation %v", g)
	}
	if _, ok := g["$ai_input"]; ok {
		t.Error("content sent while POSTHOG_AI_CONTENT is unset")
	}
	sp := byName["$ai_span"][0]
	if sp["$ai_trace_id"] != id || sp["$ai_parent_id"] != g["$ai_span_id"] || sp["$ai_span_name"] != "list_txns" {
		t.Errorf("span %v", sp)
	}
}

func TestAIContent(t *testing.T) {
	f, c := setup(t)
	t.Setenv("POSTHOG_AI_CONTENT", "chat")
	AI(context.Background(), AICall{Task: "chat", Outcome: "ok", Conversation: true, Input: "hi", Output: `{"answer":"x"}`})
	AI(context.Background(), AICall{Task: "sms_parse", Outcome: "ok", Input: "debited", Output: "{}"})
	evs := f.take(c)
	if _, ok := props(evs[0])["$ai_input"]; !ok {
		t.Error("chat content missing")
	}
	if _, ok := props(evs[1])["$ai_input"]; ok {
		t.Error("sms content sent under chat")
	}
}
