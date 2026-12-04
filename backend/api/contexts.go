package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/booking"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contexts"
)

// contextRoutes: contexts (any budgeted context: a trip, an event, a club activity, a project or
// renovation, or anything else) and the bookings read from email.
// Reads run under the member's row-level security; changes run on the system pool (they open inbox
// items and obligations) after checking the caller is a member of the context or the admin.
func (s *Server) contextRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /contexts", s.member(s.listContexts))
	mux.HandleFunc("GET /contexts/{id}", s.member(s.getContext))
	mux.HandleFunc("POST /contexts", s.ctxSys(s.createContext))
	mux.HandleFunc("PATCH /contexts/{id}", s.ctxSys(s.patchContext))
	mux.HandleFunc("POST /contexts/{id}/confirm", s.ctxSys(s.contextAction("confirm")))
	mux.HandleFunc("POST /contexts/{id}/reject", s.ctxSys(s.contextAction("reject")))
	mux.HandleFunc("POST /contexts/{id}/close", s.ctxSys(s.contextAction("close")))
	mux.HandleFunc("POST /contexts/{id}/tag", s.ctxSys(s.tagContext(true)))
	mux.HandleFunc("DELETE /contexts/{id}/tag", s.ctxSys(s.tagContext(false)))
	mux.HandleFunc("GET /bookings", s.member(s.listBookings))
}

func contextErr(err error) error {
	switch {
	case errors.Is(err, contexts.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, contexts.ErrForbidden):
		return apiErr{403, err.Error()}
	case errors.Is(err, contexts.ErrInvalid):
		return apiErr{400, err.Error()}
	case errors.Is(err, contexts.ErrConflict):
		return apiErr{409, err.Error()}
	}
	return err
}

type sysHandler func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error)

func (s *Server) ctxSys(h sysHandler) http.HandlerFunc {
	return s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		st, out, err := h(ctx, tx, c, r)
		return st, out, contextErr(err)
	})
}

func (s *Server) listContexts(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	status := r.URL.Query().Get("status")
	switch status {
	case "", "proposed", "active", "closed", "rejected":
	default:
		return 0, nil, bad("status must be proposed, active, closed or rejected")
	}
	list, err := contexts.List(ctx, tx, c.HouseholdID, c.MemberID, status, contexts.Today(s.now()))
	if list == nil {
		list = []contexts.Context{}
	}
	return 200, map[string]any{"contexts": list}, contextErr(err)
}

func (s *Server) getContext(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	out, err := contexts.Get(ctx, tx, c.HouseholdID, c.MemberID, id, contexts.Today(s.now()))
	return 200, out, contextErr(err)
}

func optDay(s *string) (*time.Time, error) {
	if s == nil || *s == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", *s)
	if err != nil {
		return nil, bad("dates are YYYY-MM-DD")
	}
	return &t, nil
}

func (s *Server) createContext(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Kind             string   `json:"kind"`
		Name             string   `json:"name"`
		StartsOn         *string  `json:"starts_on"`
		EndsOn           *string  `json:"ends_on"`
		BudgetPaise      *int64   `json:"budget_paise"`
		Reimbursable     bool     `json:"reimbursable"`
		ReimbursedBy     string   `json:"reimbursed_by"`
		SplitwiseGroupID *int64   `json:"splitwise_group_id"`
		MemberIDs        []int64  `json:"member_ids"`
		Places           []string `json:"places"`
		MatchTerms       []string `json:"match_terms"`
		CategoryIDs      []int64  `json:"category_account_ids"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	start, err := optDay(req.StartsOn)
	if err != nil {
		return 0, nil, err
	}
	end, err := optDay(req.EndsOn)
	if err != nil {
		return 0, nil, err
	}
	if len(req.MemberIDs) == 0 {
		req.MemberIDs = []int64{c.MemberID}
	}
	if req.BudgetPaise != nil && *req.BudgetPaise == 0 {
		req.BudgetPaise = nil
	}
	if req.Kind == "" {
		req.Kind = "other"
	}
	me := c.MemberID
	// Made by a member, so it is active at once: there is nothing to confirm.
	id, _, err := contexts.Create(ctx, tx, c.HouseholdID, contexts.New{Kind: req.Kind, Name: req.Name, StartsOn: start,
		EndsOn: end, BudgetPaise: req.BudgetPaise, Reimbursable: req.Reimbursable, ReimbursedBy: req.ReimbursedBy,
		ProposedFrom: "manual", SplitwiseGroupID: req.SplitwiseGroupID, MemberIDs: req.MemberIDs, Places: req.Places,
		MatchTerms: req.MatchTerms, CategoryIDs: req.CategoryIDs, Status: "active", CreatedBy: &me})
	if err != nil {
		return 0, nil, err
	}
	if _, err := contexts.TagContext(ctx, tx, c.HouseholdID, id, contexts.Today(s.now())); err != nil {
		return 0, nil, err
	}
	out, err := contexts.Get(ctx, tx, c.HouseholdID, c.MemberID, id, contexts.Today(s.now()))
	return 201, out, err
}

func (s *Server) patchContext(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var p contexts.Patch
	if err := decode(r, &p); err != nil {
		return 0, nil, err
	}
	if err := contexts.Update(ctx, tx, c.HouseholdID, c.MemberID, id, p); err != nil {
		return 0, nil, err
	}
	out, err := contexts.Get(ctx, tx, c.HouseholdID, c.MemberID, id, contexts.Today(s.now()))
	return 200, out, err
}

func (s *Server) contextAction(action string) sysHandler {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		var oblig *int64
		switch action {
		case "confirm":
			err = contexts.Confirm(ctx, tx, c.HouseholdID, c.MemberID, id, s.now())
		case "reject":
			err = contexts.Reject(ctx, tx, c.HouseholdID, c.MemberID, id)
		case "close":
			oblig, err = contexts.Close(ctx, tx, c.HouseholdID, c.MemberID, id, s.now())
		}
		if err != nil {
			return 0, nil, err
		}
		out, err := contexts.Get(ctx, tx, c.HouseholdID, c.MemberID, id, contexts.Today(s.now()))
		if err != nil {
			return 0, nil, err
		}
		return 200, map[string]any{"context": out, "reimbursement_obligation_id": oblig}, nil
	}
}

func (s *Server) tagContext(add bool) sysHandler {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		var req struct {
			EntryIDs []int64 `json:"entry_ids"`
		}
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		if add {
			err = contexts.TagEntries(ctx, tx, c.HouseholdID, c.MemberID, id, req.EntryIDs, s.now())
		} else {
			err = contexts.UntagEntries(ctx, tx, c.HouseholdID, c.MemberID, id, req.EntryIDs, s.now())
		}
		if err != nil {
			return 0, nil, err
		}
		out, err := contexts.Get(ctx, tx, c.HouseholdID, c.MemberID, id, contexts.Today(s.now()))
		return 200, out, err
	}
}

func (s *Server) listBookings(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	list, err := booking.List(ctx, tx)
	return 200, map[string]any{"bookings": list}, err
}
