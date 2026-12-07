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

// run is toolRunner.run: one tool call's payload.
func (m *MCP) run(ctx context.Context, tool string, args map[string]any) (any, error) {
	return m.call(ctx, tool, args)
}

// accepts is toolRunner.accepts: connect first so the tool's schema is known. A tool whose schema
// lists no properties is assumed to accept the argument.
func (m *MCP) accepts(ctx context.Context, tool, arg string) (bool, error) {
	if arg == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Tools.CurrentUser == "" {
		m.Tools = ComposioTools
	}
	if err := m.connect(ctx); err != nil {
		return false, err
	}
	p := m.props[tool]
	return p == nil || p[arg], nil
}

func (m *MCP) tools() Tools {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Tools.CurrentUser == "" {
		m.Tools = ComposioTools
	}
	return m.Tools
}

func (m *MCP) CurrentUser(ctx context.Context) (User, error) {
	return readCurrentUser(ctx, m, m.tools().CurrentUser, "splitwise MCP")
}

func (m *MCP) Expenses(ctx context.Context, updatedAfter time.Time) ([]Expense, error) {
	return readExpenses(ctx, m, m.tools(), m.PageSize, updatedAfter, "splitwise MCP")
}

func (m *MCP) Friends(ctx context.Context) ([]Friend, error) {
	return readFriends(ctx, m, m.tools().Friends, "splitwise MCP")
}

func (m *MCP) Groups(ctx context.Context) ([]Group, error) {
	return readGroups(ctx, m, m.tools().Groups, "splitwise MCP")
}
