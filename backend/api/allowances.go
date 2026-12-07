package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/allow"
	"github.com/kairavsheth/money-agent/backend/capture"
)

// allowanceRoutes: pocket money and money requests (F1, backend/allow). Run on the owner role after
// allow's checks (who may see, answer, pay or change each one).
func (s *Server) allowanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /allowances", s.system(s.allowanceCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error) {
		list, err := allow.ListAllowances(ctx, tx, by, s.now())
		return 200, map[string]any{"allowances": list}, err
	})))
	mux.HandleFunc("POST /allowances", s.system(s.allowanceCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error) {
		var in allow.AllowanceInput
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		a, err := allow.CreateAllowance(ctx, tx, by, in, s.now())
		if err == nil {
			// This period's instalment, if it is due today.
			if _, err = allow.Run(ctx, tx, by.HouseholdID, s.now()); err == nil {
				a, err = allow.GetAllowance(ctx, tx, by, a.ID, s.now())
			}
		}
		return 201, a, err
	})))
	mux.HandleFunc("PATCH /allowances/{id}", s.system(s.allowanceCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		var p allow.AllowancePatch
		if err := decode(r, &p); err != nil {
			return 0, nil, err
		}
		a, err := allow.UpdateAllowance(ctx, tx, by, id, p, s.now())
		return 200, a, err
	})))
	mux.HandleFunc("GET /money-requests", s.system(s.allowanceCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error) {
		list, err := allow.ListRequests(ctx, tx, by, 50)
		return 200, map[string]any{"requests": list}, err
	})))
	mux.HandleFunc("POST /money-requests", s.system(s.allowanceCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error) {
		var in allow.RequestInput
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		req, err := allow.CreateRequest(ctx, tx, by, in, s.now())
		return 201, req, err
	})))
	mux.HandleFunc("POST /money-requests/{id}/approve", s.system(s.requestCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, id int64, r *http.Request) (any, error) {
		var in struct {
			AmountPaise *int64 `json:"amount_paise"`
			Note        string `json:"note"`
		}
		if err := decodeOptional(r, &in); err != nil {
			return nil, err
		}
		return allow.Decide(ctx, tx, by, id, true, in.AmountPaise, in.Note)
	})))
	mux.HandleFunc("POST /money-requests/{id}/decline", s.system(s.requestCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, id int64, r *http.Request) (any, error) {
		var in struct {
			Note string `json:"note"`
		}
		if err := decodeOptional(r, &in); err != nil {
			return nil, err
		}
		return allow.Decide(ctx, tx, by, id, false, nil, in.Note)
	})))
	mux.HandleFunc("POST /money-requests/{id}/paid", s.system(s.requestCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, id int64, r *http.Request) (any, error) {
		var in struct {
			How string `json:"how"`
		}
		if err := decodeOptional(r, &in); err != nil {
			return nil, err
		}
		return allow.MarkPaid(ctx, tx, by, id, in.How)
	})))
	mux.HandleFunc("POST /money-requests/{id}/cancel", s.system(s.requestCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, id int64, r *http.Request) (any, error) {
		return allow.Cancel(ctx, tx, by, id)
	})))
	mux.HandleFunc("POST /money-requests/{id}/reply", s.system(s.requestCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, id int64, r *http.Request) (any, error) {
		var in struct {
			Text string `json:"text"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Text == "" {
			return nil, bad("text is required")
		}
		return allow.Reply(ctx, tx, by, id, in.Text)
	})))
}

type allowHandler func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error)

func (s *Server) allowanceCall(h allowHandler) func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		by, err := allow.Who(ctx, tx, c.HouseholdID, c.MemberID)
		if err != nil {
			return 0, nil, allowErr(err)
		}
		st, out, err := h(ctx, tx, by, r)
		return st, out, allowErr(err)
	}
}

func (s *Server) requestCall(h func(ctx context.Context, tx pgx.Tx, by allow.Member, id int64, r *http.Request) (any, error)) func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	return s.allowanceCall(func(ctx context.Context, tx pgx.Tx, by allow.Member, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		out, err := h(ctx, tx, by, id, r)
		return 200, out, err
	})
}

// decodeOptional reads a JSON body when there is one.
func decodeOptional(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	return decode(r, v)
}

func allowErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, allow.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, allow.ErrInvalid):
		return apiErr{400, err.Error()}
	case errors.Is(err, allow.ErrForbidden):
		return apiErr{403, err.Error()}
	case errors.Is(err, allow.ErrDecided):
		return apiErr{409, err.Error()}
	}
	return err
}
