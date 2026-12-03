package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/floats"
)

// familyRoutes: dictation, cash floats, household bills and the family deadline calendar (P4).
func (s *Server) familyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /dictation", s.postDictation)
	mux.HandleFunc("GET /dictation/{id}", s.system(s.getDictation))
	mux.HandleFunc("POST /dictation/{id}/confirm", s.confirmDictation)
	mux.HandleFunc("GET /floats", s.system(s.listFloats))
	mux.HandleFunc("POST /floats", s.system(s.openFloat))
	mux.HandleFunc("POST /floats/{id}/close", s.system(s.closeFloat))
	mux.HandleFunc("GET /bills", s.member(s.listBills))
	mux.HandleFunc("POST /bills", s.member(s.createBill))
	mux.HandleFunc("PUT /bills/{id}", s.member(s.updateBill))
	mux.HandleFunc("DELETE /bills/{id}", s.member(s.deleteBill))
	mux.HandleFunc("GET /deadlines", s.member(s.listDeadlines))
	mux.HandleFunc("POST /deadlines", s.member(s.createDeadline))
	mux.HandleFunc("PUT /deadlines/{id}", s.member(s.updateDeadline))
	mux.HandleFunc("DELETE /deadlines/{id}", s.member(s.deleteDeadline))
}

// dictationService is the configured service, else a deterministic one (no models, no audio store).
func (s *Server) dictationService() *dictation.Service {
	if s.Dictation != nil {
		return s.Dictation
	}
	return &dictation.Service{Sys: s.Sys, App: s.App, Now: s.Now, Log: s.Log}
}

func familyErr(err error) error {
	switch {
	case errors.Is(err, dictation.ErrNotFound), errors.Is(err, floats.ErrNotFound),
		errors.Is(err, bills.ErrNotFound), errors.Is(err, deadlines.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, dictation.ErrDecided):
		return apiErr{409, err.Error()}
	case errors.Is(err, dictation.ErrInvalid), errors.Is(err, floats.ErrInvalid),
		errors.Is(err, bills.ErrInvalid), errors.Is(err, deadlines.ErrInvalid):
		return apiErr{400, err.Error()}
	case errors.Is(err, bills.ErrForbidden), errors.Is(err, deadlines.ErrForbidden):
		return apiErr{403, "not allowed"}
	}
	return err
}

// authed authenticates a signed phone request outside a transaction (dictation runs models before
// it writes).
func (s *Server) authed(w http.ResponseWriter, r *http.Request) (capture.Caller, bool) {
	ac, err := auth.Device(r.Context(), s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return capture.Caller{}, false
	}
	return capture.Caller{HouseholdID: ac.HouseholdID, MemberID: ac.MemberID, DeviceID: ac.DeviceID}, true
}

// postDictation takes JSON {client_id, transcript, recorded_at} or a multipart form with "audio"
// (and optionally client_id, transcript, recorded_at).
func (s *Server) postDictation(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authed(w, r)
	if !ok {
		return
	}
	var req dictation.Request
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(auth.MaxBody); err != nil {
			s.fail(w, bad("expected multipart form: "+err.Error()))
			return
		}
		req.ClientID, req.Transcript = r.FormValue("client_id"), r.FormValue("transcript")
		if v := r.FormValue("recorded_at"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				s.fail(w, bad("recorded_at must be RFC 3339"))
				return
			}
			req.RecordedAt = &t
		}
		if f, fh, err := r.FormFile("audio"); err == nil {
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				s.fail(w, err)
				return
			}
			req.Audio, req.AudioMIME = data, fh.Header.Get("Content-Type")
		}
	} else if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.dictationService().Submit(r.Context(), c, req)
	if err != nil {
		s.fail(w, familyErr(err))
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) getDictation(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	res, err := s.dictationService().Get(ctx, c, id)
	return 200, res, familyErr(err)
}

func (s *Server) confirmDictation(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authed(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var req struct {
		Reject bool              `json:"reject"`
		Edits  *dictation.Intent `json:"edits"`
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.dictationService().Confirm(r.Context(), c, id, req.Edits, req.Reject)
	if err != nil {
		s.fail(w, familyErr(err))
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) listFloats(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	list, err := floats.List(ctx, tx, c.HouseholdID, c.MemberID)
	return 200, map[string]any{"floats": list}, err
}

func (s *Server) openFloat(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		HolderMemberID int64  `json:"holder_member_id"`
		AmountPaise    int64  `json:"amount_paise"`
		AccountID      *int64 `json:"account_id"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	f, created, err := floats.Give(ctx, tx, floats.Funding{HouseholdID: c.HouseholdID, Giver: c.MemberID, Holder: req.HolderMemberID,
		AmountPaise: req.AmountPaise, SourceRegistryID: req.AccountID, On: s.now()})
	if err != nil {
		return 0, nil, familyErr(err)
	}
	status := 200
	if created {
		status = 201
	}
	return status, f, nil
}

func (s *Server) closeFloat(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Action string `json:"action"`
		Note   string `json:"note"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	f, err := floats.Close(ctx, tx, c.HouseholdID, c.MemberID, id, req.Action, strings.TrimSpace(req.Note), s.now())
	return 200, f, familyErr(err)
}

func (s *Server) listBills(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	list, err := bills.List(ctx, tx)
	return 200, map[string]any{"bills": list}, err
}

func (s *Server) createBill(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var in bills.Input
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	b, err := bills.Create(ctx, tx, c.HouseholdID, c.MemberID, in, s.now())
	return 201, b, familyErr(err)
}

func (s *Server) updateBill(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in bills.Input
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	b, err := bills.Update(ctx, tx, c.HouseholdID, id, in)
	return 200, b, familyErr(err)
}

// deleteBill switches a bill off (its history stays).
func (s *Server) deleteBill(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	off := false
	b, err := bills.Update(ctx, tx, c.HouseholdID, id, bills.Input{Active: &off})
	return 200, b, familyErr(err)
}

func (s *Server) listDeadlines(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	list, err := deadlines.List(ctx, tx)
	return 200, map[string]any{"deadlines": list}, err
}

func (s *Server) createDeadline(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var in deadlines.Input
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	d, err := deadlines.Create(ctx, tx, c.HouseholdID, c.MemberID, in)
	return 201, d, familyErr(err)
}

func (s *Server) updateDeadline(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in deadlines.Input
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	d, err := deadlines.Update(ctx, tx, c.HouseholdID, id, in)
	return 200, d, familyErr(err)
}

// deleteDeadline cancels a deadline (kept for the record).
func (s *Server) deleteDeadline(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	st := "cancelled"
	d, err := deadlines.Update(ctx, tx, c.HouseholdID, id, deadlines.Input{Status: &st})
	return 200, d, familyErr(err)
}
