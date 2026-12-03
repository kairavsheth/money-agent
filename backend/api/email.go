package api

import (
	"io"
	"net/http"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
)

// Worker request headers (see email-worker/README.md).
const (
	headerEmailTimestamp = "X-Email-Timestamp"
	headerEmailSignature = "X-Email-Signature"
	headerEnvelopeFrom   = "X-Envelope-From"
	headerEnvelopeTo     = "X-Envelope-To"
)

// ingestEmail takes one raw message (message/rfc822) from the Cloudflare Email Worker, signed with
// the shared secret. 200 with what was stored and imported; 422 when the recipient address is not
// registered (the Worker rejects the mail); 401 for a bad signature; anything else makes the Worker
// park the mail in R2 for /tick.
func (s *Server) ingestEmail(w http.ResponseWriter, r *http.Request) {
	if s.Email == nil || len(s.EmailSecret) == 0 {
		writeJSON(w, 503, map[string]string{"error": "email intake is not configured"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, email.MaxSize+1))
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(body) > email.MaxSize {
		writeJSON(w, 413, map[string]string{"error": "message too large"})
		return
	}
	env := email.Envelope{From: r.Header.Get(headerEnvelopeFrom), To: r.Header.Get(headerEnvelopeTo)}
	if err := email.Verify(s.EmailSecret, r.Header.Get(headerEmailTimestamp), env.From, env.To, body,
		r.Header.Get(headerEmailSignature), s.now()); err != nil {
		if s.Log != nil {
			s.Log.Warn("email rejected: bad signature")
		}
		s.fail(w, auth.ErrUnauthorized)
		return
	}
	res, err := s.Email.Receive(r.Context(), env, body)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, res)
}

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
