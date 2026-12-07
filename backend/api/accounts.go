package api

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/household"
)

func (s *Server) accountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PATCH /accounts/{id}", s.system(s.patchAccount))
	mux.HandleFunc("DELETE /accounts/{id}", s.system(s.archiveAccount))
	mux.HandleFunc("POST /accounts/{id}/restore", s.system(s.restoreAccount))
}

// patchAccount: rename, fix the bank, kind or digits, hand it to another member, set who uses it,
// or confirm an account registered from a message. Runs as the owner role: the check is
// household.UpdateAccount's (the legal owner, a manager or the admin).
func (s *Server) patchAccount(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var p household.AccountPatch
	if err := decode(r, &p); err != nil {
		return 0, nil, err
	}
	if err := household.UpdateAccount(ctx, tx, c.HouseholdID, c.MemberID, id, p, s.now()); err != nil {
		return 0, nil, err
	}
	a, err := household.GetAccount(ctx, tx, id)
	return 200, a, err
}

// archiveAccount: "Not ours". New payments on it are ignored; its history stays.
func (s *Server) archiveAccount(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := household.ArchiveAccount(ctx, tx, c.HouseholdID, c.MemberID, id, s.now()); err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"id": id, "archived": true}, nil
}

// restoreAccount: Undo after "Not ours".
func (s *Server) restoreAccount(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := household.RestoreAccount(ctx, tx, c.HouseholdID, c.MemberID, id); err != nil {
		return 0, nil, err
	}
	a, err := household.GetAccount(ctx, tx, id)
	return 200, a, err
}
