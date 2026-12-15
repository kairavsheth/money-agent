package api

import (
	"context"
	"errors"
	"html"
	"net/http"
	"strings"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
)

// importAttachment retries an emailed statement the intake could not import on its own:
// {"account_id": registry id, optional; "password": optional}. Only the member it was sent to may.
func (s *Server) importAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	if s.Email == nil {
		writeJSON(w, 503, map[string]string{"error": "email intake is not configured"})
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var body struct {
		AccountID *int64 `json:"account_id"`
		Password  string `json:"password"`
	}
	if err := decode(r, &body); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.Email.Import(ctx, c.HouseholdID, c.MemberID, id, email.Options{RegistryID: body.AccountID, Password: body.Password})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, res)
}

// replyAttachment: POST /email/attachments/{id}/reply {"text", "remember"}: the password typed into a
// locked statement's card. It is never logged. It is stored (sealed) only when the member ticked
// "remember" and it opened the file; otherwise it is used once and dropped.
func (s *Server) replyAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	if s.Email == nil {
		writeJSON(w, 503, map[string]string{"error": "email intake is not configured"})
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var body struct {
		Text     string `json:"text"`
		Remember bool   `json:"remember"`
	}
	if err := decode(r, &body); err != nil {
		s.fail(w, err)
		return
	}
	pw := strings.TrimSpace(body.Text)
	if pw == "" {
		writeJSON(w, 200, Reply{Question: "What's the PDF's password?"})
		return
	}
	res, err := s.Email.Import(ctx, c.HouseholdID, c.MemberID, id, email.Options{Password: pw, Remember: body.Remember})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, attachmentReply(res))
}

// attachmentReply says what happened to a statement retried from its card.
func attachmentReply(res email.AttachmentResult) Reply {
	r := attachmentOutcome(res)
	if res.Remembered && r.Done != "" {
		r.Done += ". Saved the password for next time"
	}
	return r
}

func attachmentOutcome(res email.AttachmentResult) Reply {
	switch res.Status {
	case "imported":
		return Reply{Filed: true, Done: "Opened and imported " + res.FileName}
	case "locked":
		return Reply{Question: "That password didn't open it. Try again?"}
	case "unmatched":
		return Reply{Filed: true, Done: "Opened it. Now pick which account it's for"}
	}
	return Reply{Filed: true, Done: "Opened it, but couldn't read it: " + res.Reason}
}

// Gmail: anyone in the household links, relabels or removes the household's mailboxes, edits their
// aliases (which member each address's mail belongs to) and the always/never sender rules. Google's
// sign-in redirects the browser to /gmail/callback.
func (s *Server) gmailRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /gmail/mailboxes", s.device(s.listMailboxes))
	mux.HandleFunc("POST /gmail/link", s.device(s.startGmailLink))
	mux.HandleFunc("PUT /gmail/mailboxes/{id}", s.device(s.editMailbox))
	mux.HandleFunc("DELETE /gmail/mailboxes/{id}", s.device(s.removeMailbox))
	mux.HandleFunc("GET /gmail/callback", s.gmailCallback)
	mux.HandleFunc("GET /email/senders", s.device(s.listSenders))
	mux.HandleFunc("PUT /email/senders", s.device(s.putSender))
	mux.HandleFunc("DELETE /email/senders/{id}", s.device(s.deleteSender))
}

func (s *Server) gmailLinker() (*gmail.Linker, error) {
	if s.Gmail == nil {
		return nil, gmail.ErrNotConfigured
	}
	return s.Gmail, nil
}

func (s *Server) listMailboxes(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	if s.Gmail == nil {
		return 200, map[string]any{"configured": false, "mailboxes": []gmail.Mailbox{}}, nil
	}
	ms, err := s.Gmail.List(ctx, c.HouseholdID)
	if ms == nil {
		ms = []gmail.Mailbox{}
	}
	return 200, map[string]any{"configured": s.Gmail.Configured(), "mailboxes": ms}, err
}

func (s *Server) startGmailLink(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	l, err := s.gmailLinker()
	if err != nil {
		return 0, nil, err
	}
	var req gmail.LinkRequest
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
	}
	url, err := l.Start(ctx, c.HouseholdID, c.MemberID, req)
	return 201, map[string]string{"url": url}, err
}

func (s *Server) editMailbox(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	l, err := s.gmailLinker()
	if err != nil {
		return 0, nil, err
	}
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var u gmail.Update
	if err := decode(r, &u); err != nil {
		return 0, nil, err
	}
	m, err := l.Edit(ctx, c.HouseholdID, id, u)
	return 200, m, err
}

func (s *Server) removeMailbox(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	l, err := s.gmailLinker()
	if err != nil {
		return 0, nil, err
	}
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	m, err := l.Remove(ctx, c.HouseholdID, id)
	return 200, m, err
}

// gmailCallback is where Google sends the browser after sign-in. It needs no signature: the state
// is single-use, unguessable and expires, and the page shows no mail.
func (s *Server) gmailCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	msg := ""
	switch {
	case s.Gmail == nil:
		msg = "Gmail linking is not set up on this server."
	case q.Get("error") != "":
		msg = "The mailbox was not linked (" + q.Get("error") + "). Go back to the app and try again."
	default:
		m, err := s.Gmail.Finish(r.Context(), q.Get("state"), q.Get("code"))
		switch {
		case err == nil:
			msg = m.Address + " is linked. Its money mail will show up in the app within about 15 minutes. You can close this page."
		case errors.Is(err, gmail.ErrLinkExpired):
			msg = err.Error() + "."
		default:
			if s.Log != nil {
				s.Log.Error("gmail link callback", "err", err)
			}
			msg = "The mailbox could not be linked: " + err.Error() + ". Go back to the app and try again."
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	w.Write([]byte(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>Gmail</title></head><body style="font-family:sans-serif;margin:2em"><p>` + html.EscapeString(msg) + `</p></body></html>`))
}

func (s *Server) listSenders(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	rs, err := gmail.ListSenders(ctx, s.Sys, c.HouseholdID)
	return 200, map[string]any{"senders": rs}, err
}

func (s *Server) putSender(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Pattern string `json:"pattern"`
		Action  string `json:"action"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	rule, err := gmail.PutSender(ctx, s.Sys, c.HouseholdID, c.MemberID, req.Pattern, req.Action)
	return 200, rule, err
}

func (s *Server) deleteSender(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]bool{"deleted": true}, gmail.DeleteSender(ctx, s.Sys, c.HouseholdID, id)
}
