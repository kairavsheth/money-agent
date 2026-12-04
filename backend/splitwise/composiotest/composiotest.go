// Package composiotest is a fake of the parts of Composio's REST API (v3.1) that Splitwise linking
// and sync use, for tests: connected-account links, status, delete, tool schemas and execution.
package composiotest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const Key = "test-composio-key"

// Tool runs one tool for an account: it returns Splitwise's body ({"user": ...}, {"expenses": ...}).
type Tool func(tool string, args map[string]any) (any, error)

type Account struct {
	ID, UserID, AuthConfig, Status, Reason string
	Tool                                   Tool
	Deleted                                bool
}

// Call is one tool execution the fake saw.
type Call struct {
	Tool, UserID, AccountID string
	Args                    map[string]any
}

type Server struct {
	*httptest.Server
	mu       sync.Mutex
	next     int
	accounts map[string]*Account
	calls    []Call
	// Schemas are input_parameters per tool; defaults to Composio's Splitwise toolkit.
	Schemas map[string]any
}

// DefaultSchemas: the expenses tool as a JSON schema, the others as Composio's flat form.
var DefaultSchemas = map[string]any{
	"SPLITWISE_GET_CURRENT_USER": map[string]any{},
	"SPLITWISE_GET_FRIENDS":      map[string]any{},
	"SPLITWISE_GET_EXPENSES": map[string]any{"type": "object", "properties": map[string]any{
		"group_id": map[string]any{"type": "integer"}, "dated_after": map[string]any{"type": "string"},
		"updated_after": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"},
		"offset": map[string]any{"type": "integer"}}},
}

func New(t *testing.T) *Server {
	s := &Server{accounts: map[string]*Account{}, Schemas: DefaultSchemas}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// Allow is the member finishing consent: the account turns ACTIVE and answers tools with tool.
func (s *Server) Allow(id string, tool Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[id]
	a.Status, a.Tool = "ACTIVE", tool
}

// SetStatus changes an account's status (EXPIRED, FAILED, INACTIVE ...).
func (s *Server) SetStatus(id, status, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[id].Status, s.accounts[id].Reason = status, reason
}

func (s *Server) Account(id string) Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.accounts[id]
}

func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

func (s *Server) write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-api-key") != Key {
		s.write(w, 401, map[string]any{"error": map[string]any{"message": "invalid api key"}})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/api/v3.1/")
	if !ok {
		s.write(w, 404, map[string]any{"error": "no such version"})
		return
	}
	var body map[string]any
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		if len(b) > 0 && json.Unmarshal(b, &body) != nil {
			s.write(w, 400, map[string]any{"error": "bad json"})
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && path == "connected_accounts/link":
		user, _ := body["user_id"].(string)
		cfg, _ := body["auth_config_id"].(string)
		if user == "" || cfg == "" {
			s.write(w, 400, map[string]any{"error": "user_id and auth_config_id are required"})
			return
		}
		s.next++
		id := fmt.Sprintf("ca_%d", s.next)
		s.accounts[id] = &Account{ID: id, UserID: user, AuthConfig: cfg, Status: "INITIATED"}
		s.write(w, 201, map[string]any{"link_token": "lt_" + id, "redirect_url": "https://connect.composio.example/link/lt_" + id,
			"expires_at": "2026-12-04T12:00:00Z", "connected_account_id": id})
	case strings.HasPrefix(path, "connected_accounts/"):
		id := strings.TrimPrefix(path, "connected_accounts/")
		a := s.accounts[id]
		if a == nil || a.Deleted {
			s.write(w, 404, map[string]any{"error": "not found"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.write(w, 200, map[string]any{"id": a.ID, "status": a.Status, "status_reason": a.Reason, "user_id": a.UserID,
				"auth_config": map[string]any{"id": a.AuthConfig, "is_composio_managed": true}, "toolkit": map[string]any{"slug": "splitwise"}})
		case http.MethodDelete:
			a.Deleted = true
			s.write(w, 200, map[string]any{"success": true})
		default:
			s.write(w, 405, nil)
		}
	case r.Method == http.MethodGet && strings.HasPrefix(path, "tools/"):
		slug := strings.TrimPrefix(path, "tools/")
		sc, ok := s.Schemas[slug]
		if !ok {
			s.write(w, 404, map[string]any{"error": "tool not found"})
			return
		}
		s.write(w, 200, map[string]any{"slug": slug, "input_parameters": sc, "toolkit": map[string]any{"slug": "splitwise"}})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "tools/execute/"):
		slug := strings.TrimPrefix(path, "tools/execute/")
		id, _ := body["connected_account_id"].(string)
		user, _ := body["user_id"].(string)
		args, _ := body["arguments"].(map[string]any)
		a := s.accounts[id]
		if a == nil || a.Deleted || a.UserID != user {
			s.write(w, 404, map[string]any{"error": "connected account not found"})
			return
		}
		if a.Status != "ACTIVE" {
			s.write(w, 400, map[string]any{"error": map[string]any{"message": "connected account is " + a.Status}})
			return
		}
		s.calls = append(s.calls, Call{Tool: slug, UserID: user, AccountID: id, Args: args})
		data, err := a.Tool(slug, args)
		if err != nil {
			s.write(w, 200, map[string]any{"data": map[string]any{}, "successful": false, "error": err.Error(), "log_id": "log_x"})
			return
		}
		s.write(w, 200, map[string]any{"data": data, "successful": true, "error": nil, "log_id": "log_x"})
	default:
		s.write(w, 404, map[string]any{"error": "no route"})
	}
}
