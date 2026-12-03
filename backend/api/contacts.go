package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contacts"
)

// linkContacts stores contacts the member chose to link on their phone (phone hash only).
func (s *Server) linkContacts(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Contacts []contacts.Input `json:"contacts"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	out, err := contacts.Upsert(ctx, tx, c.HouseholdID, c.MemberID, req.Contacts)
	if errors.Is(err, contacts.ErrInvalid) {
		return 0, nil, bad(err.Error())
	}
	return 200, map[string]any{"contacts": out}, err
}

// listContacts returns the caller's own linked contacts and their UPI IDs.
func (s *Server) listContacts(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	out, err := contacts.List(ctx, tx, c.HouseholdID, c.MemberID)
	return 200, map[string]any{"contacts": out}, err
}
