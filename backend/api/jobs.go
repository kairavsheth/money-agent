package api

import (
	"errors"
	"net/http"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/tick"
)

// POST /admin/jobs/{kind}/run[?scope=]: the household admin runs one of the household's jobs now
// (re-read, re-match, refresh cards after a fix) instead of waiting for its schedule, which stays as
// it was. A temporary hook while the books are being fixed (Kairav 2026-12-17); admin devices only.
func (s *Server) runJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ac, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	var role string
	if err := s.Sys.QueryRow(ctx, `SELECT role FROM member WHERE id = $1 AND household_id = $2`, ac.MemberID, ac.HouseholdID).
		Scan(&role); err != nil {
		s.fail(w, err)
		return
	}
	if role != "admin" {
		s.fail(w, apiErr{403, "only the household admin can do this"})
		return
	}
	if s.Tick == nil {
		s.fail(w, apiErr{503, "jobs are not configured"})
		return
	}
	res, err := s.Tick.RunNow(ctx, ac.HouseholdID, r.PathValue("kind"), r.URL.Query().Get("scope"))
	if errors.Is(err, tick.ErrNoJob) {
		s.fail(w, apiErr{409, err.Error()})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, res)
}
