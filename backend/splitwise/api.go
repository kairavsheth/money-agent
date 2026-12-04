package splitwise

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// API is what sync and the balance check read from Splitwise. Two implementations exist: Client
// talks to Splitwise's REST API directly (needs an API key, which Splitwise only gives Pro
// accounts), and MCP reaches the same data through a hosted MCP gateway (Composio) that holds an
// OAuth grant on the member's account.
type API interface {
	CurrentUser(ctx context.Context) (User, error)
	// Expenses returns every expense updated after t (deleted ones included); a zero t means all.
	Expenses(ctx context.Context, updatedAfter time.Time) ([]Expense, error)
	Friends(ctx context.Context) ([]Friend, error)
}

var (
	_ API = (*Client)(nil)
	_ API = (*MCP)(nil)
)

// Transport is how one connection reaches Splitwise. Only names of environment variables are
// stored, never a key or a URL.
//
// It is kept in splitwise_connection.token_env: a bare variable name means the REST API with the
// key in that variable; an MCP connection is written as
//
//	mcp:url=SPLITWISE_MCP_URL_KAIRAV;key=SPLITWISE_MCP_KEY_KAIRAV;header=x-api-key
type Transport struct {
	Kind       string // TransportREST or TransportMCP
	TokenEnv   string // REST: variable holding the Splitwise API key
	URLEnv     string // MCP: variable holding the gateway URL
	KeyEnv     string // MCP: variable holding the gateway key
	AuthHeader string // MCP: header the key goes in (Authorization gets "Bearer ")
}

const (
	TransportREST = "rest"
	TransportMCP  = "mcp"

	DefaultMCPAuthHeader = "x-api-key"
)

// ParseTransport reads a stored token_env value.
func ParseTransport(s string) (Transport, error) {
	rest, ok := strings.CutPrefix(s, "mcp:")
	if !ok {
		if s == "" {
			return Transport{}, fmt.Errorf("splitwise connection has no key variable")
		}
		return Transport{Kind: TransportREST, TokenEnv: s}, nil
	}
	t := Transport{Kind: TransportMCP, AuthHeader: DefaultMCPAuthHeader}
	for _, kv := range strings.Split(rest, ";") {
		k, v, _ := strings.Cut(kv, "=")
		switch strings.TrimSpace(k) {
		case "url":
			t.URLEnv = strings.TrimSpace(v)
		case "key":
			t.KeyEnv = strings.TrimSpace(v)
		case "header":
			t.AuthHeader = strings.TrimSpace(v)
		case "":
		default:
			return Transport{}, fmt.Errorf("splitwise connection %q: unknown setting %q", s, k)
		}
	}
	if t.URLEnv == "" || t.KeyEnv == "" || t.AuthHeader == "" {
		return Transport{}, fmt.Errorf("splitwise connection %q needs url, key and header", s)
	}
	return t, nil
}

// String is the token_env value that ParseTransport reads back.
func (t Transport) String() string {
	if t.Kind == TransportMCP {
		h := t.AuthHeader
		if h == "" {
			h = DefaultMCPAuthHeader
		}
		return fmt.Sprintf("mcp:url=%s;key=%s;header=%s", t.URLEnv, t.KeyEnv, h)
	}
	return t.TokenEnv
}

// Validate checks the names can be stored and read back.
func (t Transport) Validate() error {
	bad := func(s string) bool { return s == "" || strings.ContainsAny(s, ";=: \t\n") }
	switch t.Kind {
	case TransportREST:
		if bad(t.TokenEnv) {
			return fmt.Errorf("invalid key variable name %q", t.TokenEnv)
		}
	case TransportMCP:
		if bad(t.URLEnv) || bad(t.KeyEnv) || bad(t.AuthHeader) {
			return fmt.Errorf("invalid MCP settings: url %q, key %q, header %q", t.URLEnv, t.KeyEnv, t.AuthHeader)
		}
	default:
		return fmt.Errorf("unknown transport %q", t.Kind)
	}
	return nil
}

// NewAPI builds the client a connection's transport names, reading secrets through getenv.
// restBaseURL overrides the REST API's address (tests); it is unused for MCP.
func NewAPI(t Transport, memberID int64, restBaseURL string, getenv func(string) string) (API, error) {
	switch t.Kind {
	case TransportREST:
		tok := getenv(t.TokenEnv)
		if tok == "" {
			return nil, fmt.Errorf("Splitwise key for member %d is missing: set %s", memberID, t.TokenEnv)
		}
		return &Client{BaseURL: restBaseURL, Token: tok}, nil
	case TransportMCP:
		u, k := getenv(t.URLEnv), getenv(t.KeyEnv)
		var missing []string
		if u == "" {
			missing = append(missing, t.URLEnv)
		}
		if k == "" {
			missing = append(missing, t.KeyEnv)
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("Splitwise MCP gateway for member %d is not configured: set %s",
				memberID, strings.Join(missing, " and "))
		}
		return &MCP{URL: u, AuthHeader: t.AuthHeader, Key: k, Tools: ToolsFromEnv(getenv)}, nil
	}
	return nil, fmt.Errorf("unknown Splitwise transport %q", t.Kind)
}
