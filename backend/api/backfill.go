package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/backfill"
	"github.com/kairavsheth/money-agent/backend/capture"
)

// Backfill: any member reads every source of the household back to a date they pick, and every
// phone sees the run and reports its own SMS read-back.
func (s *Server) backfillRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /backfill", s.system(s.backfillStatus))
	mux.HandleFunc("POST /backfill", s.system(s.startBackfill))
	mux.HandleFunc("POST /backfill/{id}/device", s.system(s.reportBackfill))
}

func backfillErr(err error) error {
	switch {
	case errors.Is(err, backfill.ErrInvalid):
		return bad(err.Error())
	case errors.Is(err, backfill.ErrNotFound):
		return pgx.ErrNoRows
	}
	return err
}

func (s *Server) backfillStatus(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	st, err := backfill.Latest(ctx, tx, c.HouseholdID)
	return 200, st, err
}

func (s *Server) startBackfill(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Since string `json:"since"`
		// Processing: who reads what the rules can't, "external" (the backfill processor, the
		// default) or "model".
		Processing string `json:"processing"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if _, err := backfill.Start(ctx, tx, c.HouseholdID, c.MemberID, req.Since, s.now(), req.Processing); err != nil {
		return 0, nil, backfillErr(err)
	}
	st, err := backfill.Latest(ctx, tx, c.HouseholdID)
	return 201, st, err
}

func (s *Server) reportBackfill(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var d backfill.DeviceReport
	if err := decode(r, &d); err != nil {
		return 0, nil, err
	}
	if err := backfill.Report(ctx, tx, c.HouseholdID, c.DeviceID, id, d, s.now()); err != nil {
		return 0, nil, backfillErr(err)
	}
	return 200, map[string]bool{"ok": true}, nil
}
