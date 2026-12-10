package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

//	GET /txn/{id}/page        a posted transaction as one card of blocks (home.TxnPage)
//	GET /proposals/{id}/page  the same for a payment, posted or not
//
// The phone draws the blocks in order; each editor block opens its own native picker and loads
// what it needs from the endpoints it already uses (sources, comments, splitwise, asks).
func (s *Server) pageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /txn/{id}/page", s.member(s.txnPage(false)))
	mux.HandleFunc("GET /proposals/{id}/page", s.member(s.txnPage(true)))
}

func (s *Server) txnPage(proposal bool) func(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	return func(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		if err := canSee(ctx, tx, s, c.HouseholdID, id, proposal); err != nil {
			return 0, nil, err
		}
		var f home.PageFacts
		if proposal {
			f.ProposalID = id
			var entry *int64
			var status string
			if err := s.Sys.QueryRow(ctx, `SELECT entry_id, status FROM txn_proposal WHERE id = $1 AND household_id = $2`, id, c.HouseholdID).
				Scan(&entry, &status); err != nil {
				return 0, nil, err
			}
			f.Pending = status == "pending"
			if entry != nil {
				f.EntryID = *entry
			}
		} else {
			f.EntryID = id
			var pid *int64
			if err := s.Sys.QueryRow(ctx, `SELECT min(id) FROM txn_proposal WHERE household_id = $1 AND entry_id = ANY(
				SELECT o.id FROM journal_entry e JOIN journal_entry o ON o.id = e.id OR (e.raw_event_id IS NOT NULL AND o.raw_event_id = e.raw_event_id)
				WHERE e.id = $2) AND status IN ('confirmed','edited','auto_posted')`, c.HouseholdID, id).Scan(&pid); err != nil {
				return 0, nil, err
			}
			if pid != nil {
				f.ProposalID = *pid
			}
		}
		if f.EntryID > 0 {
			// The row as History shows it, read as the member; an entry they can't see has none.
			rows, err := home.Entries(ctx, tx, []int64{f.EntryID})
			if err != nil {
				return 0, nil, err
			}
			if len(rows) > 0 {
				f.Row = &rows[0]
			}
			if f.ProposalID == 0 {
				switch _, err := splitwise.EntryLink(ctx, s.Sys, c.HouseholdID, f.EntryID); {
				case err == nil:
					f.SplitwiseShare = true
				case !errors.Is(err, splitwise.ErrNotSplitwise):
					return 0, nil, err
				}
			}
			if pay, err := paymentEntry(ctx, s.Sys, c.HouseholdID, f.EntryID); err == nil {
				var st splitwise.ExpectState
				err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) (err error) {
					st, err = splitwise.StateFor(ctx, stx, c.HouseholdID, c.MemberID, pay)
					return
				})
				switch {
				case err == nil:
					f.SplitStatus, f.SplitDiffers = st.Status, st.Differs != ""
				case !errors.Is(err, splitwise.ErrNoExpect):
					return 0, nil, err
				}
			}
		}
		return 200, map[string]any{"entry_id": f.EntryID, "proposal_id": f.ProposalID, "blocks": home.TxnPage(f)}, nil
	}
}
