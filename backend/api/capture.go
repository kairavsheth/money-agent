package api

import (
	"context"
	"errors"
	"github.com/kairavsheth/money-agent/backend/telemetry"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/parsers"
	"github.com/kairavsheth/money-agent/backend/settle"
)

// system runs a phone request on the owner pool, for work that spans the household's phones
// (capture dedupe, answers that post to the ledger). The caller is authenticated first and every
// function it calls checks ownership itself.
func (s *Server) system(h func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		ac, err := auth.Device(ctx, s.Sys, r, s.now())
		if err != nil {
			s.fail(w, err)
			return
		}
		c := capture.Caller{HouseholdID: ac.HouseholdID, MemberID: ac.MemberID, DeviceID: ac.DeviceID}
		telemetry.Note(w, ac.MemberID, nil)
		var status int
		var out any
		ctx, after := withAfter(ctx)
		err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
			status, out, err = h(ctx, tx, c, r)
			return
		})
		if err != nil {
			s.fail(w, captureErr(err))
			return
		}
		after.run(ctx)
		writeJSON(w, status, out)
	}
}

func captureErr(err error) error {
	switch {
	case errors.Is(err, capture.ErrNotFound):
		return apiErr{404, err.Error()}
	case errors.Is(err, capture.ErrAnswered):
		return apiErr{409, err.Error()}
	case errors.Is(err, capture.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return err
}

func (s *Server) events(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Events []capture.Event `json:"events"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	res, err := capture.Ingest(ctx, tx, c, req.Events)
	if err != nil {
		return 0, nil, err
	}
	s.kickSystem1(ctx, c.HouseholdID, c.MemberID) // new payments: decide them once this commits
	// A card bill payment waiting for its bank debit: pair it now if this batch brought that debit
	// (or the card side), so the debit isn't asked about as spending.
	var waiting bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM card_payment cp JOIN txn_proposal p ON p.id = cp.proposal_id
		WHERE cp.household_id = $1 AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE p.entry_id IN (t.out_entry_id, t.in_entry_id)))`,
		c.HouseholdID).Scan(&waiting); err != nil {
		return 0, nil, err
	}
	if waiting {
		if _, err := settle.PairTransfers(ctx, tx, c.HouseholdID, s.now()); err != nil {
			return 0, nil, err
		}
	}
	return 200, map[string]any{"results": res}, nil
}

func (s *Server) answers(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var a capture.Answer
	if err := decode(r, &a); err != nil {
		return 0, nil, err
	}
	res, err := capture.Apply(ctx, tx, c, a, s.now())
	return 200, res, err
}

func (s *Server) proposals(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "pending"
	}
	limit := 200
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l < 1000 {
		limit = l
	}
	list, err := capture.ListProposals(ctx, tx, c, status, limit)
	return 200, map[string]any{"proposals": list}, err
}

func (s *Server) categories(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	cats, err := capture.Categories(ctx, tx, c.HouseholdID)
	return 200, cats, err
}

func (s *Server) heartbeat(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var hb capture.Heartbeat
	if err := decode(r, &hb); err != nil {
		return 0, nil, err
	}
	return 200, map[string]bool{"ok": true}, capture.RecordHeartbeat(ctx, tx, c, hb, s.now())
}

func (s *Server) fcmToken(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		FCMToken string `json:"fcm_token"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	return 200, map[string]bool{"ok": true}, capture.SetFCMToken(ctx, tx, c, req.FCMToken)
}

// templates serves the active parser templates; phones parse with them and report the id they used.
func (s *Server) templates(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	ts, err := parsers.Active(ctx, tx)
	return 200, map[string]any{"templates": ts}, err
}

// settleBalances: what the member owes and is owed (the admin also sees the family pool's balances).
func (s *Server) settleBalances(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	rep, err := settle.Compute(ctx, tx, c.HouseholdID)
	if err != nil {
		return 0, nil, err
	}
	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM member WHERE id = $1`, c.MemberID).Scan(&role); err != nil {
		return 0, nil, err
	}
	return 200, rep.For(c.MemberID, role == "admin"), nil
}

// askMember: "Ask Dad" about one payment (POST /proposals/{id}/ask {member_id, text}).
func (s *Server) askMember(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		MemberID int64  `json:"member_id"`
		Text     string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if err := capture.Ask(ctx, tx, c, id, req.MemberID, req.Text, s.now()); err != nil {
		return 0, nil, err
	}
	list, err := capture.Asks(ctx, tx, c, id)
	return 200, map[string]any{"members": list}, err
}

// asks: who can be asked about a payment, and who was (GET /proposals/{id}/asks).
func (s *Server) asks(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	list, err := capture.Asks(ctx, tx, c, id)
	return 200, map[string]any{"members": list}, err
}
