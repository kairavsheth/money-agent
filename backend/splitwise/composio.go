package splitwise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Composio is the deployment's Composio project: one API key and one Splitwise auth config with
// Composio-managed OAuth, shared by every member. Each member links their own Splitwise account
// through it (Link) and gets a connected account; sync reads that account (API). No token ever
// reaches us: Composio holds the OAuth grant.
//
// REST endpoints (v3.1, header x-api-key; https://docs.composio.dev/reference/api-reference):
//
//	POST   /api/v3.1/connected_accounts/link       {auth_config_id, user_id, callback_url?} -> {redirect_url, connected_account_id, ...}
//	GET    /api/v3.1/connected_accounts/{id}       -> {id, status, status_reason, user_id, ...}
//	DELETE /api/v3.1/connected_accounts/{id}
//	GET    /api/v3.1/tools/{slug}                  -> {input_parameters, ...}
//	POST   /api/v3.1/tools/execute/{slug}          {user_id, connected_account_id, arguments, version?} -> {data, successful, error}
type Composio struct {
	BaseURL      string // default DefaultComposioURL
	APIKey       string // COMPOSIO_API_KEY (project key)
	AuthConfigID string // COMPOSIO_SPLITWISE_AUTH_CONFIG_ID
	// CallbackURL is where Composio sends the browser after consent (our GET /splitwise/linked);
	// empty: Composio's own page.
	CallbackURL string
	// ToolkitVersion pins the Splitwise toolkit version sent with tool calls; empty: Composio's latest.
	ToolkitVersion string
	Tools          Tools
	HTTP           *http.Client
	PageSize       int // expenses per call; 0 means 100
}

const DefaultComposioURL = "https://backend.composio.dev"

// ComposioFromEnv reads COMPOSIO_API_KEY and COMPOSIO_SPLITWISE_AUTH_CONFIG_ID (both needed, else
// nil), plus the optional COMPOSIO_BASE_URL, COMPOSIO_SPLITWISE_TOOLKIT_VERSION and PUBLIC_URL (the
// service's address, for the callback page). Tool names follow ToolsFromEnv.
func ComposioFromEnv(getenv func(string) string) *Composio {
	key, cfg := strings.TrimSpace(getenv("COMPOSIO_API_KEY")), strings.TrimSpace(getenv("COMPOSIO_SPLITWISE_AUTH_CONFIG_ID"))
	if key == "" || cfg == "" {
		return nil
	}
	c := &Composio{BaseURL: strings.TrimSpace(getenv("COMPOSIO_BASE_URL")), APIKey: key, AuthConfigID: cfg,
		ToolkitVersion: strings.TrimSpace(getenv("COMPOSIO_SPLITWISE_TOOLKIT_VERSION")), Tools: ToolsFromEnv(getenv)}
	if pub := strings.TrimRight(strings.TrimSpace(getenv("PUBLIC_URL")), "/"); pub != "" {
		c.CallbackURL = pub + "/splitwise/linked"
	}
	return c
}

// ComposioUserID is the Composio user a member's connected accounts belong to. It is derived from
// ids only, never a name or an email.
func ComposioUserID(householdID, memberID int64) string {
	return fmt.Sprintf("money-%d-%d", householdID, memberID)
}

// Composio connected-account statuses. Only ACTIVE can run tools; INITIALIZING / INITIATED wait for
// the member to finish in the browser; anything else (FAILED, EXPIRED, INACTIVE, REVOKED, ...) is
// dead and needs a new link.
const (
	ComposioActive       = "ACTIVE"
	ComposioInitiated    = "INITIATED"
	ComposioInitializing = "INITIALIZING"
)

// ComposioAccount is the part of a connected account we use.
type ComposioAccount struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	StatusReason string `json:"status_reason"`
	UserID       string `json:"user_id"`
	RedirectURL  string `json:"redirect_url"` // from Link only
}

// Waiting reports whether the account is still waiting for the member's consent.
func (a ComposioAccount) Waiting() bool {
	s := strings.ToUpper(a.Status)
	return s == ComposioInitiated || s == ComposioInitializing || s == ""
}

func (a ComposioAccount) Active() bool { return strings.EqualFold(a.Status, ComposioActive) }

// ErrRelink means the member's Splitwise grant is gone (expired, failed or revoked at Composio):
// they have to link Splitwise again.
var ErrRelink = errors.New("splitwise needs linking again")

// errNotFound is a 404 from Composio.
var errNotFound = errors.New("not found")

func (c *Composio) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// do sends one request to Composio's API and decodes a 2xx JSON answer into out.
func (c *Composio) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultComposioURL
	}
	u := base + "/api/v3.1" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("composio %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("composio %s %s: %w", method, path, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("composio %s %s: %w", method, path, errNotFound)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("composio %s %s: HTTP %d %s", method, path, resp.StatusCode, truncate(strings.TrimSpace(string(b)), 300))
	}
	if out == nil || len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := decodeJSON(b, out); err != nil {
		return fmt.Errorf("composio %s %s: %w", method, path, err)
	}
	return nil
}

// Link starts a Splitwise connection for a Composio user. The member opens RedirectURL, signs in to
// Splitwise and allows access; the account turns ACTIVE.
func (c *Composio) Link(ctx context.Context, userID string) (ComposioAccount, error) {
	req := map[string]any{"auth_config_id": c.AuthConfigID, "user_id": userID}
	if c.CallbackURL != "" {
		req["callback_url"] = c.CallbackURL
	}
	var resp struct {
		ConnectedAccountID string `json:"connected_account_id"`
		ID                 string `json:"id"`
		RedirectURL        string `json:"redirect_url"`
		Status             string `json:"status"`
	}
	if err := c.do(ctx, http.MethodPost, "/connected_accounts/link", nil, req, &resp); err != nil {
		return ComposioAccount{}, err
	}
	a := ComposioAccount{ID: resp.ConnectedAccountID, RedirectURL: resp.RedirectURL, Status: resp.Status, UserID: userID}
	if a.ID == "" {
		a.ID = resp.ID
	}
	if a.ID == "" || a.RedirectURL == "" {
		return ComposioAccount{}, fmt.Errorf("composio link: no connected account id or redirect url in the answer")
	}
	return a, nil
}

// Account reads a connected account's status.
func (c *Composio) Account(ctx context.Context, id string) (ComposioAccount, error) {
	var a ComposioAccount
	if err := c.do(ctx, http.MethodGet, "/connected_accounts/"+url.PathEscape(id), nil, nil, &a); err != nil {
		if errors.Is(err, errNotFound) {
			return ComposioAccount{ID: id, Status: "DELETED"}, nil
		}
		return a, err
	}
	if a.ID == "" {
		a.ID = id
	}
	return a, nil
}

// Delete removes a connected account at Composio, asking it to revoke the Splitwise grant too
// (revoke_on_delete). An account that is already gone is not an error.
func (c *Composio) Delete(ctx context.Context, id string) error {
	path := "/connected_accounts/" + url.PathEscape(id)
	err := c.do(ctx, http.MethodDelete, path, url.Values{"revoke_on_delete": {"true"}}, nil, nil)
	if err != nil && !errors.Is(err, errNotFound) && strings.Contains(err.Error(), "HTTP 400") {
		err = c.do(ctx, http.MethodDelete, path, nil, nil, nil) // a deployment that doesn't take the flag
	}
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// API reads Splitwise as one member: their Composio user and connected account.
func (c *Composio) API(userID, accountID string) *ComposioAPI {
	return &ComposioAPI{c: c, UserID: userID, AccountID: accountID}
}

// ComposioAPI is the splitwise.API of one member's connected account, over Composio's
// tool-execution REST API. It only ever runs the three read tools.
type ComposioAPI struct {
	c         *Composio
	UserID    string
	AccountID string

	mu    sync.Mutex
	props map[string]map[string]bool // tool -> declared arguments (nil: schema says nothing)
}

var _ API = (*ComposioAPI)(nil)

const composioLabel = "splitwise via Composio"

func (a *ComposioAPI) tools() Tools {
	if a.c.Tools.CurrentUser == "" {
		return ComposioTools
	}
	return a.c.Tools
}

// run executes a tool for the member. On failure it asks Composio whether the account still works,
// so a lost grant comes back as ErrRelink rather than as a plain error.
func (a *ComposioAPI) run(ctx context.Context, tool string, args map[string]any) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	req := map[string]any{"user_id": a.UserID, "connected_account_id": a.AccountID, "arguments": args}
	if a.c.ToolkitVersion != "" {
		req["version"] = a.c.ToolkitVersion
	}
	var resp any
	err := a.c.do(ctx, http.MethodPost, "/tools/execute/"+url.PathEscape(tool), nil, req, &resp)
	if err == nil {
		err = wrapperError(resp)
		if err != nil {
			err = fmt.Errorf("%s %s: %w", composioLabel, tool, err)
		}
	}
	if err != nil {
		if acc, aerr := a.c.Account(ctx, a.AccountID); aerr == nil && !acc.Active() {
			return nil, fmt.Errorf("%w: Composio says the connected account is %s %s (%v)", ErrRelink, acc.Status, acc.StatusReason, err)
		}
		return nil, err
	}
	if o, ok := resp.(map[string]any); ok {
		if d, has := o["data"]; has && d != nil {
			return d, nil
		}
	}
	return resp, nil
}

// accepts reads the tool's input schema once (GET /tools/{slug}). Composio describes it as
// input_parameters: a JSON schema with properties, or an object keyed by parameter name.
func (a *ComposioAPI) accepts(ctx context.Context, tool, arg string) (bool, error) {
	if arg == "" {
		return false, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.props == nil {
		a.props = map[string]map[string]bool{}
	}
	p, ok := a.props[tool]
	if !ok {
		var q url.Values
		if a.c.ToolkitVersion != "" {
			q = url.Values{"version": {a.c.ToolkitVersion}}
		}
		var t struct {
			InputParameters map[string]json.RawMessage `json:"input_parameters"`
		}
		if err := a.c.do(ctx, http.MethodGet, "/tools/"+url.PathEscape(tool), q, nil, &t); err != nil {
			if errors.Is(err, errNotFound) {
				return false, fmt.Errorf("%s: Composio has no tool %s (override the name with SPLITWISE_MCP_TOOL_*)", composioLabel, tool)
			}
			return false, err
		}
		params := t.InputParameters
		if raw, has := params["properties"]; has {
			var inner map[string]json.RawMessage
			if json.Unmarshal(raw, &inner) == nil {
				params = inner
			}
		}
		if len(params) > 0 {
			p = map[string]bool{}
			for k := range params {
				p[k] = true
			}
		}
		a.props[tool] = p
	}
	return p == nil || p[arg], nil
}

func (a *ComposioAPI) CurrentUser(ctx context.Context) (User, error) {
	return readCurrentUser(ctx, a, a.tools().CurrentUser, composioLabel)
}

func (a *ComposioAPI) Expenses(ctx context.Context, updatedAfter time.Time) ([]Expense, error) {
	return readExpenses(ctx, a, a.tools(), a.c.PageSize, updatedAfter, composioLabel)
}

func (a *ComposioAPI) Friends(ctx context.Context) ([]Friend, error) {
	return readFriends(ctx, a, a.tools().Friends, composioLabel)
}

func (a *ComposioAPI) Groups(ctx context.Context) ([]Group, error) {
	return readGroups(ctx, a, a.tools().Groups, composioLabel)
}
