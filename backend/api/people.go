package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/people"
)

// peopleRoutes: the people ledger (N1, backend/people): loans with people outside the household,
// repayments, loans let go, and gifts. Money only moves on the member's own request.
func (s *Server) peopleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /people/ledger", s.member(func(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
		list, err := people.List(ctx, tx, c.HouseholdID, c.MemberID, r.URL.Query().Get("person"))
		return 200, map[string]any{"people": list}, err
	}))
	mux.HandleFunc("POST /people/loans", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			people.LoanInput
			ItemID int64 `json:"item_id,omitempty"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		if in.AmountPaise == 0 && in.ItemID != 0 && (in.Kind == people.RepaidToMe || in.Kind == people.RepaidByMe) {
			// "Paid in cash" on a card with nothing said: all that's open.
			p, err := people.Balance(ctx, tx, c.HouseholdID, c.MemberID, in.Person)
			if err != nil {
				return 0, nil, err
			}
			in.AmountPaise = p.LentPaise
			if in.Kind == people.RepaidByMe {
				in.AmountPaise = p.OwePaise
			}
		}
		e, err := people.RecordLoan(ctx, tx, c.HouseholdID, c.MemberID, in.LoanInput, "member", s.now())
		if err == nil {
			err = closeItem(ctx, tx, c, in.ItemID)
		}
		return 201, e, peopleErr(err)
	}))
	mux.HandleFunc("POST /people/forgive", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			Person      string `json:"person"`
			AmountPaise int64  `json:"amount_paise"`
			ItemID      int64  `json:"item_id"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		e, err := people.Forgive(ctx, tx, c.HouseholdID, c.MemberID, in.Person, in.AmountPaise, s.now())
		if err == nil {
			err = closeItem(ctx, tx, c, in.ItemID)
		}
		return 200, e, peopleErr(err)
	}))
	mux.HandleFunc("POST /people/later", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in struct {
			Person    string `json:"person"`
			Direction string `json:"direction"`
			Days      int    `json:"days"`
			ItemID    int64  `json:"item_id"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		err := people.Later(ctx, tx, c.HouseholdID, c.MemberID, in.Person, in.Direction, in.Days, s.now())
		if err == nil {
			err = closeItem(ctx, tx, c, in.ItemID)
		}
		return 200, map[string]any{"ok": true}, peopleErr(err)
	}))
	mux.HandleFunc("POST /people/gifts", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in people.GiftInput
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		var e people.Event
		var err error
		if in.ProposalID != 0 {
			e, err = s.linkGift(ctx, tx, c, in)
		} else {
			e, err = people.AddGift(ctx, tx, c.HouseholdID, c.MemberID, in, "member", s.now())
		}
		return 201, e, peopleErr(err)
	}))
	mux.HandleFunc("GET /people/gifts/matches", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		qv := r.URL.Query()
		amt, _ := strconv.ParseInt(qv.Get("amount_paise"), 10, 64)
		list, err := people.GiftMatches(ctx, tx, c.HouseholdID, c.MemberID, qv.Get("direction"), amt, qv.Get("on"), qv.Get("person"), s.now())
		if list == nil {
			list = []people.GiftMatch{}
		}
		return 200, map[string]any{"matches": list}, peopleErr(err)
	}))
	mux.HandleFunc("DELETE /people/gifts/{id}", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		return 200, map[string]any{"deleted": id}, peopleErr(people.DeleteGift(ctx, tx, c.HouseholdID, c.MemberID, id))
	}))
	mux.HandleFunc("POST /people/confirm/{id}", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		e, err := people.Confirmed(ctx, tx, c.HouseholdID, c.MemberID, id, s.now())
		return 200, e, peopleErr(err)
	}))
	mux.HandleFunc("POST /people/found/{id}/loan", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		out, err := s.foundLoan(ctx, tx, c, id)
		return 200, out, peopleErr(err)
	}))
	mux.HandleFunc("POST /people/cards/{id}/reply", s.system(func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		var in struct {
			Text string `json:"text"`
		}
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		out, err := s.loanReply(ctx, tx, c, id, in.Text)
		return 200, out, peopleErr(err)
	}))
}

func peopleErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, people.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, people.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return err
}

// closeItem resolves the member's card a tap came from (none when id is 0).
func closeItem(ctx context.Context, q pgx.Tx, c capture.Caller, id int64) error {
	if id == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE id = $1 AND household_id = $2 AND member_id = $3 AND status = 'open'`, id, c.HouseholdID, c.MemberID)
	return err
}

type loanCard struct {
	kind    string
	payload map[string]any
}

func memberItem(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, kinds ...string) (loanCard, error) {
	var lc loanCard
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT kind, payload FROM inbox_item WHERE id = $1 AND household_id = $2 AND member_id = $3
		AND status = 'open' AND kind = ANY($4)`, id, c.HouseholdID, c.MemberID, kinds).Scan(&lc.kind, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return lc, people.ErrNotFound
	}
	if err != nil {
		return lc, err
	}
	return lc, json.Unmarshal(raw, &lc.payload)
}

// foundLoan: "Yes, a loan" on a loan_found card files the payment out and the one back as a loan to
// that person that was paid back.
func (s *Server) foundLoan(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64) (any, error) {
	lc, err := memberItem(ctx, tx, c, id, "loan_found")
	if err != nil {
		return nil, err
	}
	person, _ := lc.payload["person"].(string)
	debit, credit := int64(num(lc.payload["debit_proposal_id"])), int64(num(lc.payload["credit_proposal_id"]))
	acc, name, err := people.EnsureLoanAccount(ctx, tx, c.HouseholdID, c.MemberID, person, people.DirLent)
	if err != nil {
		return nil, err
	}
	_ = acc
	for _, pid := range []int64{debit, credit} {
		p, err := capture.GetProposal(ctx, tx, c, pid)
		if err != nil {
			return nil, err
		}
		a := capture.Answer{ProposalID: pid, Action: "change", Category: name}
		if p.Direction == "debit" {
			a.SpentFor = "member"
		}
		if _, err := capture.Apply(ctx, tx, c, a, s.now()); err != nil {
			return nil, err
		}
	}
	if err := closeItem(ctx, tx, c, id); err != nil {
		return nil, err
	}
	return map[string]any{"filed": true, "done": "Filed as a loan to " + person + ", paid back"}, nil
}

// linkGift: a gift paid by UPI, bank or card is the payment the member picked, filed as a gift
// (unless it already is), with what they said about it on its people-ledger row. Nothing is booked
// twice: the payment is the money.
func (s *Server) linkGift(ctx context.Context, tx pgx.Tx, c capture.Caller, in people.GiftInput) (people.Event, error) {
	p, err := capture.GetProposal(ctx, tx, c, in.ProposalID)
	if errors.Is(err, capture.ErrNotFound) {
		return people.Event{}, people.ErrNotFound
	}
	if err != nil {
		return people.Event{}, err
	}
	if want := map[string]string{"given": "debit", "received": "credit"}[in.Direction]; want != p.Direction {
		return people.Event{}, fmt.Errorf("%w: that payment went the other way", people.ErrInvalid)
	}
	cat := people.GiftCategory(in.Direction)
	if p.Category == nil || !people.IsGift(*p.Category) || p.Status == "pending" {
		a := capture.Answer{ProposalID: p.ID, Action: "change", Category: cat}
		if p.Direction == "debit" {
			a.SpentFor = "member"
			if in.Household {
				a.SpentFor = "family"
			}
		}
		if _, err := capture.Apply(ctx, tx, c, a, s.now()); err != nil {
			if errors.Is(err, capture.ErrInvalid) || errors.Is(err, capture.ErrAnswered) {
				return people.Event{}, fmt.Errorf("%w: %v", people.ErrInvalid, err)
			}
			return people.Event{}, err
		}
	}
	return people.LinkGift(ctx, tx, c.HouseholdID, c.MemberID, in, s.now())
}

// loanReply: words on a loan reminder or owed card.
func (s *Server) loanReply(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, text string) (any, error) {
	if strings.TrimSpace(text) == "" || len(text) > 1000 {
		return nil, bad("say something (at most 1000 characters)")
	}
	lc, err := memberItem(ctx, tx, c, id, "loan_reminder", "loan_owed")
	if err != nil {
		return nil, err
	}
	person, _ := lc.payload["person"].(string)
	dir := people.DirLent
	if lc.kind == "loan_owed" {
		dir = people.DirBorrowed
	}
	ans := people.ParseAnswer(text, s.now())
	done := ""
	switch {
	case ans.Action == "forgive" && dir == people.DirLent:
		if _, err := people.Forgive(ctx, tx, c.HouseholdID, c.MemberID, person, 0, s.now()); err != nil {
			return nil, err
		}
		done = "Let it go: counted as a gift to " + person
	case ans.Action == "later":
		if err := people.Later(ctx, tx, c.HouseholdID, c.MemberID, person, dir, ans.Days, s.now()); err != nil {
			return nil, err
		}
		done = fmt.Sprintf("I'll ask again in %d days", ans.Days)
	case ans.Action == "paid":
		p, err := people.Balance(ctx, tx, c.HouseholdID, c.MemberID, person)
		if err != nil {
			return nil, err
		}
		kind, open := people.RepaidToMe, p.LentPaise
		if dir == people.DirBorrowed {
			kind, open = people.RepaidByMe, p.OwePaise
		}
		amt := ans.AmountPaise
		if amt == 0 || amt > open {
			amt = open
		}
		if _, err := people.RecordLoan(ctx, tx, c.HouseholdID, c.MemberID, people.LoanInput{Person: person, Kind: kind,
			AmountPaise: amt, How: "cash"}, "member", s.now()); err != nil {
			return nil, err
		}
		done = "Marked " + rupees(amt) + " paid back in cash"
		if amt < open {
			done += "; " + rupees(open-amt) + " still open"
		}
	default:
		return map[string]any{"filed": false, "question": "Did they pay you back, should I let it go, or ask again later?"}, nil
	}
	if err := closeItem(ctx, tx, c, id); err != nil {
		return nil, err
	}
	return map[string]any{"filed": true, "done": done}, nil
}

// personCategory: words on a payment card that say it was a loan, a repayment or a gift ("lent it
// to him", "she paid me back", "shagun") pick the person's loan account or the gift category.
func personCategory(ctx context.Context, tx pgx.Tx, c capture.Caller, p capture.Proposal, text string, f *dictation.Fill) error {
	w := people.Words(text)
	if w == "" {
		return nil
	}
	hints, err := people.Hints(ctx, tx, c.HouseholdID, c.MemberID, []int64{p.ID})
	if err != nil {
		return err
	}
	h, ok := hints[p.ID]
	if !ok {
		return nil
	}
	debit := p.Direction == "debit"
	cat := ""
	switch w {
	case "gift":
		cat = people.GiftsIncome
		if debit {
			cat = people.GiftsExpense
		}
	case "lent":
		cat = h.LentKey
	case "borrowed":
		cat = h.BorrowKey
	case "repaid":
		cat = h.LentKey // they paid the member back
		if debit {
			cat = h.BorrowKey
		}
	case "loan":
		cat = h.BorrowKey
		if debit || h.LentPaise > 0 {
			cat = h.LentKey
		}
	}
	if cat == "" {
		return nil
	}
	f.Category = cat
	if debit && (w != "gift") && f.For == "" {
		f.For = "me"
	}
	f.Understood = append(f.Understood, people.WordsLabel(cat, h.Person, debit))
	return nil
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return 0
}

func rupees(p int64) string { return home.Rupees(p) }
