package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/staff"
)

// staffRoutes: domestic staff (F2, backend/staff). The household sees its staff; writes run on the
// owner role after the caller's household is checked (every query is scoped to it).
func (s *Server) staffRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /staff", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		list, err := staff.List(ctx, tx, c.HouseholdID, r.URL.Query().Get("all") == "1", s.now())
		if err != nil {
			return 0, nil, err
		}
		evs, err := staff.Events(ctx, tx, c.HouseholdID, 0, 100)
		return 200, map[string]any{"staff": list, "events": evs, "roles": staff.Roles}, staffErr(err)
	}))
	mux.HandleFunc("POST /staff", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in staff.Input
		if err := decode(r, &in); err != nil {
			return 0, nil, bad("bad body")
		}
		st, err := staff.Create(ctx, tx, c.HouseholdID, c.MemberID, in, "member", s.now())
		return 201, st, staffErr(err)
	}))
	mux.HandleFunc("PATCH /staff/{id}", s.system(s.staffCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in staff.Input
		if err := decode(r, &in); err != nil {
			return nil, bad("bad body")
		}
		return staff.Update(ctx, tx, c.HouseholdID, id, in, s.now())
	})))
	mux.HandleFunc("POST /staff/{id}/events", s.system(s.staffCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in struct {
			Kind        string  `json:"kind"`
			AmountPaise int64   `json:"amount_paise"`
			Days        float64 `json:"days"`
			How         string  `json:"how"`
			Note        string  `json:"note"`
			On          string  `json:"on"`
			Period      string  `json:"period"` // YYYY-MM
		}
		if err := decode(r, &in); err != nil {
			return nil, bad("bad body")
		}
		rec := staff.Record{HouseholdID: c.HouseholdID, StaffID: id, By: c.MemberID, Kind: in.Kind, AmountPaise: in.AmountPaise,
			Days: in.Days, How: in.How, Note: in.Note, Source: "member", On: s.now()}
		if in.Kind == "" {
			return nil, bad("kind is required")
		}
		if in.On != "" {
			d, err := time.ParseInLocation("2006-01-02", in.On, staff.IST)
			if err != nil {
				return nil, bad("on is YYYY-MM-DD")
			}
			rec.On = d.Add(12 * time.Hour)
		}
		if in.Period != "" {
			p, err := time.Parse("2006-01", in.Period)
			if err != nil {
				return nil, bad("period is YYYY-MM")
			}
			rec.Period = &p
		}
		evs, err := staff.Add(ctx, tx, rec)
		return map[string]any{"events": evs}, err
	})))
	mux.HandleFunc("POST /staff/{id}/confirm", s.system(s.staffCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in struct {
			Role string `json:"role"`
		}
		if err := decodeBody(r, &in); err != nil {
			return nil, bad("bad body")
		}
		return staff.Confirm(ctx, tx, c.HouseholdID, c.MemberID, id, in.Role, s.now())
	})))
	mux.HandleFunc("POST /staff/{id}/dismiss", s.system(s.staffCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		return staff.Dismiss(ctx, tx, c.HouseholdID, id, s.now())
	})))
	mux.HandleFunc("POST /staff/{id}/reply", s.system(s.staffCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in struct {
			Text string `json:"text"`
		}
		if err := decode(r, &in); err != nil || in.Text == "" {
			return nil, bad("text is required")
		}
		return staff.Reply(ctx, tx, c.HouseholdID, c.MemberID, id, in.Text, s.now())
	})))
	mux.HandleFunc("POST /staff/events/{id}/sort", s.system(s.staffCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in struct {
			Kind string `json:"kind"`
		}
		if err := decode(r, &in); err != nil {
			return nil, bad("bad body")
		}
		return staff.Sort(ctx, tx, c.HouseholdID, id, in.Kind, s.now())
	})))
}

func (s *Server) staffCall(h func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error)) func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		out, err := h(ctx, tx, c, id, r)
		return 200, out, staffErr(err)
	}
}

// decodeBody reads a JSON body when there is one.
func decodeBody(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	return decode(r, v)
}

func staffErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, staff.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, staff.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return err
}
