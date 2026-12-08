package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/plan"
)

// planRoutes: the cash-flow forecast, sinking funds and savings goals (N2, backend/plan). They run
// on the owner role: the forecast reads only the caller's own accounts and what they pay, and goal
// reads and writes check that the caller owns the goal or it is shared.
func (s *Server) planRoutes(mux *http.ServeMux) {
	// ?days=30 (max 90); ?spend_paise=4000000&on=2026-12-20&label=Phone answers "can I afford it?".
	mux.HandleFunc("GET /forecast", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		qs := r.URL.Query()
		days, _ := strconv.Atoi(qs.Get("days"))
		var what *plan.WhatIf
		if v := qs.Get("spend_paise"); v != "" {
			amt, err := strconv.ParseInt(v, 10, 64)
			if err != nil || amt <= 0 {
				return 0, nil, bad("spend_paise must be a positive whole number of paise")
			}
			what = &plan.WhatIf{AmountPaise: amt, Label: qs.Get("label")}
			if on := qs.Get("on"); on != "" {
				d, err := time.Parse("2006-01-02", on)
				if err != nil {
					return 0, nil, bad("on is YYYY-MM-DD")
				}
				what.On = d
			}
		}
		f, err := plan.Compute(ctx, tx, c.HouseholdID, c.MemberID, s.now(), days, what)
		return 200, f, err
	}))
	mux.HandleFunc("POST /forecast/reply", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			Text string `json:"text"`
		}
		if err := decode(r, &in); err != nil || in.Text == "" {
			return 0, nil, bad("text is required")
		}
		a, err := plan.ReplyForecast(ctx, tx, c.HouseholdID, c.MemberID, in.Text, s.now())
		return 200, a, planErr(err)
	}))
	// Leave one item out: {"key": "bill:12@2026-12-10"} once, {"key": "income:vpa:x", "always": true} for good.
	mux.HandleFunc("POST /forecast/skip", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			Key    string `json:"key"`
			Always bool   `json:"always"`
		}
		if err := decode(r, &in); err != nil || in.Key == "" {
			return 0, nil, bad("key is required")
		}
		var until *time.Time
		if !in.Always {
			u := plan.Today(s.now()).AddDate(0, 0, plan.MaxDays)
			if _, d, ok := cut(in.Key); ok {
				if t, err := time.Parse("2006-01-02", d); err == nil {
					u = t.AddDate(0, 0, 3)
				}
			}
			until = &u
		}
		if err := plan.Skip(ctx, tx, c.HouseholdID, c.MemberID, in.Key, until, "member"); err != nil {
			return 0, nil, planErr(err)
		}
		f, err := plan.Compute(ctx, tx, c.HouseholdID, c.MemberID, s.now(), 0, nil)
		return 200, f, err
	}))

	mux.HandleFunc("GET /goals", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		gs, err := plan.List(ctx, tx, viewer(c), s.now(), r.URL.Query().Get("all") == "1")
		return 200, map[string]any{"goals": gs}, err
	}))
	mux.HandleFunc("POST /goals", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in plan.Input
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		g, err := plan.Create(ctx, tx, viewer(c), in, s.now())
		return 201, g, planErr(err)
	}))
	mux.HandleFunc("GET /goals/{id}", s.system(s.goalCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		return plan.Get(ctx, tx, viewer(c), id, s.now())
	})))
	mux.HandleFunc("PATCH /goals/{id}", s.system(s.goalCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in plan.Input
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return plan.Update(ctx, tx, viewer(c), id, in, s.now())
	})))
	for path, status := range map[string]string{"accept": "active", "dismiss": "dismissed", "close": "closed"} {
		status := status
		mux.HandleFunc("POST /goals/{id}/"+path, s.system(s.goalCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
			return plan.SetStatus(ctx, tx, viewer(c), id, status, s.now())
		})))
	}
	// {"amount_paise": 600000} set aside (negative: taken out); member_id for someone else on a shared goal.
	mux.HandleFunc("POST /goals/{id}/contribute", s.system(s.goalCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in struct {
			AmountPaise int64  `json:"amount_paise"`
			MemberID    *int64 `json:"member_id"`
			Note        string `json:"note"`
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return plan.Contribute(ctx, tx, viewer(c), id, in.AmountPaise, in.MemberID, in.Note, s.now())
	})))
	// Skip this month's set-aside card.
	mux.HandleFunc("POST /goals/{id}/skip", s.system(s.goalCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		return plan.ReplyGoal(ctx, tx, viewer(c), id, "skip this month", s.now())
	})))
	mux.HandleFunc("POST /goals/{id}/reply", s.system(s.goalCall(func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error) {
		var in struct {
			Text string `json:"text"`
		}
		if err := decode(r, &in); err != nil || in.Text == "" {
			return nil, bad("text is required")
		}
		return plan.ReplyGoal(ctx, tx, viewer(c), id, in.Text, s.now())
	})))
}

func viewer(c capture.Caller) plan.Viewer {
	return plan.Viewer{HouseholdID: c.HouseholdID, MemberID: c.MemberID}
}

func (s *Server) goalCall(h func(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, r *http.Request) (any, error)) func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		out, err := h(ctx, tx, c, id, r)
		return 200, out, planErr(err)
	}
}

func cut(key string) (string, string, bool) {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] == '@' {
			return key[:i], key[i+1:], true
		}
	}
	return key, "", false
}

func planErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, plan.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, plan.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return err
}
