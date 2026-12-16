package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/settle"
)

// answerTransfer: POST /settle/transfers/{id} {counts: <purpose key>|owed|support|not_transfer,
// note}. Money moved between two members' accounts is a loan, paying back, pocket money, a gift,
// support, money for family expenses, their own money, something else (with words), or not a
// transfer at all (settle.Purposes).
func (s *Server) answerTransfer(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, nil, apiErr{400, "bad transfer id"}
	}
	var req struct {
		Counts string `json:"counts"`
		Note   string `json:"note"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if err := s.setTransfer(ctx, tx, c, id, req.Counts, req.Note); err != nil {
		return 0, nil, err
	}
	return 200, map[string]bool{"ok": true}, nil
}

// replyTransfer: POST /settle/transfers/{id}/reply {text}: the transfer card's answer in the
// member's own words ("birthday gift", "pocket money for December", "he'll return it").
func (s *Server) replyTransfer(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, nil, apiErr{400, "bad transfer id"}
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if strings.TrimSpace(req.Text) == "" {
		return 200, map[string]any{"filed": false, "question": "What was it? A loan, paying back, pocket money, a gift, for family expenses…"}, nil
	}
	key, note := settle.ParsePurpose(req.Text)
	if err := s.setTransfer(ctx, tx, c, id, key, note); err != nil {
		return 0, nil, err
	}
	done := "Undone: both payments will be asked about"
	if p, ok := settle.PurposeOf(key); ok {
		done = "Noted as " + strings.ToLower(p.Label)
		switch p.Counts {
		case settle.CountsOwed:
			done += ", counted in who owes whom"
		case settle.CountsFamily:
			done += ", counted as family money"
		default:
			done += ", nobody owes it"
		}
		if key == "other" {
			done = "Noted: " + note + ". Nobody owes it"
		}
	}
	return 200, map[string]any{"filed": true, "done": done}, nil
}

func (s *Server) setTransfer(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, answer, note string) error {
	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM member WHERE id = $1`, c.MemberID).Scan(&role); err != nil {
		return err
	}
	err := settle.Answer(ctx, tx, c.HouseholdID, c.MemberID, role == "admin", id, answer, note, s.now())
	switch {
	case errors.Is(err, settle.ErrNoTransfer):
		return apiErr{404, err.Error()}
	case errors.Is(err, settle.ErrBadAnswer):
		return apiErr{400, err.Error()}
	}
	return err
}

// transferCards: "Dad sent you ₹1,10,000: what was it?" for transfers between members that nobody
// has answered, newest first, at most two at a time (Kairav 2026-12-15: ask once per transfer;
// until answered it counts in no balance). The three likeliest answers are chips (this pair's
// earlier answers first); "Something else" opens People with every answer, and words go to reply.
func transferCards(rep settle.Report, members []home.Member, me int64, now time.Time) []home.Card {
	lines := rep.Unanswered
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
		amount := home.Rupees(ln.AmountPaise)
		c := home.Card{ID: "xfer:" + strconv.FormatInt(ln.TransferID, 10), Kind: "transfer_counts", Tag: "Family", At: now,
			Title: fmt.Sprintf("%s sent %s %s on %s: what was it?", name(ln.FromMember, true), receiver, amount, day),
			Body:  fmt.Sprintf("%s → %s. A loan or paying back counts in who owes whom; pocket money, a gift or support doesn't.", ln.From, ln.To),
			Reply: &home.Reply{Method: "POST", Path: path + "/reply", Placeholder: "Birthday gift, pocket money, he'll return it…"}}
		for _, k := range rep.Suggest(ln) {
			if len(c.Actions) == 3 {
				break
			}
			p, _ := settle.PurposeOf(k)
			done := p.Done
			if strings.Contains(done, "%") {
				done = fmt.Sprintf(done, receiver, sender, amount)
			}
			c.Actions = append(c.Actions, act(p.Label, p.Key, done))
		}
		c.Actions = append(c.Actions,
			home.Action{Label: "Something else", Type: home.Open, Page: "people"},
			act("Not a transfer", settle.CountsNotTransfer, "Undone: both payments will be asked about"),
			home.Action{Label: "Later", Type: home.Snooze, Hours: 72},
		)
		out = append(out, c)
	}
	return out
}
