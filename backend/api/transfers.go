package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/settle"
)

// answerTransfer: POST /settle/transfers/{id} {counts: owed|support|not_transfer}. Money moved
// between two members' accounts is a loan or paying back, support, or not a transfer at all.
func (s *Server) answerTransfer(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, nil, apiErr{400, "bad transfer id"}
	}
	var req struct {
		Counts string `json:"counts"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM member WHERE id = $1`, c.MemberID).Scan(&role); err != nil {
		return 0, nil, err
	}
	err = settle.Answer(ctx, tx, c.HouseholdID, c.MemberID, role == "admin", id, req.Counts, s.now())
	switch {
	case errors.Is(err, settle.ErrNoTransfer):
		return 0, nil, apiErr{404, err.Error()}
	case err != nil && req.Counts != settle.CountsOwed && req.Counts != settle.CountsSupport && req.Counts != settle.CountsNotTransfer:
		return 0, nil, apiErr{400, err.Error()}
	case err != nil:
		return 0, nil, err
	}
	return 200, map[string]bool{"ok": true}, nil
}

// transferCards: "Dad sent you ₹1,10,000: what was it?" for transfers between members that nobody
// has answered, newest first, at most two at a time (Kairav 2026-12-15: ask once per transfer;
// until answered it counts in no balance).
func transferCards(lines []settle.Line, members []home.Member, me int64, now time.Time) []home.Card {
	name := func(id int64, subject bool) string {
		if id == me {
			if subject {
				return "You"
			}
			return "you"
		}
		if id == settle.Pool {
			return "the family account"
		}
		for _, m := range members {
			if m.ID == id {
				return m.Call()
			}
		}
		return "someone"
	}
	var out []home.Card
	for i := len(lines) - 1; i >= 0 && len(out) < 2; i-- {
		ln := lines[i]
		if ln.FromMember != me && ln.ToMember != me {
			continue // the admin sees the pool's in the breakdown, not as cards
		}
		day := ln.Date
		if t, err := time.Parse("2006-01-02", ln.Date); err == nil {
			day = t.Format("2 Jan")
		}
		path := fmt.Sprintf("/settle/transfers/%d", ln.TransferID)
		act := func(label, counts, done string) home.Action {
			return home.Action{Label: label, Type: home.Call, Method: "POST", Path: path, Body: map[string]any{"counts": counts}, Done: done, Clears: true}
		}
		receiver := name(ln.ToMember, false)
		sender := name(ln.FromMember, false)
		c := home.Card{ID: "xfer:" + strconv.FormatInt(ln.TransferID, 10), Kind: "transfer_counts", Tag: "Family", At: now,
			Title: fmt.Sprintf("%s sent %s %s on %s: what was it?", name(ln.FromMember, true), receiver, home.Rupees(ln.AmountPaise), day),
			Body:  fmt.Sprintf("%s → %s. A loan or paying back counts in who owes whom; support doesn't.", ln.From, ln.To)}
		c.Actions = []home.Action{
			act("Loan", settle.CountsOwed, fmt.Sprintf("Counted: %s owes %s %s", receiver, sender, home.Rupees(ln.AmountPaise))),
			act("Paying back", settle.CountsOwed, "Counted as paying back"),
			act("Support", settle.CountsSupport, "Noted as support, nobody owes it"),
			act("Not a transfer", settle.CountsNotTransfer, "Undone: both payments will be asked about"),
			{Label: "Later", Type: home.Snooze, Hours: 72},
		}
		out = append(out, c)
	}
	return out
}
