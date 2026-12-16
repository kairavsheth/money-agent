package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/debitcard"
	"github.com/kairavsheth/money-agent/backend/household"
)

func (s *Server) accountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PATCH /accounts/{id}", s.system(s.patchAccount))
	mux.HandleFunc("DELETE /accounts/{id}", s.system(s.archiveAccount))
	mux.HandleFunc("POST /accounts/{id}/restore", s.system(s.restoreAccount))
	mux.HandleFunc("POST /proposals/{id}/paid-from", s.system(s.paidFrom))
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

// paidFrom: the member says which bank account a payment held on a debit card came from (the
// debit_card_paid_from card). Only someone who may manage the card, or the account, may say so.
func (s *Server) paidFrom(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	pid, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		RegistryID int64 `json:"registry_id"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	var card int64
	if err := tx.QueryRow(ctx, `SELECT p.registry_id FROM txn_proposal p JOIN account_registry g ON g.id = p.registry_id
		WHERE p.id = $1 AND p.household_id = $2 AND g.kind = 'debit_card'`, pid, c.HouseholdID).Scan(&card); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil, apiErr{409, "this payment isn't waiting on a debit card any more"}
		}
		return 0, nil, err
	}
	if err := household.CanManage(ctx, tx, c.HouseholdID, c.MemberID, card); err != nil {
		return 0, nil, err
	}
	ok, err := debitcard.Settle(ctx, tx, c.HouseholdID, pid, req.RegistryID, "user", s.now())
	if err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, bad("pick one of the household's bank accounts")
	}
	return 200, map[string]any{"proposal_id": pid, "registry_id": req.RegistryID}, nil
}
