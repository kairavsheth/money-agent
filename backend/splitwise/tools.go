package splitwise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Tools maps each API method to a Splitwise toolkit tool (on an MCP gateway or Composio's REST
// API) and names the tool's arguments.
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
	Groups      string // SPLITWISE_GET_GROUPS: {"groups": [...]}, used for the split question only
	// CreateExpense adds an expense the member confirmed (SPLITWISE_CREATE_EXPENSE): never run
	// without the member's tap on a draft.
	CreateExpense string
	// DeleteExpense removes an expense this app added (SPLITWISE_DELETE_EXPENSE): only to undo a
	// settle-up the member recorded here, on their tap.
	DeleteExpense string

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
	Groups:          "SPLITWISE_GET_GROUPS",
	CreateExpense:   "SPLITWISE_CREATE_EXPENSE",
	DeleteExpense:   "SPLITWISE_DELETE_EXPENSE",
	ArgUpdatedAfter: "updated_after",
	ArgLimit:        "limit",
	ArgOffset:       "offset",
}

// ToolsFromEnv is ComposioTools with SPLITWISE_MCP_TOOL_CURRENT_USER, SPLITWISE_MCP_TOOL_EXPENSES
// and SPLITWISE_MCP_TOOL_FRIENDS applied when set.
func ToolsFromEnv(getenv func(string) string) Tools {
	t := ComposioTools
	for env, dst := range map[string]*string{
		"SPLITWISE_MCP_TOOL_CURRENT_USER":   &t.CurrentUser,
		"SPLITWISE_MCP_TOOL_EXPENSES":       &t.Expenses,
		"SPLITWISE_MCP_TOOL_FRIENDS":        &t.Friends,
		"SPLITWISE_MCP_TOOL_GROUPS":         &t.Groups,
		"SPLITWISE_MCP_TOOL_CREATE_EXPENSE": &t.CreateExpense,
	} {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			*dst = v
		}
	}
	return t
}

// toolRunner is one way of running the toolkit's read tools: an MCP gateway (MCP) or Composio's
// tool-execution API (ComposioAPI). The readers below turn tool payloads into Splitwise types, so
// both paths page, unwrap and decode the same way.
type toolRunner interface {
	// run executes one tool and returns its JSON payload (decoded with UseNumber).
	run(ctx context.Context, tool string, args map[string]any) (any, error)
	// accepts reports whether the tool's input schema declares arg; only declared arguments are sent.
	accepts(ctx context.Context, tool, arg string) (bool, error)
}

func readCurrentUser(ctx context.Context, r toolRunner, tool, label string) (User, error) {
	p, err := r.run(ctx, tool, nil)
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
		return User{}, fmt.Errorf("%s %s: no user in the result", label, tool)
	}
	var u User
	if err := convert(v, &u); err != nil {
		return User{}, fmt.Errorf("%s %s: %w", label, tool, err)
	}
	if u.ID == 0 {
		return User{}, fmt.Errorf("%s %s: user has no id", label, tool)
	}
	return u, nil
}

// readExpenses pages through the expenses tool. Without limit/offset in the tool's schema one call
// is made; without updated_after every expense is read (sync skips versions it has seen).
func readExpenses(ctx context.Context, r toolRunner, t Tools, pageSize int, updatedAfter time.Time, label string) ([]Expense, error) {
	tool := t.Expenses
	limit := pageSize
	if limit <= 0 {
		limit = 100
	}
	hasLimit, err := r.accepts(ctx, tool, t.ArgLimit)
	if err != nil {
		return nil, err
	}
	hasOffset, err := r.accepts(ctx, tool, t.ArgOffset)
	if err != nil {
		return nil, err
	}
	hasAfter, err := r.accepts(ctx, tool, t.ArgUpdatedAfter)
	if err != nil {
		return nil, err
	}
	paged := hasLimit && hasOffset
	var all []Expense
	seen := map[int64]bool{}
	for offset, page := 0, 0; page < 1000; offset, page = offset+limit, page+1 {
		args := map[string]any{}
		if !updatedAfter.IsZero() && hasAfter {
			args[t.ArgUpdatedAfter] = updatedAfter.UTC().Format(time.RFC3339)
		}
		if paged {
			args[t.ArgLimit] = limit
			args[t.ArgOffset] = offset
		}
		p, err := r.run(ctx, tool, args)
		if err != nil {
			return nil, err
		}
		v, ok := find(p, "expenses", isArray)
		if !ok {
			return nil, fmt.Errorf("%s %s: no expenses in the result", label, tool)
		}
		var es []Expense
		if err := convert(v, &es); err != nil {
			return nil, fmt.Errorf("%s %s: %w", label, tool, err)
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
		// The last page is short; a page with nothing new means the tool ignored the offset.
		if !paged || len(es) < limit || fresh == 0 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("%s %s: more than 1000 pages", label, tool)
}

func readFriends(ctx context.Context, r toolRunner, tool, label string) ([]Friend, error) {
	p, err := r.run(ctx, tool, nil)
	if err != nil {
		return nil, err
	}
	v, ok := find(p, "friends", isArray)
	if !ok {
		return nil, fmt.Errorf("%s %s: no friends in the result", label, tool)
	}
	var fs []Friend
	if err := convert(v, &fs); err != nil {
		return nil, fmt.Errorf("%s %s: %w", label, tool, err)
	}
	return fs, nil
}

func readGroups(ctx context.Context, r toolRunner, tool, label string) ([]Group, error) {
	if tool == "" {
		tool = ComposioTools.Groups
	}
	p, err := r.run(ctx, tool, nil)
	if err != nil {
		return nil, err
	}
	v, ok := find(p, "groups", isArray)
	if !ok {
		return nil, fmt.Errorf("%s %s: no groups in the result", label, tool)
	}
	var gs []Group
	if err := convert(v, &gs); err != nil {
		return nil, fmt.Errorf("%s %s: %w", label, tool, err)
	}
	return gs, nil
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
