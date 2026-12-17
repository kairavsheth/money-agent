// Package telemetry sends product events, errors and AI call metrics to PostHog.
//
// Bank data never leaves through here. Events carry names, ids, counts, timings and model
// costs only: no amounts, merchants, SMS or mail text, prompts or model answers. Free text that
// must go (an error message) passes through Scrub first, which drops digit runs, emails, UPI ids
// and quoted values, and is clipped.
//
// It is off unless POSTHOG_API_KEY is set. Every function is safe to call when it is off.
package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// DefaultHost is PostHog's US cloud. Set POSTHOG_HOST for the EU cloud (https://eu.i.posthog.com).
const DefaultHost = "https://us.i.posthog.com"

// Backend is the distinct id of events that belong to no member (jobs, startup).
const Backend = "backend"

// Client batches events and posts them to PostHog's /batch/ endpoint.
type Client struct {
	Key     string
	Host    string
	Release string // the backend's build, sent as $app_version
	HTTP    *http.Client

	mu      sync.Mutex
	queue   []event
	wake    chan struct{}
	stopped chan struct{}
	once    sync.Once
}

type event struct {
	Event      string         `json:"event"`
	Properties map[string]any `json:"properties"`
	Timestamp  string         `json:"timestamp"`
	UUID       string         `json:"uuid"`
}

var (
	defMu sync.RWMutex
	def   *Client
)

// FromEnv builds a client from POSTHOG_API_KEY and POSTHOG_HOST, or returns nil when the key is
// not set.
func FromEnv() *Client {
	key := strings.TrimSpace(os.Getenv("POSTHOG_API_KEY"))
	if key == "" {
		return nil
	}
	host := strings.TrimRight(strings.TrimSpace(os.Getenv("POSTHOG_HOST")), "/")
	if host == "" {
		host = DefaultHost
	}
	return &Client{Key: key, Host: host, Release: os.Getenv("K_REVISION")}
}

// Init makes c the client the package functions use and starts its sender. Nil turns sending off.
func Init(c *Client) {
	if c != nil {
		c.start()
	}
	defMu.Lock()
	def = c
	defMu.Unlock()
}

// Default is the client set by Init, or nil.
func Default() *Client {
	defMu.RLock()
	defer defMu.RUnlock()
	return def
}

// Enabled reports whether events are being sent.
func Enabled() bool { return Default() != nil }

// PublicConfig is what the phone needs to send its own events: the project key (write-only by
// PostHog's design) and the host. Empty when telemetry is off.
func PublicConfig() (key, host string) {
	if c := Default(); c != nil {
		return c.Key, c.Host
	}
	return "", ""
}

func (c *Client) start() {
	c.once.Do(func() {
		if c.HTTP == nil {
			c.HTTP = &http.Client{Timeout: 10 * time.Second}
		}
		c.wake = make(chan struct{}, 1)
		c.stopped = make(chan struct{})
		go c.loop()
	})
}

// Capture queues one event. Backend events never create a PostHog person profile; the phone
// identifies its member itself.
func (c *Client) Capture(distinctID, name string, props map[string]any) {
	if c == nil {
		return
	}
	p := make(map[string]any, len(props)+6)
	for k, v := range props {
		p[k] = v
	}
	p["distinct_id"] = distinctID
	p["$lib"] = "money-agent-go"
	p["$process_person_profile"] = false
	p["$geoip_disable"] = true
	p["source"] = "backend"
	if c.Release != "" {
		p["$app_version"] = c.Release
	}
	ev := event{Event: name, Properties: p, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), UUID: uuid4()}
	c.mu.Lock()
	if len(c.queue) < 1000 { // a stuck PostHog never eats memory
		c.queue = append(c.queue, ev)
	}
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Client) loop() {
	for range c.wake {
		// Let a burst (one tick's jobs, one request's model calls) gather into one batch.
		time.Sleep(200 * time.Millisecond)
		c.send(context.Background())
	}
	close(c.stopped)
}

// Flush sends whatever is queued now; call it before the process exits.
func (c *Client) Flush(ctx context.Context) {
	if c == nil {
		return
	}
	c.send(ctx)
}

func (c *Client) send(ctx context.Context) {
	c.mu.Lock()
	batch := c.queue
	c.queue = nil
	c.mu.Unlock()
	for len(batch) > 0 {
		n := min(len(batch), 100)
		body, err := json.Marshal(map[string]any{"api_key": c.Key, "batch": batch[:n]})
		batch = batch[n:]
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(ctx, "POST", c.Host+"/batch/", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			resp, err := c.HTTP.Do(req)
			switch {
			case err != nil:
				c.warn("send", err.Error())
			case resp.StatusCode >= 300:
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
				resp.Body.Close()
				c.warn("send", fmt.Sprintf("HTTP %d: %s", resp.StatusCode, b))
			default:
				resp.Body.Close()
			}
		}
		cancel()
	}
}

// warn logs a failed send at Warn, which the slog handler never forwards, so a broken PostHog
// shows in Cloud Run's logs without looping back into the queue.
func (c *Client) warn(what, msg string) {
	slog.Default().Warn("posthog "+what+" failed", "err", msg)
}

// Pending reports whether events are waiting to be sent.
func (c *Client) Pending() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue) > 0
}

// Capture queues an event on the default client.
func Capture(distinctID, name string, props map[string]any) {
	Default().Capture(distinctID, name, props)
}

// Flush sends what the default client has queued.
func Flush(ctx context.Context) { Default().Flush(ctx) }

// Member is the distinct id the phone identifies a member by, so backend errors and the
// member's own app events line up.
func Member(id int64) string { return fmt.Sprintf("member:%d", id) }

// Household is the distinct id of events that belong to a household but no one member.
func Household(id int64) string {
	if id == 0 {
		return Backend
	}
	return fmt.Sprintf("household:%d", id)
}

// ---- AI calls ----

// AICall is one model call, as the router logs it.
type AICall struct {
	HouseholdID int64
	Task        string
	Model       string
	Provider    string
	Attempt     int
	Shadow      bool
	TokensIn    int
	TokensOut   int
	AudioMS     int64
	CostNanoUSD int64
	LatencyMS   int
	Outcome     string
	Error       string
	Subject     string // what the call was about ("raw_event:42"): ids only
	SpanID      string // this generation's id, so tool spans can name it as their parent; made when empty
	Kind        string // json, asr, decide, embed, tools
	MaxTokens   int
	HTTPStatus  int      // the provider's HTTP status on a failed call
	Tools       []string // tools the model could call (tool loops)
	ToolCalls   []string // tools it asked for on this step
	Step        int      // the step of a tool loop, from 1
	// Content, only sent when ContentFor allows it: the redacted input and the answer.
	Conversation bool
	System       string
	Input        string
	Output       string
}

// AI sends a model call as PostHog's $ai_generation event, grouped under the trace ctx carries
// (or a trace of its own). Prompts and answers go only when POSTHOG_AI_CONTENT allows it.
func AI(ctx context.Context, c AICall) {
	cl := Default()
	if cl == nil {
		return
	}
	tr := TraceFrom(ctx)
	traceID := ""
	if tr != nil {
		tr.ai.Add(1)
		if c.Outcome != "ok" && !c.Shadow {
			tr.failed.Store(true)
		}
		traceID = tr.ID
	} else {
		traceID = uuid4()
	}
	if c.SpanID == "" {
		c.SpanID = uuid4()
	}
	props := map[string]any{
		"$ai_trace_id":       traceID,
		"$ai_span_id":        c.SpanID,
		"$ai_model":          c.Model,
		"$ai_provider":       c.Provider,
		"$ai_input_tokens":   c.TokensIn,
		"$ai_output_tokens":  c.TokensOut,
		"$ai_latency":        float64(c.LatencyMS) / 1000,
		"$ai_total_cost_usd": float64(c.CostNanoUSD) / 1e9,
		"$ai_is_error":       c.Outcome != "ok",
		"$ai_span_name":      c.Task,
		"task":               c.Task,
		"outcome":            c.Outcome,
		"attempt":            c.Attempt,
		"shadow":             c.Shadow,
		"household_id":       c.HouseholdID,
	}
	if c.AudioMS > 0 {
		props["audio_ms"] = c.AudioMS
	}
	if c.Error != "" {
		props["$ai_error"] = Scrub(c.Error)
	}
	if c.Subject != "" {
		props["subject"] = Scrub(c.Subject)
	}
	if c.Kind != "" {
		props["kind"] = c.Kind
	}
	if c.MaxTokens > 0 {
		props["$ai_model_parameters"] = map[string]any{"max_tokens": c.MaxTokens}
	}
	if c.HTTPStatus != 0 {
		props["$ai_http_status"] = c.HTTPStatus
	}
	if len(c.Tools) > 0 {
		tools := make([]map[string]any, len(c.Tools))
		for i, n := range c.Tools {
			tools[i] = map[string]any{"type": "function", "function": map[string]any{"name": n}}
		}
		props["$ai_tools"] = tools
	}
	if c.Step > 0 {
		props["step"] = c.Step
		if len(c.ToolCalls) > 0 {
			props["$ai_stop_reason"] = "tool_use"
			props["tool_calls"] = c.ToolCalls
		} else if c.Outcome == "ok" {
			props["$ai_stop_reason"] = "end_turn"
		}
	}
	if ContentFor(c.Task, c.Conversation) {
		var in []map[string]any
		if c.System != "" {
			in = append(in, map[string]any{"role": "system", "content": clipText(c.System, 20000)})
		}
		if c.Input != "" {
			in = append(in, map[string]any{"role": "user", "content": clipText(c.Input, 20000)})
		}
		if in != nil {
			props["$ai_input"] = in
		}
		if c.Output != "" {
			props["$ai_output_choices"] = []map[string]any{{"role": "assistant", "content": clipText(c.Output, 20000)}}
		}
	}
	cl.Capture(tr.distinct(c.HouseholdID), "$ai_generation", props)
}

// ---- Errors ----

// Exception sends an error as a PostHog $exception. kind names where it happened ("request
// failed", "job failed: gmail_sync"); err's text is scrubbed. skip is how many callers to leave
// out of the stack, counted from the caller of Exception.
func Exception(distinctID, kind string, err error, props map[string]any, skip int) {
	cl := Default()
	if cl == nil || err == nil {
		return
	}
	cl.exception(distinctID, kind, err.Error(), props, stack(skip+3), "")
}

// Panic sends a recovered panic with the panicking goroutine's stack.
func Panic(distinctID string, v any, props map[string]any) {
	cl := Default()
	if cl == nil {
		return
	}
	cl.exception(distinctID, "panic", fmt.Sprint(v), props, stack(4), "panic")
}

func (c *Client) exception(distinctID, kind, msg string, props map[string]any, frames []map[string]any, mech string) {
	value := Scrub(msg)
	p := make(map[string]any, len(props)+3)
	for k, v := range props {
		p[k] = v
	}
	handled := mech != "panic"
	item := map[string]any{
		"type":       kind,
		"value":      value,
		"mechanism":  map[string]any{"handled": handled, "synthetic": false},
		"stacktrace": map[string]any{"type": "raw", "frames": frames},
	}
	p["$exception_list"] = []any{item}
	// Group by where and what, not by the ids inside the message (Scrub already took digits out),
	// so one failing route or job is one issue.
	sum := sha256.Sum256([]byte(kind + "\x00" + fingerprintText(value)))
	p["$exception_fingerprint"] = hex.EncodeToString(sum[:12])
	c.Capture(distinctID, "$exception", p)
}

func stack(skip int) []map[string]any {
	pcs := make([]uintptr, 32)
	n := runtime.Callers(skip, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	var out []map[string]any
	for {
		f, more := frames.Next()
		if f.Function != "" {
			out = append(out, map[string]any{
				"platform": "go", "function": f.Function, "filename": trimPath(f.File), "lineno": f.Line,
				"in_app": strings.Contains(f.Function, "money-agent"), "synthetic": false,
			})
		}
		if !more {
			break
		}
	}
	// PostHog lists frames oldest first, the failing call last.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func trimPath(f string) string {
	if i := strings.Index(f, "money-agent/"); i >= 0 {
		return f[i+len("money-agent/"):]
	}
	return f
}

// ---- Scrubbing ----

var (
	reEmail  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+`)
	reQuoted = regexp.MustCompile(`"[^"]{0,200}"|'[^']{0,200}'|=\([^)]{0,300}\)`)
	reMoney  = regexp.MustCompile(`(?i)(₹|rs\.?|inr)\s*[\d,]+(\.\d+)?`)
	reDigits = regexp.MustCompile(`\d[\d,.:/\-]{2,}\d|\d{3,}`)
	reSpace  = regexp.MustCompile(`\s+`)
)

// Scrub makes free text safe to send: emails and UPI ids, quoted values, amounts and any run of
// three or more digits (account and card numbers, phone numbers, ids, dates) are replaced, and
// the result is clipped to 300 characters.
func Scrub(s string) string {
	s = reEmail.ReplaceAllString(s, "<email>")
	s = reQuoted.ReplaceAllStringFunc(s, func(q string) string {
		if strings.HasPrefix(q, "=(") {
			return "=(…)"
		}
		return q[:1] + "…" + q[len(q)-1:]
	})
	s = reMoney.ReplaceAllString(s, "<amount>")
	s = reDigits.ReplaceAllString(s, "#")
	s = strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

var reAnyDigit = regexp.MustCompile(`\d+`)

func fingerprintText(s string) string { return reAnyDigit.ReplaceAllString(s, "#") }

func uuid4() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// ---- slog ----

// NoCapture marks a log record that already went to PostHog another way.
var NoCapture = slog.Bool("telemetry_skip", true)

// Handler wraps a slog handler so every Error-level record is also sent as an $exception.
// Only the record's message and its "err" value (scrubbed) are sent, never its other attributes.
func Handler(next slog.Handler) slog.Handler { return &handler{next: next} }

type handler struct {
	next  slog.Handler
	attrs []slog.Attr
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError && Enabled() {
		var errText string
		skip := false
		look := func(a slog.Attr) bool {
			switch a.Key {
			case "err", "error":
				errText = a.Value.String()
			case NoCapture.Key:
				skip = true
			}
			return true
		}
		for _, a := range h.attrs {
			look(a)
		}
		r.Attrs(look)
		if !skip {
			if errText == "" {
				errText = r.Message
			}
			var frames []map[string]any
			if r.PC != 0 {
				f, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
				frames = []map[string]any{{"platform": "go", "function": f.Function, "filename": trimPath(f.File),
					"lineno": f.Line, "in_app": true, "synthetic": false}}
			}
			Default().exception(Backend, r.Message, errText, map[string]any{"from": "log"}, frames, "")
		}
	}
	return h.next.Handle(ctx, r)
}

func (h *handler) WithAttrs(as []slog.Attr) slog.Handler {
	return &handler{next: h.next.WithAttrs(as), attrs: append(append([]slog.Attr{}, h.attrs...), as...)}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{next: h.next.WithGroup(name), attrs: h.attrs}
}

// ---- HTTP ----

// Middleware recovers panics and reports failed requests with the route, as $exception: server
// errors (5xx) as errors, and client errors (4xx) on a known route as warnings, since a 404 or 400
// the app caused is a bug too. 409 (an expected conflict) and requests no route matched (scanners
// on the public URL) are left out. Each request carries a trace for its model calls. Whatever the
// request queued is sent before it returns: Cloud Run throttles the CPU once a response is done,
// so a send left for later can wait until the next request, or be lost when the instance stops.
// A handler can attach the error and the member through Note.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, endTrace := StartTrace(r.Context(), r.Method+" "+r.URL.Path, 0)
		r = r.WithContext(ctx)
		sw := &statusWriter{ResponseWriter: w, trace: TraceFrom(ctx)}
		defer func() {
			defer flushNow()
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				sw.trace.SetName(route(r))
				endTrace(fmt.Errorf("panic"))
				Panic(sw.distinct(), v, map[string]any{"route": route(r)})
				slog.Default().Error("panic", "route", route(r), "err", fmt.Sprint(v), NoCapture.Key, true)
				if !sw.wrote {
					http.Error(sw, `{"error":"internal error"}`, 500)
				}
				return
			}
			sw.trace.SetName(route(r))
			var failed error
			if sw.status >= 500 {
				failed = fmt.Errorf("HTTP %d", sw.status)
			}
			endTrace(failed)
			if !Enabled() || !reportable(sw.status, r) {
				return
			}
			err := sw.err
			if err == nil {
				err = fmt.Errorf("HTTP %d", sw.status)
			}
			props := map[string]any{"route": route(r), "status": sw.status}
			kind := "request failed: " + route(r)
			if sw.status < 500 {
				props["$exception_level"] = "warning"
				kind = fmt.Sprintf("HTTP %d: %s", sw.status, route(r))
			}
			Default().exception(sw.distinct(), kind, err.Error(), props, sw.frames, "")
		}()
		next.ServeHTTP(sw, r)
	})
}

// reportable: server errors, and client errors on a route the mux knows (but not conflicts).
func reportable(status int, r *http.Request) bool {
	switch {
	case status >= 500:
		return true
	case status >= 400:
		return r.Pattern != "" && status != http.StatusConflict
	}
	return false
}

// flushNow sends what is queued, waiting at most a few seconds.
func flushNow() {
	c := Default()
	if !c.Pending() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Flush(ctx)
}

// Note attaches the error behind a failed response, and the member who made the request, so the
// middleware can report them. It does nothing outside Middleware.
func Note(w http.ResponseWriter, memberID int64, err error) {
	sw, ok := w.(*statusWriter)
	if !ok {
		return
	}
	if memberID != 0 {
		sw.member = memberID
		sw.trace.SetMember(memberID)
	}
	if err != nil {
		sw.err = err
		sw.frames = stack(3)
	}
}

func route(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return r.Method + " (unmatched)"
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
	member int64
	err    error
	frames []map[string]any
	trace  *Trace
}

func (w *statusWriter) distinct() string {
	if w.member != 0 {
		return Member(w.member)
	}
	return Backend
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = 200, true
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
