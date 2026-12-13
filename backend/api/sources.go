package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/places"
	"github.com/kairavsheth/money-agent/backend/sources"
)

func (s *Server) sourceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /txn/{id}/sources", s.member(s.entrySources))
	mux.HandleFunc("GET /proposals/{id}/sources", s.member(s.proposalSources))
	mux.HandleFunc("POST /locations", s.system(s.locations))
	mux.HandleFunc("GET /sources/health", s.device(s.sourcesHealth))
}

// entrySources: everything a posted transaction was read from. The member must see the entry
// (row-level security); the sources are then read for the household.
func (s *Server) entrySources(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry WHERE id = $1)`, id).Scan(&ok); err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, apiErr{404, "not found"}
	}
	d, err := sources.ForEntry(ctx, s.Sys, c.HouseholdID, id)
	return sourcesResult(d, err)
}

// proposalSources: the same for a proposal: the member's own, or one whose posted entry they see.
func (s *Server) proposalSources(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var entry *int64
	err = s.Sys.QueryRow(ctx, `SELECT entry_id FROM txn_proposal WHERE id = $1 AND household_id = $2`, id, c.HouseholdID).Scan(&entry)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, apiErr{404, "not found"}
	}
	if err != nil {
		return 0, nil, err
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM txn_proposal WHERE id = $1)
		OR EXISTS (SELECT 1 FROM journal_entry WHERE id = $2)`, id, entry).Scan(&ok); err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, apiErr{404, "not found"}
	}
	d, err := sources.ForProposal(ctx, s.Sys, c.HouseholdID, id)
	return sourcesResult(d, err)
}

func sourcesResult(d *sources.Detail, err error) (int, any, error) {
	if errors.Is(err, sources.ErrNotFound) {
		return 0, nil, apiErr{404, "not found"}
	}
	if err != nil {
		return 0, nil, err
	}
	return 200, d, nil
}

// locations: the phone's coarse fixes (with the member's permission), clustered into places; the
// raw fixes are dropped after places.KeepDays.
func (s *Server) locations(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Fixes []places.Fix `json:"fixes"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if len(req.Fixes) > places.MaxBatch {
		return 0, nil, bad("too many fixes in one batch")
	}
	for _, f := range req.Fixes {
		if err := f.Validate(); err != nil {
			return 0, nil, bad("fix: " + err.Error())
		}
	}
	n, err := places.Record(ctx, tx, c.HouseholdID, c.MemberID, c.DeviceID, req.Fixes)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"stored": n}, nil
}

// sourcesHealth: which source is working for each member of the caller's household (phones, SMS,
// notifications, mailboxes, Splitwise), when each was last seen and its last error. Counts and
// labels only, never message text.
func (s *Server) sourcesHealth(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	h, err := sources.ForHousehold(ctx, s.Sys, c.HouseholdID, s.now())
	return 200, h, err
}
