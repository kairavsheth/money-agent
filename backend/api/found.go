package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/found"
)

// foundRoutes: bills and deadlines found in the household's mail, SMS and payments (H1). Answers
// run on the owner role, scoped to the caller's household.
func (s *Server) foundRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /found", s.system(s.listFound))
	mux.HandleFunc("POST /found/{id}/accept", s.system(s.acceptFound))
	mux.HandleFunc("POST /found/{id}/ignore", s.system(s.ignoreFound))
	mux.HandleFunc("POST /found/{id}/reply", s.system(s.replyFound))
}

func foundErr(err error) error {
	switch {
	case errors.Is(err, found.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, found.ErrDecided):
		return apiErr{409, err.Error()}
	case errors.Is(err, found.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return familyErr(err)
}

func (s *Server) listFound(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	list, err := found.Pending(ctx, tx, c.HouseholdID)
	return 200, map[string]any{"found": list}, err
}

// acceptFound: POST /found/{id}/accept {member_id}: track it, with member_id paying (default: the caller).
func (s *Server) acceptFound(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		MemberID *int64 `json:"member_id"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
	}
	payer := c.MemberID
	if req.MemberID != nil {
		payer = *req.MemberID
	}
	done, err := found.Accept(ctx, tx, c.HouseholdID, c.MemberID, id, payer, s.now())
	if err != nil {
		return 0, nil, foundErr(err)
	}
	return 200, map[string]any{"done": done}, nil
}

// ignoreFound: POST /found/{id}/ignore: "not ours"; that biller or issuer is not asked about again.
func (s *Server) ignoreFound(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := found.Ignore(ctx, tx, c.HouseholdID, id); err != nil {
		return 0, nil, foundErr(err)
	}
	return 200, map[string]any{"done": "Won't ask again"}, nil
}

// replyFound: POST /found/{id}/reply {text}: an answer in words ("Dad pays", "not ours").
func (s *Server) replyFound(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	ans, err := found.Reply(ctx, tx, c.HouseholdID, c.MemberID, id, req.Text, s.now())
	if err != nil {
		return 0, nil, foundErr(err)
	}
	return 200, ans, nil
}
