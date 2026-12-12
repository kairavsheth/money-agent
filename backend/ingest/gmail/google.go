// Package gmail reads the household's mailboxes through the Gmail API.
//
// Anyone in the household signs a mailbox in with Google from the app (Linker: an OAuth consent URL,
// then the /gmail/callback redirect). Only the read-only Gmail scope is asked for. The refresh token
// is sealed with SECRETS_KEY. A mailbox belongs to a member, or to the household when shared, and
// its aliases can hand mail to other members (a family account with one alias per member).
//
// Sync (one /tick job per mailbox) reads new message ids from Gmail's history (and, once, a look back
// over the last weeks), then triages each message on its headers alone: sender rules, the senders in
// the account registry, money words in the subject, and, for what is still undecided, the
// email_triage model task over redacted sender and subject lines. Only money mail is fetched in full
// and handed to the email intake (raw_event source 'email', statements, inbox items as before).
// Skipped mail leaves nothing behind.
package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Scope is the only Google permission asked for.
const Scope = "https://www.googleapis.com/auth/gmail.readonly"

var (
	// ErrGrantRevoked: Google refused the refresh token (revoked, password changed, expired).
	ErrGrantRevoked = errors.New("google refused the grant: sign in again")
	// ErrHistoryGone: the history cursor is too old; read by date instead.
	ErrHistoryGone = errors.New("gmail history cursor expired")
)

// Google talks to Google's OAuth and Gmail endpoints. The URLs are fields so tests can point them
// at a fake server.
type Google struct {
	ClientID, ClientSecret string
	RedirectURL            string // https://<service>/gmail/callback
	AuthURL                string // default https://accounts.google.com/o/oauth2/v2/auth
	TokenURL               string // default https://oauth2.googleapis.com/token
	RevokeURL              string // default https://oauth2.googleapis.com/revoke
	APIURL                 string // default https://gmail.googleapis.com
	HTTP                   *http.Client
}

// GoogleFromEnv reads GOOGLE_OAUTH_CLIENT_ID, GOOGLE_OAUTH_CLIENT_SECRET and GOOGLE_OAUTH_REDIRECT_URL.
// nil when any is missing.
func GoogleFromEnv(getenv func(string) string) *Google {
	g := &Google{
		ClientID:     strings.TrimSpace(getenv("GOOGLE_OAUTH_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(getenv("GOOGLE_OAUTH_CLIENT_SECRET")),
		RedirectURL:  strings.TrimSpace(getenv("GOOGLE_OAUTH_REDIRECT_URL")),
	}
	if g.ClientID == "" || g.ClientSecret == "" || g.RedirectURL == "" {
		return nil
	}
	return g
}

func or(s, def string) string {
	if s != "" {
		return s
	}
	return def
}

func (g *Google) client() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// ConsentURL is where the browser goes to sign in. prompt=consent with offline access makes Google
// return a refresh token every time, also for an account linked before.
func (g *Google) ConsentURL(state, loginHint string) string {
	q := url.Values{
		"client_id":     {g.ClientID},
		"redirect_uri":  {g.RedirectURL},
		"response_type": {"code"},
		"scope":         {Scope},
		"access_type":   {"offline"},
		"prompt":        {"consent select_account"},
		"state":         {state},
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}
	return or(g.AuthURL, "https://accounts.google.com/o/oauth2/v2/auth") + "?" + q.Encode()
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

func (g *Google) token(ctx context.Context, form url.Values) (tokenResponse, error) {
	var t tokenResponse
	form.Set("client_id", g.ClientID)
	form.Set("client_secret", g.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, "POST", or(g.TokenURL, "https://oauth2.googleapis.com/token"),
		strings.NewReader(form.Encode()))
	if err != nil {
		return t, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client().Do(req)
	if err != nil {
		return t, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(body, &t)
	if t.Error == "invalid_grant" {
		return t, fmt.Errorf("%w (%s)", ErrGrantRevoked, t.Description)
	}
	if resp.StatusCode != 200 || t.AccessToken == "" {
		return t, fmt.Errorf("google token endpoint: %d %s %s", resp.StatusCode, t.Error, t.Description)
	}
	return t, nil
}

// Exchange turns the callback's code into tokens. It fails when the read-only Gmail scope wasn't
// granted (the consent screen lets people untick it).
func (g *Google) Exchange(ctx context.Context, code string) (access, refresh string, err error) {
	t, err := g.token(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {g.RedirectURL}})
	if err != nil {
		return "", "", err
	}
	if t.Scope != "" && !strings.Contains(" "+t.Scope+" ", " "+Scope+" ") {
		return "", "", errors.New("Gmail read access was not allowed on the consent screen")
	}
	if t.RefreshToken == "" {
		return "", "", errors.New("google returned no refresh token")
	}
	return t.AccessToken, t.RefreshToken, nil
}

// Access gets a short-lived access token from a refresh token.
func (g *Google) Access(ctx context.Context, refresh string) (string, error) {
	t, err := g.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	return t.AccessToken, err
}

// Revoke tells Google to forget the grant (best effort).
func (g *Google) Revoke(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, "POST", or(g.RevokeURL, "https://oauth2.googleapis.com/revoke"),
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client().Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Session is one signed-in Gmail account, for the length of a sync.
type Session struct {
	g      *Google
	access string
}

func (g *Google) Session(access string) *Session { return &Session{g: g, access: access} }

func (m *Session) get(ctx context.Context, path string, q url.Values, out any) error {
	u := or(m.g.APIURL, "https://gmail.googleapis.com") + "/gmail/v1/users/me/" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.access)
	resp, err := m.g.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == 404 && strings.HasPrefix(path, "history"):
		return ErrHistoryGone
	case resp.StatusCode == 401:
		return fmt.Errorf("%w (gmail answered 401)", ErrGrantRevoked)
	case resp.StatusCode != 200:
		msg := string(body)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("gmail %s: %d %s", path, resp.StatusCode, msg)
	}
	return json.Unmarshal(body, out)
}

// Profile is the mailbox's address and its current history id.
type Profile struct {
	EmailAddress string `json:"emailAddress"`
	HistoryID    string `json:"historyId"`
}

func (m *Session) Profile(ctx context.Context) (Profile, error) {
	var p Profile
	err := m.get(ctx, "profile", nil, &p)
	return p, err
}

// History lists the ids of messages added since startHistoryId, one page at a time, and the
// history id to continue from.
func (m *Session) History(ctx context.Context, start, page string) (ids []string, next, historyID string, err error) {
	q := url.Values{"startHistoryId": {start}, "historyTypes": {"messageAdded"}, "maxResults": {"500"}}
	if page != "" {
		q.Set("pageToken", page)
	}
	var out struct {
		History []struct {
			MessagesAdded []struct {
				Message struct {
					ID       string   `json:"id"`
					LabelIDs []string `json:"labelIds"`
				} `json:"message"`
			} `json:"messagesAdded"`
		} `json:"history"`
		NextPageToken string `json:"nextPageToken"`
		HistoryID     string `json:"historyId"`
	}
	if err = m.get(ctx, "history", q, &out); err != nil {
		return
	}
	for _, h := range out.History {
		for _, a := range h.MessagesAdded {
			ids = append(ids, a.Message.ID)
		}
	}
	return ids, out.NextPageToken, out.HistoryID, nil
}

// List pages through message ids matching a Gmail search (e.g. "after:1764720000").
func (m *Session) List(ctx context.Context, query, page string) (ids []string, next string, err error) {
	q := url.Values{"q": {query}, "maxResults": {"500"}, "includeSpamTrash": {"false"}}
	if page != "" {
		q.Set("pageToken", page)
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err = m.get(ctx, "messages", q, &out); err != nil {
		return
	}
	for _, x := range out.Messages {
		ids = append(ids, x.ID)
	}
	return ids, out.NextPageToken, nil
}

// Header is what the triage sees of a message: no body.
type Header struct {
	ID        string
	Labels    []string
	From      string // the From header as written ("Bank <alerts@bank.example>")
	To        []string
	Subject   string
	SizeBytes int
	Multipart bool      // multipart/mixed: likely carries an attachment
	Date      time.Time // when Gmail received it (internalDate); zero when not given
}

// recipientHeaders are where an alias can show up.
var recipientHeaders = []string{"To", "Cc", "Delivered-To", "X-Original-To"}

// Metadata reads a message's headers only.
func (m *Session) Metadata(ctx context.Context, id string) (Header, error) {
	q := url.Values{"format": {"metadata"}}
	for _, h := range append([]string{"From", "Subject", "Content-Type"}, recipientHeaders...) {
		q.Add("metadataHeaders", h)
	}
	var out struct {
		ID           string   `json:"id"`
		LabelIDs     []string `json:"labelIds"`
		SizeEstimate int      `json:"sizeEstimate"`
		InternalDate string   `json:"internalDate"`
		Payload      struct {
			MimeType string `json:"mimeType"`
			Headers  []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"headers"`
		} `json:"payload"`
	}
	if err := m.get(ctx, "messages/"+url.PathEscape(id), q, &out); err != nil {
		return Header{}, err
	}
	h := Header{ID: out.ID, Labels: out.LabelIDs, SizeBytes: out.SizeEstimate, Multipart: out.Payload.MimeType == "multipart/mixed"}
	if ms, err := strconv.ParseInt(out.InternalDate, 10, 64); err == nil && ms > 0 {
		h.Date = time.UnixMilli(ms)
	}
	for _, x := range out.Payload.Headers {
		switch strings.ToLower(x.Name) {
		case "from":
			h.From = x.Value
		case "subject":
			h.Subject = x.Value
		case "content-type":
			h.Multipart = h.Multipart || strings.HasPrefix(strings.ToLower(x.Value), "multipart/mixed")
		case "to", "cc", "delivered-to", "x-original-to":
			h.To = append(h.To, x.Value)
		}
	}
	return h, nil
}

// Raw fetches the whole message as RFC 822 bytes.
func (m *Session) Raw(ctx context.Context, id string) ([]byte, error) {
	var out struct {
		Raw string `json:"raw"`
	}
	if err := m.get(ctx, "messages/"+url.PathEscape(id), url.Values{"format": {"raw"}}, &out); err != nil {
		return nil, err
	}
	raw, err := base64.URLEncoding.DecodeString(out.Raw)
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(out.Raw)
	}
	return raw, err
}
