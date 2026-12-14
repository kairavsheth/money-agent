package api

import (
	"context"
	"errors"
	"github.com/kairavsheth/money-agent/backend/features"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/rules"
	"github.com/kairavsheth/money-agent/backend/taxplan"
	"github.com/kairavsheth/money-agent/backend/taxview"
)

// The investments and tax screen (T1): the member's own holdings, capital gains and advance tax, and
// the admin's tax-rule approvals. Rules are only ever approved by the admin's own signed request.
func (s *Server) taxViewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /invest/overview", s.taxCall(s.investOverview))
	mux.HandleFunc("POST /invest/instruments/{isin}/confirm", s.taxCall(s.confirmInstrument))
	mux.HandleFunc("GET /tax/rules", taxOnly(s.taxCall(s.taxRules)))
	mux.HandleFunc("POST /tax/rules/{id}/approve", taxOnly(s.taxCall(s.approveRule)))
	mux.HandleFunc("POST /tax/rules/{id}/reject", taxOnly(s.taxCall(s.rejectRule)))
}

type taxHandler func(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error)

// taxCall runs a signed request on the system pool in one transaction, with today's date in IST.
func (s *Server) taxCall(h taxHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		c, err := auth.Device(ctx, s.Sys, r, s.now())
		if err != nil {
			s.fail(w, err)
			return
		}
		y, m, d := s.now().In(taxplan.IST).Date()
		day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		var status int
		var out any
		err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
			status, out, err = h(ctx, tx, c, day, r)
			return
		})
		if err != nil {
			s.taxViewFail(w, err)
			return
		}
		writeJSON(w, status, out)
	}
}

func (s *Server) taxViewFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, taxview.ErrForbidden):
		writeJSON(w, 403, map[string]string{"error": err.Error()})
	case errors.Is(err, taxview.ErrNotDraft):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	case errors.Is(err, taxview.ErrNeedsCite), errors.Is(err, taxview.ErrGoldenFailed), errors.Is(err, rules.ErrInvalid):
		writeJSON(w, 422, map[string]string{"error": err.Error()})
	default:
		s.writeFail(w, err)
	}
}

// investOverview is the caller's investments and tax for ?fy= (default: this year).
func (s *Server) investOverview(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	fy := r.URL.Query().Get("fy")
	o, err := taxview.Load(ctx, tx, c.HouseholdID, c.MemberID, c.IsAdmin, day, fy)
	if err != nil && fy != "" {
		return 0, nil, bad("fy must look like 2025-26")
	}
	if o != nil {
		o.TaxEnabled = features.Tax()
		if !o.TaxEnabled {
			o.HideTax()
		}
	}
	return 200, o, err
}

// confirmInstrument: "these facts are right" on an instrument whose tax facts were guessed.
func (s *Server) confirmInstrument(ctx context.Context, tx pgx.Tx, c auth.Caller, _ time.Time, r *http.Request) (int, any, error) {
	isin := r.PathValue("isin")
	if err := taxview.ConfirmFacts(ctx, tx, c.HouseholdID, c.MemberID, c.IsAdmin, isin); err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"isin": isin, "facts_source": "owner"}, nil
}

// taxRules lists the drafts waiting for the admin, with sources, tests and the caller's own impact.
func (s *Server) taxRules(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, _ *http.Request) (int, any, error) {
	ds, err := taxview.Drafts(ctx, tx, c.HouseholdID, c.MemberID, day)
	return 200, map[string]any{"drafts": ds, "can_approve": c.IsAdmin}, err
}

func (s *Server) approveRule(ctx context.Context, tx pgx.Tx, c auth.Caller, _ time.Time, r *http.Request) (int, any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, nil, bad("bad rule id")
	}
	var in struct {
		Citation *taxview.Citation `json:"citation"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
	}
	var name string
	if err := tx.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1`, c.MemberID).Scan(&name); err != nil {
		return 0, nil, err
	}
	approver := name + " (member " + strconv.FormatInt(c.MemberID, 10) + ", in the app)"
	if err := taxview.Approve(ctx, tx, c.IsAdmin, approver, id, in.Citation); err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"id": id, "status": "approved", "approved_by": approver}, nil
}

func (s *Server) rejectRule(ctx context.Context, tx pgx.Tx, c auth.Caller, _ time.Time, r *http.Request) (int, any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, nil, bad("bad rule id")
	}
	if err := taxview.Reject(ctx, tx, c.IsAdmin, id); err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"id": id, "status": "rejected"}, nil
}

// taxOnly answers 404 while tax calculations are turned off (features.Tax).
func taxOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !features.Tax() {
			http.Error(w, `{"error":"tax calculations are turned off"}`, http.StatusNotFound)
			return
		}
		h(w, r)
	}
}
