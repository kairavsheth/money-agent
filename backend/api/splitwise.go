package api

import (
	"context"
	"errors"
	"html"
	"net/http"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Splitwise linking: each member links their own Splitwise through the deployment's Composio
// project (Composio-managed OAuth). The calls to Composio run outside any database transaction, so
// these handlers authenticate the device and then hand over to splitwise.Linker.
func (s *Server) splitwiseRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /splitwise/link", s.device(s.startSplitwiseLink))
	mux.HandleFunc("GET /splitwise/link", s.device(s.splitwiseLinkState))
	mux.HandleFunc("DELETE /splitwise/link", s.device(s.unlinkSplitwise))
	mux.HandleFunc("GET /splitwise/linked", s.splitwiseLinked)
}

type deviceHandler func(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error)

// device authenticates a signed phone request and runs the handler without opening a transaction.
func (s *Server) device(h deviceHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		c, err := auth.Device(ctx, s.Sys, r, s.now())
		if err != nil {
			s.fail(w, err)
			return
		}
		status, out, err := h(ctx, c, r)
		if err != nil {
			s.fail(w, splitwiseErr(err))
			return
		}
		writeJSON(w, status, out)
	}
}

func splitwiseErr(err error) error {
	switch {
	case errors.Is(err, splitwise.ErrNotConfigured):
		return apiErr{503, err.Error()}
	case errors.Is(err, splitwise.ErrNotLinked):
		return apiErr{404, err.Error()}
	}
	return err
}

func (s *Server) linker() (*splitwise.Linker, error) {
	if s.SplitwiseLink == nil {
		return nil, splitwise.ErrNotConfigured
	}
	return s.SplitwiseLink, nil
}

func (s *Server) startSplitwiseLink(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	l, err := s.linker()
	if err != nil {
		return 0, nil, err
	}
	st, err := l.StartLink(ctx, c.HouseholdID, c.MemberID)
	return 201, st, err
}

func (s *Server) splitwiseLinkState(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	l, err := s.linker()
	if err != nil {
		return 0, nil, err
	}
	st, err := l.Check(ctx, c.MemberID)
	return 200, st, err
}

func (s *Server) unlinkSplitwise(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	l, err := s.linker()
	if err != nil {
		return 0, nil, err
	}
	st, err := l.Unlink(ctx, c.MemberID)
	return 200, st, err
}

// splitwiseLinked is where Composio sends the browser after consent. It needs no signature: it
// only nudges the link along (the connected account id is unguessable and finishing a link changes
// nothing the member didn't already allow) and never shows any data.
func (s *Server) splitwiseLinked(w http.ResponseWriter, r *http.Request) {
	msg := "Splitwise is linked. You can close this page and go back to the app."
	q := r.URL.Query()
	if st := q.Get("status"); st != "" && st != "success" && st != "ACTIVE" && st != "active" {
		msg = "Splitwise was not linked (" + st + "). Go back to the app and try again."
	}
	if id := q.Get("connected_account_id"); id != "" && s.SplitwiseLink != nil {
		if err := s.SplitwiseLink.CheckAccount(r.Context(), id); err != nil && s.Log != nil {
			s.Log.Error("splitwise link callback", "err", err)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	w.Write([]byte(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>Splitwise</title></head><body style="font-family:sans-serif;margin:2em"><p>` + html.EscapeString(msg) + `</p></body></html>`))
}
