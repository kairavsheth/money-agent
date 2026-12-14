package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/spending"
)

// Spending analytics (backend/spending): voluntary spends by category against their usual, with
// obligations and budget spends apart.
//
//	GET  /spending?period=week|month[&end=YYYY-MM-DD]   both periods when period is left out
//	POST /spending/classes {category, class}            class spend | obligation | "" (back to default)
//	POST /spending/quiet {group, days?}                 "It's expected": no cards about it for days (30)
func (s *Server) spendingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /spending", s.spendingReport)
	mux.HandleFunc("POST /spending/classes", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			Category string `json:"category"`
			Class    string `json:"class"`
		}
		if err := decode(r, &in); err != nil || in.Category == "" {
			return 0, nil, bad("category is required")
		}
		if err := spending.SetClass(ctx, tx, c.HouseholdID, c.MemberID, in.Category, spending.Class(in.Class)); err != nil {
			if errors.Is(err, spending.ErrInvalid) {
				return 0, nil, bad("category must be an Expenses: account and class spend, obligation or empty")
			}
			return 0, nil, err
		}
		return 200, map[string]any{"category": in.Category, "class": in.Class}, nil
	}))
	mux.HandleFunc("POST /spending/quiet", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			Group string `json:"group"`
			Days  int    `json:"days"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, bad("group is required")
		}
		return 200, map[string]any{"group": in.Group}, spending.Quiet(ctx, tx, c.HouseholdID, c.MemberID, in.Group, in.Days, s.now())
	}))
}

// SpendingReports is GET /spending's answer.
type SpendingReports struct {
	Week  *spending.Report `json:"week,omitempty"`
	Month *spending.Report `json:"month,omitempty"`
}

func (s *Server) spendingReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	end := contexts.Today(s.now())
	if v := r.URL.Query().Get("end"); v != "" {
		d, err := time.Parse("2006-01-02", v)
		if err != nil || d.After(end) {
			s.fail(w, bad("end is a past YYYY-MM-DD"))
			return
		}
		end = d
	}
	period := r.URL.Query().Get("period")
	if period != "" && period != spending.Week && period != spending.Month {
		s.fail(w, bad("period is week or month"))
		return
	}
	from := spending.Need(spending.Month, end)
	if f := spending.Need(spending.Week, end); f.Before(from) {
		from = f
	}
	in, err := spending.Read(ctx, s.Sys, s.App, c.HouseholdID, c.MemberID, from, end)
	if err != nil {
		s.fail(w, err)
		return
	}
	var out SpendingReports
	if period != spending.Month {
		rep := spending.Compute(spending.Week, end, in.Rows, in.Classes, in.Links, in.First)
		out.Week = &rep
	}
	if period != spending.Week {
		rep := spending.Compute(spending.Month, end, in.Rows, in.Classes, in.Links, in.First)
		out.Month = &rep
	}
	writeJSON(w, 200, out)
}
