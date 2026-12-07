package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/oblig"
)

// Subscriptions and autopay mandates (C2): GET lists what the member can see (row-level security);
// PUT records what they decided: still using it, cancelling it, or who every charge is split with.
func (s *Server) subscriptionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /subscriptions", s.member(s.listSubscriptions))
	mux.HandleFunc("PUT /subscriptions/{id}", s.updateSubscription)
}

func (s *Server) listSubscriptions(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	n := s.now().In(agent.IST)
	list, err := agent.ListSubscriptions(ctx, tx, time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC))
	return 200, list, err
}

type subscriptionIn struct {
	Verdict        *string   `json:"verdict"` // using | cancel | "" (clear)
	SplitWith      *[]string `json:"split_with"`
	SplitGroupID   *int64    `json:"split_group_id"`
	SplitGroupName *string   `json:"split_group_name"`
}

func (s *Server) updateSubscription(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.signed(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in subscriptionIn
	if err := decode(r, &in); err != nil {
		s.fail(w, apiErr{400, "bad body"})
		return
	}
	if in.SplitWith != nil && len(*in.SplitWith) > 10 {
		s.fail(w, apiErr{400, "split with at most 10 people"})
		return
	}
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		_, err := writable(ctx, tx, id)
		return err
	})
	if err == nil {
		err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
			_, err := oblig.SetSubscription(ctx, tx, c.HouseholdID, id, oblig.SubUpdate{Verdict: in.Verdict,
				SplitWith: in.SplitWith, SplitGroupID: in.SplitGroupID, SplitGroupName: in.SplitGroupName})
			return err
		})
	}
	switch {
	case errors.Is(err, oblig.ErrInvalid):
		s.fail(w, apiErr{400, "not a subscription, or a verdict other than using or cancel"})
		return
	case errors.Is(err, oblig.ErrNotFound):
		s.fail(w, apiErr{404, "not found"})
		return
	case err != nil:
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "updated": true})
}
