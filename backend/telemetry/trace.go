package telemetry

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AI traces. PostHog's LLM analytics groups model calls by $ai_trace_id: one trace is one thing
// the app did (a phone request, a tick job, a router call made from neither), its generations are
// the model steps, and its spans are the tools the model called. A trace event is sent at the end
// only when the trace held at least one model call, so requests and jobs without AI cost nothing.

type traceKey struct{}

// Trace is one unit of work that model calls are grouped under.
type Trace struct {
	ID          string
	start       time.Time
	householdID int64
	member      atomic.Int64
	ai          atomic.Int32
	failed      atomic.Bool
	mu          sync.Mutex
	name        string
}

// StartTrace starts a trace named name ("POST /ask", "job:gmail_sync", "task:extract") for a
// household (0 when none) and returns the context that carries it. Call end once, with the
// work's error, when the work is over.
func StartTrace(ctx context.Context, name string, householdID int64) (context.Context, func(error)) {
	tr := &Trace{ID: uuid4(), start: time.Now(), householdID: householdID, name: name}
	return context.WithValue(ctx, traceKey{}, tr), tr.end
}

// TraceFrom is the trace ctx carries, or nil.
func TraceFrom(ctx context.Context) *Trace {
	if ctx == nil {
		return nil
	}
	tr, _ := ctx.Value(traceKey{}).(*Trace)
	return tr
}

// SetName renames the trace (a request learns its route only once the mux has matched it).
func (t *Trace) SetName(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.name = name
	t.mu.Unlock()
}

// SetMember names the member the work is for, so AI events line up with their phone's events.
func (t *Trace) SetMember(id int64) {
	if t != nil && id != 0 {
		t.member.Store(id)
	}
}

func (t *Trace) distinct(householdID int64) string {
	if t != nil {
		if m := t.member.Load(); m != 0 {
			return Member(m)
		}
		if householdID == 0 {
			householdID = t.householdID
		}
	}
	return Household(householdID)
}

func (t *Trace) end(err error) {
	if t == nil || t.ai.Load() == 0 {
		return
	}
	cl := Default()
	if cl == nil {
		return
	}
	t.mu.Lock()
	name := t.name
	t.mu.Unlock()
	props := map[string]any{
		"$ai_trace_id":  t.ID,
		"$ai_span_name": name,
		"$ai_latency":   time.Since(t.start).Seconds(),
		"$ai_is_error":  err != nil || t.failed.Load(),
		"ai_calls":      int(t.ai.Load()),
		"household_id":  t.householdID,
	}
	if err != nil {
		props["$ai_error"] = Scrub(err.Error())
	}
	cl.Capture(t.distinct(0), "$ai_trace", props)
}

// ToolSpan sends one tool the model called as an $ai_span under the generation that asked for
// it. Only the tool's name, timing and whether it failed go; never its input or output.
func ToolSpan(ctx context.Context, householdID int64, tool, parentID string, started time.Time, err error) {
	cl := Default()
	tr := TraceFrom(ctx)
	if cl == nil || tr == nil {
		return
	}
	props := map[string]any{
		"$ai_trace_id":  tr.ID,
		"$ai_span_id":   uuid4(),
		"$ai_parent_id": parentID,
		"$ai_span_name": tool,
		"$ai_span_type": "tool",
		"$ai_latency":   time.Since(started).Seconds(),
		"$ai_is_error":  err != nil,
		"household_id":  householdID,
	}
	if err != nil {
		props["$ai_error"] = Scrub(err.Error())
	}
	cl.Capture(tr.distinct(householdID), "$ai_span", props)
}

// NewID is a fresh id for a generation, so tool spans can name it as their parent.
func NewID() string { return uuid4() }

// AI content. Prompts and answers stay out of PostHog unless POSTHOG_AI_CONTENT says otherwise:
// "chat" sends them for conversation tasks only (Ask, chat, weekly review), "all" for every task.
// What goes is the router's input, which is already redacted, and the model's answer; both are
// clipped.

// ContentFor reports whether a task's prompt and answer may be sent.
func ContentFor(task string, conversation bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("POSTHOG_AI_CONTENT"))) {
	case "all":
		return true
	case "chat":
		return conversation
	}
	return false
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
