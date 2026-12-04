package splitwise

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Tools maps each API method to a tool on the MCP gateway and names the tool's arguments.
// ComposioTools is the default; any tool name can be overridden with an environment variable
// (see ToolsFromEnv) if a gateway names its tools differently.
//
//	method        tool                          arguments                       payload in the result
//	CurrentUser   SPLITWISE_GET_CURRENT_USER    -                               {"user": {...}}
//	Expenses      SPLITWISE_GET_EXPENSES        updated_after, limit, offset    {"expenses": [...]}
//	Friends       SPLITWISE_GET_FRIENDS         -                               {"friends": [...]}
//
// The payload is Splitwise's own response body, found wherever it sits in the tool result:
// Composio wraps it as {"data": {...}, "successful": true, "error": null} inside content[].text.
type Tools struct {
	CurrentUser string
	Expenses    string
	Friends     string

	// Argument names for Expenses. An argument the tool's input schema doesn't declare is not
	// sent: without updated_after every expense is read (sync skips versions it has seen), and
	// without limit/offset one call is made.
	ArgUpdatedAfter string
	ArgLimit        string
	ArgOffset       string
}

// ComposioTools is Composio's Splitwise toolkit.
var ComposioTools = Tools{
	CurrentUser:     "SPLITWISE_GET_CURRENT_USER",
	Expenses:        "SPLITWISE_GET_EXPENSES",
	Friends:         "SPLITWISE_GET_FRIENDS",
	ArgUpdatedAfter: "updated_after",
	ArgLimit:        "limit",
	ArgOffset:       "offset",
}

// ToolsFromEnv is ComposioTools with SPLITWISE_MCP_TOOL_CURRENT_USER, SPLITWISE_MCP_TOOL_EXPENSES
// and SPLITWISE_MCP_TOOL_FRIENDS applied when set.
func ToolsFromEnv(getenv func(string) string) Tools {
	t := ComposioTools
	for env, dst := range map[string]*string{
		"SPLITWISE_MCP_TOOL_CURRENT_USER": &t.CurrentUser,
		"SPLITWISE_MCP_TOOL_EXPENSES":     &t.Expenses,
		"SPLITWISE_MCP_TOOL_FRIENDS":      &t.Friends,
	} {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			*dst = v
		}
	}
	return t
}

// MCP reads Splitwise through a hosted MCP server, speaking MCP's Streamable HTTP transport:
// JSON-RPC 2.0 requests POSTed to one URL, each answered with either a JSON body or a short
// server-sent-event stream. The first call runs initialize, notifications/initialized and
// tools/list, and fails if a mapped tool is missing. It only ever calls the three read tools.
type MCP struct {
	URL        string
	AuthHeader string // e.g. "x-api-key"; "Authorization" sends "Bearer <key>"
	Key        string
	Tools      Tools
	HTTP       *http.Client
	PageSize   int // expenses per call; 0 means 100

	mu       sync.Mutex
	ready    bool
	session  string
	protocol string
	nextID   int64
	props    map[string]map[string]bool // tool -> declared arguments (nil: schema says nothing)
}

const mcpProtocolVersion = "2025-06-18"

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// errSessionGone is a 404 on a request that carried a session id: the server forgot the session.
var errSessionGone = errors.New("mcp session expired")

func (m *MCP) client() *http.Client {
	if m.HTTP != nil {
		return m.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// post sends one JSON-RPC message. For a request (id != 0) it returns the matching response's
// result; for a notification it returns nil.
func (m *MCP) post(ctx context.Context, id int64, method string, params any) (json.RawMessage, error) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if id != 0 {
		msg["id"] = id
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if m.Key != "" {
		h := m.AuthHeader
		if h == "" {
			h = DefaultMCPAuthHeader
		}
		v := m.Key
		if strings.EqualFold(h, "Authorization") && !strings.HasPrefix(v, "Bearer ") {
			v = "Bearer " + v
		}
		req.Header.Set(h, v)
	}
	if m.session != "" {
		req.Header.Set("Mcp-Session-Id", m.session)
	}
	if m.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", m.protocol)
	}
	resp, err := m.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("splitwise MCP %s: %w", method, err)
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		m.session = s
	}
	if resp.StatusCode == http.StatusNotFound && m.session != "" && method != "initialize" {
		return nil, errSessionGone
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("splitwise MCP %s: HTTP %d %s", method, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if id == 0 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, nil
	}
	var found *rpcMessage
	match := func(raw []byte) error {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			return nil
		}
		var msgs []rpcMessage
		if raw[0] == '[' {
			if err := json.Unmarshal(raw, &msgs); err != nil {
				return err
			}
		} else {
			var one rpcMessage
			if err := json.Unmarshal(raw, &one); err != nil {
				return err
			}
			msgs = []rpcMessage{one}
		}
		for i := range msgs {
			if msgs[i].Method == "" && string(msgs[i].ID) == fmt.Sprint(id) {
				found = &msgs[i]
			}
		}
		return nil
	}
	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "text/event-stream") {
		err = readSSE(resp.Body, func(data []byte) (bool, error) {
			if err := match(data); err != nil {
				return false, err
			}
			return found != nil, nil
		})
	} else {
		var b []byte
		b, err = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err == nil {
			err = match(b)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("splitwise MCP %s: reading response: %w", method, err)
	}
	if found == nil {
		return nil, fmt.Errorf("splitwise MCP %s: no response to request %d", method, id)
	}
	if found.Error != nil {
		return nil, fmt.Errorf("splitwise MCP %s: error %d: %s", method, found.Error.Code, found.Error.Message)
	}
	return found.Result, nil
}

// readSSE calls fn with each event's data until fn says it is done or the stream ends.
func readSSE(r io.Reader, fn func(data []byte) (done bool, err error)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	var data bytes.Buffer
	flush := func() (bool, error) {
		if data.Len() == 0 {
			return false, nil
		}
		b := append([]byte(nil), data.Bytes()...)
		data.Reset()
		return fn(b)
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if done, err := flush(); done || err != nil {
				return err
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(v, " "))
		}
		// event:, id:, retry: and comments are not needed here.
	}
	if err := sc.Err(); err != nil {
		return err
	}
	_, err := flush()
	return err
}

func (m *MCP) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	m.nextID++
	return m.post(ctx, m.nextID, method, params)
}

// connect runs the handshake once and checks the mapped tools exist.
func (m *MCP) connect(ctx context.Context) error {
	if m.ready {
		return nil
	}
	if m.URL == "" {
		return fmt.Errorf("splitwise MCP: no gateway URL")
	}
	m.session, m.protocol = "", ""
	res, err := m.request(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "money-agent", "version": "1"},
	})
	if err != nil {
		return err
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(res, &init); err != nil {
		return fmt.Errorf("splitwise MCP initialize: %w", err)
	}
	m.protocol = init.ProtocolVersion
	if _, err := m.post(ctx, 0, "notifications/initialized", nil); err != nil {
		return err
	}
	props := map[string]map[string]bool{}
	var cursor string
	for page := 0; page < 50; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		res, err := m.request(ctx, "tools/list", params)
		if err != nil {
			return err
		}
		var list struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &list); err != nil {
			return fmt.Errorf("splitwise MCP tools/list: %w", err)
		}
		for _, t := range list.Tools {
			var p map[string]bool
			if len(t.InputSchema.Properties) > 0 {
				p = map[string]bool{}
				for k := range t.InputSchema.Properties {
					p[k] = true
				}
			}
			props[t.Name] = p
		}
		if list.NextCursor == "" {
			break
		}
		cursor = list.NextCursor
	}
	var missing []string
	for _, w := range []struct{ name, env string }{
		{m.Tools.CurrentUser, "SPLITWISE_MCP_TOOL_CURRENT_USER"},
		{m.Tools.Expenses, "SPLITWISE_MCP_TOOL_EXPENSES"},
		{m.Tools.Friends, "SPLITWISE_MCP_TOOL_FRIENDS"},
	} {
		if _, ok := props[w.name]; !ok {
			missing = append(missing, fmt.Sprintf("%s (override with %s)", w.name, w.env))
		}
	}
	if len(missing) > 0 {
		have := make([]string, 0, len(props))
		for k := range props {
			have = append(have, k)
		}
		sort.Strings(have)
		return fmt.Errorf("splitwise MCP gateway is missing tool(s): %s; it offers: %s. "+
			"Enable these tools on the gateway's Splitwise server", strings.Join(missing, ", "), strings.Join(have, ", "))
	}
	m.props = props
	m.ready = true
	return nil
}

// call runs one tool (connecting first, and once more if the session expired) and returns the
// JSON payload it produced.
func (m *MCP) call(ctx context.Context, tool string, args map[string]any) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Tools.CurrentUser == "" {
		m.Tools = ComposioTools
	}
	var res json.RawMessage
	for attempt := 0; ; attempt++ {
		if err := m.connect(ctx); err != nil {
			return nil, err
		}
		if args == nil {
			args = map[string]any{}
		}
		var err error
		res, err = m.request(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
		if errors.Is(err, errSessionGone) && attempt == 0 {
			m.ready = false
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, fmt.Errorf("splitwise MCP %s: %w", tool, err)
	}
	var texts []string
	for _, c := range r.Content {
		if c.Type == "text" || c.Type == "" {
			texts = append(texts, c.Text)
		}
	}
	if r.IsError {
		return nil, fmt.Errorf("splitwise MCP %s failed: %s", tool, truncate(strings.Join(texts, " "), 300))
	}
	var payload any
	if len(r.StructuredContent) > 0 && string(r.StructuredContent) != "null" {
		if err := decodeJSON(r.StructuredContent, &payload); err != nil {
			return nil, fmt.Errorf("splitwise MCP %s: %w", tool, err)
		}
	} else {
		var parts []any
		for _, t := range texts {
			var v any
			if err := decodeJSON([]byte(t), &v); err != nil {
				continue // prose next to the JSON
			}
			parts = append(parts, v)
		}
		switch len(parts) {
		case 0:
			return nil, fmt.Errorf("splitwise MCP %s: no JSON in the result: %s", tool, truncate(strings.Join(texts, " "), 300))
		case 1:
			payload = parts[0]
		default:
			payload = parts
		}
	}
	if err := wrapperError(payload); err != nil {
		return nil, fmt.Errorf("splitwise MCP %s: %w", tool, err)
	}
	return payload, nil
}

func decodeJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// wrapperError reports a gateway's own failure flag: Composio answers {"successful": false,
// "error": "..."} when the Splitwise call behind the tool failed.
func wrapperError(v any) error {
	o, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if s, ok := o["successful"].(bool); ok && !s {
		msg := fmt.Sprint(o["error"])
		if o["error"] == nil {
			msg = "unsuccessful"
		}
		return errors.New(truncate(msg, 300))
	}
	return nil
}

// find walks the payload breadth-first for the first object holding key whose value passes ok.
// JSON text inside a string value (some gateways double-encode) is looked into as well.
func find(v any, key string, ok func(any) bool) (any, bool) {
	queue := []any{v}
	for steps := 0; len(queue) > 0 && steps < 10000; steps++ {
		cur := queue[0]
		queue = queue[1:]
		switch x := cur.(type) {
		case map[string]any:
			if val, has := x[key]; has && ok(val) {
				return val, true
			}
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys) // deterministic: "data" before anything else that sorts later
			for _, k := range keys {
				queue = append(queue, x[k])
			}
		case []any:
			queue = append(queue, x...)
		case string:
			s := strings.TrimSpace(x)
			if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
				var inner any
				if decodeJSON([]byte(s), &inner) == nil {
					queue = append(queue, inner)
				}
			}
		}
	}
	return nil, false
}

func isArray(v any) bool { _, ok := v.([]any); return ok }

func isUser(v any) bool {
	o, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, id := o["id"]
	return id
}

func convert(v any, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (m *MCP) CurrentUser(ctx context.Context) (User, error) {
	p, err := m.call(ctx, m.Tools.CurrentUser, nil)
	if err != nil {
		return User{}, err
	}
	v, ok := find(p, "user", isUser)
	if !ok {
		// A gateway that returns the user object itself.
		if o, isObj := p.(map[string]any); isObj && isUser(o) && o["first_name"] != nil {
			v, ok = o, true
		} else if d, found := find(p, "data", isUser); found {
			v, ok = d, true
		}
	}
	if !ok {
		return User{}, fmt.Errorf("splitwise MCP %s: no user in the result", m.Tools.CurrentUser)
	}
	var u User
	if err := convert(v, &u); err != nil {
		return User{}, fmt.Errorf("splitwise MCP %s: %w", m.Tools.CurrentUser, err)
	}
	if u.ID == 0 {
		return User{}, fmt.Errorf("splitwise MCP %s: user has no id", m.Tools.CurrentUser)
	}
	return u, nil
}

// declares reports whether a tool accepts an argument. A tool whose schema lists no properties
// is assumed to accept it.
func (m *MCP) declares(tool, arg string) bool {
	if arg == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.props[tool]
	return p == nil || p[arg]
}

func (m *MCP) Expenses(ctx context.Context, updatedAfter time.Time) ([]Expense, error) {
	// Connect first so the tool's schema is known.
	m.mu.Lock()
	if m.Tools.CurrentUser == "" {
		m.Tools = ComposioTools
	}
	err := m.connect(ctx)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	tool := m.Tools.Expenses
	limit := m.PageSize
	if limit <= 0 {
		limit = 100
	}
	paged := m.declares(tool, m.Tools.ArgLimit) && m.declares(tool, m.Tools.ArgOffset)
	var all []Expense
	seen := map[int64]bool{}
	for offset, page := 0, 0; page < 1000; offset, page = offset+limit, page+1 {
		args := map[string]any{}
		if !updatedAfter.IsZero() && m.declares(tool, m.Tools.ArgUpdatedAfter) {
			args[m.Tools.ArgUpdatedAfter] = updatedAfter.UTC().Format(time.RFC3339)
		}
		if paged {
			args[m.Tools.ArgLimit] = limit
			args[m.Tools.ArgOffset] = offset
		}
		p, err := m.call(ctx, tool, args)
		if err != nil {
			return nil, err
		}
		v, ok := find(p, "expenses", isArray)
		if !ok {
			return nil, fmt.Errorf("splitwise MCP %s: no expenses in the result", tool)
		}
		var es []Expense
		if err := convert(v, &es); err != nil {
			return nil, fmt.Errorf("splitwise MCP %s: %w", tool, err)
		}
		fresh := 0
		for _, e := range es {
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			all = append(all, e)
			fresh++
		}
		// The last page is short; a page with nothing new means the gateway ignored the offset.
		if !paged || len(es) < limit || fresh == 0 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("splitwise MCP %s: more than 1000 pages", tool)
}

func (m *MCP) Friends(ctx context.Context) ([]Friend, error) {
	p, err := m.call(ctx, m.Tools.Friends, nil)
	if err != nil {
		return nil, err
	}
	v, ok := find(p, "friends", isArray)
	if !ok {
		return nil, fmt.Errorf("splitwise MCP %s: no friends in the result", m.Tools.Friends)
	}
	var fs []Friend
	if err := convert(v, &fs); err != nil {
		return nil, fmt.Errorf("splitwise MCP %s: %w", m.Tools.Friends, err)
	}
	return fs, nil
}
