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
	"github.com/kairavsheth/money-agent/backend/system1"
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
		// Someone else's payment opens too, to look at (Kairav, 2026-12-16: the family is open).
		readOnly, err := openIfFamily(ctx, tx, func() error { return canSee(ctx, tx, s, c.HouseholdID, id, proposal) })
		if err != nil {
			return 0, nil, err
		}
		var f home.PageFacts
		f.ReadOnly = readOnly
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
			// Paid on Splitwise with no bank or card payment matched yet: offer the likely ones.
			switch link, cands, err := splitwise.Unpaired(ctx, s.Sys, c.HouseholdID, c.MemberID, f.EntryID); {
			case err == nil:
				f.UnpairedLink = link
				for _, x := range cands {
					p := home.Paise(x.Narration, -abs(x.Paise))
					p.EntryID, p.ProposalID, p.Date = x.EntryID, x.ProposalID, x.Date
					f.UnpairedPicks = append(f.UnpairedPicks, p)
				}
			case !errors.Is(err, splitwise.ErrNotUnpaired):
				return 0, nil, err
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
		if f.ReadOnly && f.EntryID > 0 {
			// Whose it is: who spent it, else who owns the account it touched.
			if err := s.Sys.QueryRow(ctx, `SELECT COALESCE(
				(SELECT m.display_name FROM journal_entry e JOIN journal_entry o
				   ON o.id = e.id OR (e.raw_event_id IS NOT NULL AND o.raw_event_id = e.raw_event_id)
				 JOIN txn_attribution t ON t.entry_id = o.id JOIN member m ON m.id = t.spent_by_member_id
				 WHERE e.id = $2 AND e.household_id = $1 ORDER BY o.id LIMIT 1),
				(SELECT m.display_name FROM posting p JOIN account_registry r ON r.account_id = p.account_id
				 JOIN member m ON m.id = r.legal_owner_member_id WHERE p.entry_id = $2 ORDER BY p.id LIMIT 1), '')`,
				c.HouseholdID, f.EntryID).Scan(&f.Owner); err != nil {
				return 0, nil, err
			}
		}
		if f.ProposalID > 0 {
			// The association graph orders the editors that aren't urgent (System 1, no model call).
			var merchant *string
			if err := s.Sys.QueryRow(ctx, `SELECT merchant_key FROM txn_proposal WHERE id = $1 AND household_id = $2`,
				f.ProposalID, c.HouseholdID).Scan(&merchant); err != nil {
				return 0, nil, err
			}
			if merchant != nil {
				if f.Usual, err = system1.Usual(ctx, s.Sys, c.HouseholdID, *merchant, s.now()); err != nil {
					return 0, nil, err
				}
			}
		}
		out := map[string]any{"entry_id": f.EntryID, "proposal_id": f.ProposalID, "blocks": home.TxnPage(f)}
		if f.ReadOnly {
			out["read_only"] = true
		}
		if f.Row != nil && !f.ReadOnly {
			// What the page opens with, worked out like the History row (the sources' own amount is
			// the ledger's, which for a Splitwise item is only what moved to people).
			out["amount_paise"], out["name"] = home.PageHead(*f.Row)
		}
		return 200, out, nil
	}
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
