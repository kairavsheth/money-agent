package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// A split payment and its Splitwise expense (Kairav, 2026-12-08):
//
//	GET  /txn/{id}/splitwise             whether a Splitwise expense is matched, the draft to add, and
//	                                     the unmatched Splitwise items near it
//	POST /txn/{id}/splitwise/add         add the draft to Splitwise (the member's tap is the confirmation)
//	POST /txn/{id}/splitwise/match       {"splitwise_link_id"}: match it to one of those items
//	POST /txn/{id}/splitwise/not-split   it isn't split after all
//	POST /splitwise/items/{id}/match     {"entry_id"} or {"proposal_id"}: a Splitwise item nothing
//	                                     matched, paired with the payment the member picks
func (s *Server) splitRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /txn/{id}/splitwise", s.member(s.splitState))
	mux.HandleFunc("POST /txn/{id}/splitwise/add", s.device(s.splitAdd))
	mux.HandleFunc("POST /txn/{id}/splitwise/match", s.member(s.splitMatch))
	mux.HandleFunc("POST /txn/{id}/splitwise/not-split", s.member(s.splitNotSplit))
	mux.HandleFunc("POST /splitwise/items/{id}/match", s.member(s.splitwiseItemMatch))
}

func splitErr(err error) error {
	switch {
	case errors.Is(err, splitwise.ErrNoExpect):
		return apiErr{404, err.Error()}
	case errors.Is(err, splitwise.ErrInvalidMatch), errors.Is(err, capture.ErrAnswered):
		return apiErr{409, err.Error()}
	case errors.Is(err, capture.ErrNotFound):
		return apiErr{404, "not found"}
	}
	return err
}

// paymentEntry is the bank or card entry behind a History row: the entry itself when it is one,
// else the one folded with it (same raw event).
func paymentEntry(ctx context.Context, q db.Q, hh, id int64) (int64, error) {
	var out int64
	err := q.QueryRow(ctx, `SELECT e.id FROM journal_entry e
		WHERE e.household_id = $1 AND (e.id = $2 OR (e.raw_event_id IS NOT NULL
		      AND e.raw_event_id = (SELECT raw_event_id FROM journal_entry WHERE id = $2)))
		  AND e.reverses_id IS NULL
		  AND (SELECT count(*) FROM posting p JOIN account_registry r ON r.account_id = p.account_id WHERE p.entry_id = e.id) = 1
		ORDER BY (e.id = $2) DESC, e.id LIMIT 1`, hh, id).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, apiErr{404, "this isn't a bank or card payment"}
	}
	return out, err
}

func (s *Server) splitTarget(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int64, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, err
	}
	if err := canSee(ctx, tx, s, c.HouseholdID, id, false); err != nil {
		return 0, err
	}
	return paymentEntry(ctx, s.Sys, c.HouseholdID, id)
}

func (s *Server) splitState(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	entry, err := s.splitTarget(ctx, tx, c, r)
	if err != nil {
		return 0, nil, err
	}
	var st splitwise.ExpectState
	err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) (err error) {
		st, err = splitwise.StateFor(ctx, stx, c.HouseholdID, c.MemberID, entry)
		return
	})
	if errors.Is(err, splitwise.ErrNoExpect) {
		return 200, map[string]any{"entry_id": entry, "status": "none", "nearby": []any{}}, nil
	}
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"entry_id": entry, "status": st.Status, "differs": st.Differs, "matched_to": st.MatchedTo,
		"draft": st.Draft, "nearby": st.Nearby, "can_add": st.CanAdd, "error": st.Error}, nil
}

// splitAdd runs the Splitwise call outside any transaction (device handler): it checks the member
// may see the payment first, as the member.
func (s *Server) splitAdd(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	var entry int64
	if err := db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) (err error) {
		entry, err = s.splitTarget(ctx, tx, c, r)
		return
	}); err != nil {
		return 0, nil, err
	}
	if s.Tick == nil || s.Tick.Splitwise == nil {
		return 0, nil, splitwise.ErrNotConfigured
	}
	conn, err := splitwise.GetConnection(ctx, s.Sys, c.MemberID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && conn.Status != splitwise.StatusActive) {
		return 0, nil, apiErr{409, "link your Splitwise first"}
	}
	if err != nil {
		return 0, nil, err
	}
	api, err := s.Tick.Splitwise(conn)
	if err != nil {
		return 0, nil, err
	}
	cr, ok := api.(splitwise.Creator)
	if !ok {
		return 0, nil, apiErr{409, splitwise.ErrCantWrite.Error()}
	}
	d, id, err := splitwise.Create(ctx, s.Sys, cr, c.HouseholdID, c.MemberID, entry, s.now())
	if err != nil {
		if errors.Is(err, splitwise.ErrInvalidMatch) || errors.Is(err, splitwise.ErrNoExpect) {
			return 0, nil, splitErr(err)
		}
		if errors.Is(err, splitwise.ErrRelink) {
			return 0, nil, apiErr{409, "Splitwise needs linking again"}
		}
		return 0, nil, apiErr{502, "Splitwise didn't take it: " + err.Error()}
	}
	return 201, map[string]any{"splitwise_expense_id": id, "draft": d,
		"done": "Added to Splitwise: " + d.Summary}, nil
}

func (s *Server) splitMatch(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var req struct {
		LinkID int64 `json:"splitwise_link_id"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	entry, err := s.splitTarget(ctx, tx, c, r)
	if err != nil {
		return 0, nil, err
	}
	err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) error {
		return splitwise.MatchManually(ctx, stx, c.HouseholdID, c.MemberID, entry, req.LinkID)
	})
	if err != nil {
		return 0, nil, splitErr(err)
	}
	return 200, map[string]any{"entry_id": entry, "splitwise_link_id": req.LinkID, "done": "Matched to Splitwise"}, nil
}

func (s *Server) splitNotSplit(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	entry, err := s.splitTarget(ctx, tx, c, r)
	if err != nil {
		return 0, nil, err
	}
	err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) error {
		return splitwise.NotSplitting(ctx, stx, c.HouseholdID, c.MemberID, entry)
	})
	if err != nil {
		return 0, nil, splitErr(err)
	}
	return 200, map[string]any{"entry_id": entry, "done": "Not split: it's all yours"}, nil
}

// splitwiseItemMatch pairs a Splitwise item nothing matched with the payment the member picked on
// its card: a posted payment, or a payment card not answered yet (a settle-up files it).
func (s *Server) splitwiseItemMatch(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	link, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		EntryID    int64 `json:"entry_id"`
		ProposalID int64 `json:"proposal_id"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if (req.EntryID == 0) == (req.ProposalID == 0) {
		return 0, nil, bad("give entry_id or proposal_id")
	}
	id, proposal := req.EntryID, false
	if req.ProposalID != 0 {
		id, proposal = req.ProposalID, true
	}
	if err := canSee(ctx, tx, s, c.HouseholdID, id, proposal); err != nil {
		return 0, nil, err
	}
	var entry int64
	err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) (err error) {
		if proposal {
			entry, err = splitwise.MatchProposal(ctx, stx, c.HouseholdID, c.MemberID, id, link, s.now())
			return err
		}
		if entry, err = paymentEntry(ctx, stx, c.HouseholdID, id); err != nil {
			return err
		}
		return splitwise.MatchManually(ctx, stx, c.HouseholdID, c.MemberID, entry, link)
	})
	if err != nil {
		return 0, nil, splitErr(err)
	}
	return 200, map[string]any{"entry_id": entry, "splitwise_link_id": link, "done": "Matched"}, nil
}
