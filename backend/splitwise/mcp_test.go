package splitwise_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// fakeMCP is a Streamable HTTP MCP server shaped like Composio's Splitwise toolkit, serving the
// same synthetic data as fakeSplitwise.
type fakeMCP struct {
	data *fakeSplitwise
	sse  bool     // answer requests as an event stream instead of a JSON body
	omit []string // tools left out of tools/list

	mu           sync.Mutex
	sessions     int
	calls        map[string]int
	updatedAfter []string // updated_after of each expenses call
	expireOnce   bool     // forget the session once, after the first tool call
	dead         string   // the forgotten session
}

var composioTools = []map[string]any{
	{"name": "SPLITWISE_CREATE_EXPENSE", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"cost": map[string]any{"type": "string"}}}},
	{"name": "SPLITWISE_GET_CURRENT_USER", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
	{"name": "SPLITWISE_GET_EXPENSES", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{
		"group_id": map[string]any{"type": "integer"}, "friend_id": map[string]any{"type": "integer"},
		"dated_after": map[string]any{"type": "string"}, "dated_before": map[string]any{"type": "string"},
		"updated_after": map[string]any{"type": "string"}, "updated_before": map[string]any{"type": "string"},
		"limit": map[string]any{"type": "integer"}, "offset": map[string]any{"type": "integer"}}}},
	{"name": "SPLITWISE_GET_FRIENDS", "inputSchema": map[string]any{"type": "object"}},
	{"name": "SPLITWISE_GET_GROUPS", "inputSchema": map[string]any{"type": "object"}},
}

func (f *fakeMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Get("x-api-key") != "test-key" {
		w.WriteHeader(401)
		return
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.WriteHeader(406)
		return
	}
	var msg struct {
		ID     *int64          `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	b, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(b, &msg); err != nil {
		w.WriteHeader(400)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	session := fmt.Sprintf("sess-%d", f.sessions)
	if msg.Method == "initialize" {
		f.sessions++
		session = fmt.Sprintf("sess-%d", f.sessions)
		w.Header().Set("Mcp-Session-Id", session)
	} else if r.Header.Get("Mcp-Session-Id") != session || session == f.dead {
		w.WriteHeader(404)
		return
	} else if r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
		w.WriteHeader(400)
		return
	}
	if msg.ID == nil { // notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch msg.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "fake-composio", "version": "0"}}
	case "tools/list":
		var p struct {
			Cursor string `json:"cursor"`
		}
		json.Unmarshal(msg.Params, &p)
		var tools []map[string]any
		for _, t := range composioTools {
			skip := false
			for _, o := range f.omit {
				skip = skip || t["name"] == o
			}
			if !skip {
				tools = append(tools, t)
			}
		}
		// Two pages, to exercise nextCursor.
		if p.Cursor == "" {
			result = map[string]any{"tools": tools[:2], "nextCursor": "page2"}
		} else {
			result = map[string]any{"tools": tools[2:]}
		}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(msg.Params, &p)
		f.calls[p.Name]++
		var data any
		switch p.Name {
		case "SPLITWISE_GET_CURRENT_USER":
			data = map[string]any{"user": map[string]any{"id": me, "first_name": "Kairav", "last_name": nil}}
		case "SPLITWISE_GET_FRIENDS":
			data = map[string]any{"friends": f.data.friends[f.data.round]}
		case "SPLITWISE_GET_EXPENSES":
			ua, _ := p.Arguments["updated_after"].(string)
			if p.Arguments["offset"].(float64) == 0 {
				f.updatedAfter = append(f.updatedAfter, ua)
			}
			all := f.data.expenses[f.data.round]
			off, lim := int(p.Arguments["offset"].(float64)), int(p.Arguments["limit"].(float64))
			end := min(off+lim, len(all))
			page := []map[string]any{}
			if off < len(all) {
				page = all[off:end]
			}
			data = map[string]any{"expenses": page}
		default:
			result = map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "unknown tool " + p.Name}}}
		}
		if data != nil {
			wrapped, _ := json.Marshal(map[string]any{"data": data, "successful": true, "error": nil})
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": string(wrapped)}}}
		}
		if f.expireOnce {
			f.expireOnce = false
			f.dead = session
		}
	default:
		f.write(w, map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "error": map[string]any{"code": -32601, "message": "no such method"}})
		return
	}
	f.write(w, map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result})
}

func (f *fakeMCP) write(w http.ResponseWriter, resp map[string]any) {
	b, _ := json.Marshal(resp)
	if !f.sse {
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	// A progress notification first, then the response split over two data lines.
	fmt.Fprint(w, ": keep-alive\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
	s := string(b)
	cut := strings.Index(s, `"id"`) // between two JSON tokens, where the joining newline is whitespace
	fmt.Fprintf(w, "event: message\nid: 1\ndata: %s\ndata: %s\n\n", s[:cut], s[cut:])
}

func newMCP(t *testing.T, f *fakeMCP) *splitwise.MCP {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	// A small page so the fixtures' expenses take more than one call.
	return &splitwise.MCP{URL: srv.URL, AuthHeader: "x-api-key", Key: "test-key", Tools: splitwise.ComposioTools, PageSize: 3}
}

func TestSyncThroughMCP(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run("sse="+strconv.FormatBool(sse), func(t *testing.T) {
			var fm *fakeMCP
			testSync(t, func(t *testing.T, f *fakeSplitwise) splitwise.API {
				fm = &fakeMCP{data: f, sse: sse}
				return newMCP(t, fm)
			})
			// First sync reads everything; later ones pass the cursor minus the overlap.
			if len(fm.updatedAfter) < 3 || fm.updatedAfter[0] != "" || fm.updatedAfter[2] != "2026-11-20T09:58:00Z" {
				t.Fatalf("updated_after per sync: %q", fm.updatedAfter)
			}
			if fm.sessions != 1 {
				t.Fatalf("sessions: %d", fm.sessions)
			}
		})
	}
}

func TestMCPPaginatesAndReconnects(t *testing.T) {
	var exps []map[string]any
	for i := 1; i <= 7; i++ {
		exps = append(exps, map[string]any{"id": i, "description": "x", "cost": "10.0", "currency_code": "INR",
			"date": "2026-11-19T15:00:00Z", "updated_at": "2026-11-20T10:00:00Z", "users": []any{}, "repayments": []any{}})
	}
	fm := &fakeMCP{data: &fakeSplitwise{expenses: [][]map[string]any{exps}}, sse: true, expireOnce: true}
	api := newMCP(t, fm)
	ctx := context.Background()
	u, err := api.CurrentUser(ctx)
	if err != nil || u.ID != me || u.Name() != "Kairav" {
		t.Fatalf("current user: %+v %v", u, err)
	}
	got, err := api.Expenses(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 || got[6].ID != 7 || got[0].Cost != "10.0" {
		t.Fatalf("expenses: %+v", got)
	}
	if fm.calls["SPLITWISE_GET_EXPENSES"] != 3 || fm.sessions != 2 {
		t.Fatalf("calls %v, sessions %d", fm.calls, fm.sessions)
	}
}

func TestMCPMissingTool(t *testing.T) {
	fm := &fakeMCP{data: &fakeSplitwise{}, omit: []string{"SPLITWISE_GET_FRIENDS"}}
	api := newMCP(t, fm)
	_, err := api.CurrentUser(context.Background())
	if err == nil || !strings.Contains(err.Error(), "missing tool(s): SPLITWISE_GET_FRIENDS (override with SPLITWISE_MCP_TOOL_FRIENDS)") {
		t.Fatalf("err = %v", err)
	}
	if len(fm.calls) != 0 {
		t.Fatalf("a tool was called before the check: %v", fm.calls)
	}
}

func TestMCPToolError(t *testing.T) {
	fm := &fakeMCP{data: &fakeSplitwise{}}
	api := newMCP(t, fm)
	api.Tools.CurrentUser = "SPLITWISE_GET_GROUPS" // listed, but the fake fails it
	if _, err := api.CurrentUser(context.Background()); err == nil || !strings.Contains(err.Error(), "unknown tool SPLITWISE_GET_GROUPS") {
		t.Fatalf("err = %v", err)
	}
}

func TestTransport(t *testing.T) {
	mcp := splitwise.Transport{Kind: splitwise.TransportMCP, URLEnv: "SPLITWISE_MCP_URL_KAIRAV", KeyEnv: "SPLITWISE_MCP_KEY_KAIRAV", AuthHeader: "x-api-key"}
	for _, tr := range []splitwise.Transport{{Kind: splitwise.TransportREST, TokenEnv: "SPLITWISE_TOKEN_KAIRAV"}, mcp} {
		if err := tr.Validate(); err != nil {
			t.Fatal(err)
		}
		back, err := splitwise.ParseTransport(tr.String())
		if err != nil || back != tr {
			t.Fatalf("%q read back as %+v, %v", tr.String(), back, err)
		}
	}
	if mcp.String() != "mcp:url=SPLITWISE_MCP_URL_KAIRAV;key=SPLITWISE_MCP_KEY_KAIRAV;header=x-api-key" {
		t.Fatalf("stored form: %q", mcp.String())
	}
	env := map[string]string{"SPLITWISE_MCP_URL_KAIRAV": "https://gw.example/mcp", "SPLITWISE_MCP_TOOL_EXPENSES": "LIST_EXPENSES"}
	_, err := splitwise.NewAPI(mcp, 1, "", func(k string) string { return env[k] })
	if err == nil || !strings.Contains(err.Error(), "set SPLITWISE_MCP_KEY_KAIRAV") {
		t.Fatalf("missing key: %v", err)
	}
	env["SPLITWISE_MCP_KEY_KAIRAV"] = "k"
	api, err := splitwise.NewAPI(mcp, 1, "", func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if m := api.(*splitwise.MCP); m.Tools.Expenses != "LIST_EXPENSES" || m.Tools.Friends != "SPLITWISE_GET_FRIENDS" || m.URL != "https://gw.example/mcp" {
		t.Fatalf("mcp client: %+v", m)
	}
	if _, err := splitwise.ParseTransport("mcp:url=A;key=B;bogus=1"); err == nil {
		t.Fatal("unknown setting accepted")
	}
}
