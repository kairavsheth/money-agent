// Package gmailtest is a fake of Google's OAuth and Gmail endpoints for tests.
package gmailtest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
)

// Message is one email in the fake mailbox.
type Message struct {
	ID      string
	Labels  []string
	Raw     []byte
	History int       // the history id it was added at (0: old mail that history never shows)
	Date    time.Time // when it arrived; zero means now
}

// Google fakes one Google account per access token.
type Google struct {
	*httptest.Server
	mu        sync.Mutex
	Address   string
	HistoryID int
	Messages  []Message
	Revoked   map[string]bool // refresh tokens Google refuses
	Revokes   []string        // tokens the app revoked
	Fetched   []string        // "metadata:<id>", "raw:<id>"
	issued    int
	// HistoryGone makes history.list answer 404 once.
	HistoryGone bool
	// Queries are the q= searches messages.list was called with.
	Queries []string
}

func New(t *testing.T, address string) *Google {
	g := &Google{Address: address, HistoryID: 100, Revoked: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", g.token)
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		g.mu.Lock()
		g.Revokes = append(g.Revokes, r.Form.Get("token"))
		g.mu.Unlock()
	})
	mux.HandleFunc("GET /gmail/v1/users/me/profile", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		writeJSON(w, map[string]any{"emailAddress": g.Address, "historyId": strconv.Itoa(g.HistoryID)})
	})
	mux.HandleFunc("GET /gmail/v1/users/me/history", g.history)
	mux.HandleFunc("GET /gmail/v1/users/me/messages", g.list)
	mux.HandleFunc("GET /gmail/v1/users/me/messages/{id}", g.message)
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

// Client is a gmail.Google pointed at the fake.
func (g *Google) Client() *gmail.Google {
	return &gmail.Google{ClientID: "cid", ClientSecret: "csecret", RedirectURL: "https://app.example/gmail/callback",
		AuthURL: g.URL + "/auth", TokenURL: g.URL + "/token", RevokeURL: g.URL + "/revoke", APIURL: g.URL}
}

// Add puts a message in the mailbox as new mail (it shows up in history).
func (g *Google) Add(id string, raw []byte, labels ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.HistoryID++
	g.Messages = append(g.Messages, Message{ID: id, Labels: append([]string{"INBOX"}, labels...), Raw: raw, History: g.HistoryID})
}

// AddOld puts mail that arrived at a past time in the mailbox: only a search by date finds it.
func (g *Google) AddOld(id string, raw []byte, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Messages = append(g.Messages, Message{ID: id, Labels: []string{"INBOX"}, Raw: raw, Date: at})
}

// matches applies the after:/before: (epoch seconds) terms of a search.
func matches(m Message, q string) bool {
	at := m.Date
	if at.IsZero() {
		at = time.Now()
	}
	for _, term := range strings.Fields(q) {
		k, v, ok := strings.Cut(term, ":")
		n, err := strconv.ParseInt(v, 10, 64)
		if !ok || err != nil {
			continue
		}
		switch k {
		case "after":
			if !at.After(time.Unix(n, 0)) {
				return false
			}
		case "before":
			if !at.Before(time.Unix(n, 0)) {
				return false
			}
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (g *Google) token(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csecret" {
		w.WriteHeader(401)
		writeJSON(w, map[string]string{"error": "invalid_client"})
		return
	}
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		if r.Form.Get("code") != "good" {
			w.WriteHeader(400)
			writeJSON(w, map[string]string{"error": "invalid_grant", "error_description": "Bad code"})
			return
		}
		g.issued++
		writeJSON(w, map[string]any{"access_token": "access", "refresh_token": fmt.Sprintf("refresh-%d", g.issued),
			"expires_in": 3600, "scope": gmail.Scope})
	case "refresh_token":
		if g.Revoked[r.Form.Get("refresh_token")] {
			w.WriteHeader(400)
			writeJSON(w, map[string]string{"error": "invalid_grant", "error_description": "Token has been expired or revoked."})
			return
		}
		writeJSON(w, map[string]any{"access_token": "access", "expires_in": 3600})
	}
}

func (g *Google) authorized(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer access" {
		w.WriteHeader(401)
		return false
	}
	return true
}

func (g *Google) history(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(w, r) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.HistoryGone {
		g.HistoryGone = false
		w.WriteHeader(404)
		return
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("startHistoryId"))
	var hist []any
	for _, m := range g.Messages {
		if m.History > start {
			hist = append(hist, map[string]any{"messagesAdded": []any{map[string]any{"message": map[string]any{"id": m.ID}}}})
		}
	}
	writeJSON(w, map[string]any{"history": hist, "historyId": strconv.Itoa(g.HistoryID)})
}

func (g *Google) list(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(w, r) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	q := r.URL.Query().Get("q")
	g.Queries = append(g.Queries, q)
	var out []any
	for i := len(g.Messages) - 1; i >= 0; i-- {
		if matches(g.Messages[i], q) {
			out = append(out, map[string]string{"id": g.Messages[i].ID})
		}
	}
	writeJSON(w, map[string]any{"messages": out})
}

func (g *Google) message(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(w, r) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	id := r.PathValue("id")
	for _, m := range g.Messages {
		if m.ID != id {
			continue
		}
		if r.URL.Query().Get("format") == "raw" {
			g.Fetched = append(g.Fetched, "raw:"+id)
			writeJSON(w, map[string]any{"id": id, "raw": base64.URLEncoding.EncodeToString(m.Raw)})
			return
		}
		g.Fetched = append(g.Fetched, "metadata:"+id)
		msg, err := mail.ReadMessage(bytes.NewReader(m.Raw))
		if err != nil {
			w.WriteHeader(500)
			return
		}
		var headers []any
		for _, name := range r.URL.Query()["metadataHeaders"] {
			for _, v := range msg.Header[name] {
				headers = append(headers, map[string]string{"name": name, "value": v})
			}
		}
		mime := strings.SplitN(msg.Header.Get("Content-Type"), ";", 2)[0]
		at := m.Date
		if at.IsZero() {
			at = time.Now()
		}
		writeJSON(w, map[string]any{"id": id, "labelIds": m.Labels, "sizeEstimate": len(m.Raw),
			"internalDate": strconv.FormatInt(at.UnixMilli(), 10),
			"payload":      map[string]any{"mimeType": mime, "headers": headers}})
		return
	}
	w.WriteHeader(404)
	w.Write([]byte(`{"error":{"code":404}}`))
}
