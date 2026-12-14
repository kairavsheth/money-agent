package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/router"
)

// The people ledger (backend/people): a read tool under the member's row-level security; record_gift
// (context lane: a note of a gift with no money in the books, undoable); note_loan (money lane: a
// card the member taps to record a cash or earlier loan, never posted by the agent).

var peopleTools = []router.Tool{
	{Name: "people_ledger", Description: "Money with people outside the household, from the member's side: loans they gave " +
		"(lent, still owed to them, since when) and took (borrowed, still owed by them), repayments, loans let go, gifts given " +
		"and received (amount or the thing, occasion, date; household gifts too), and each person's Splitwise balance, which " +
		"is separate from loans. Use it for \"who owes me\", \"what did the Mehtas give at the wedding\", \"what should we give " +
		"back\". person narrows it to one person (a name or part of one).",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "person": {"type": "string", "maxLength": 80}}}`)},
	{Name: "record_gift", Description: "Record a gift the member told you about. how says how it was paid: cash (an " +
		"envelope, notes handed over) puts a card on their home screen to book it from or into their cash wallet with one " +
		"tap, so it shows in History; nothing is booked until they tap. bank (UPI, bank or card) is noted now and taken over " +
		"by its payment once that is filed as a gift, so it never counts twice. none: a present that was a thing, or money " +
		"that didn't pass through the household's accounts. amount_rupees is the amount the member said; item when it was a " +
		"thing. household: from or to the whole household. Can be undone.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["person", "direction", "how"], "properties": {
  "person": {"type": "string", "minLength": 1, "maxLength": 80},
  "direction": {"type": "string", "enum": ["given", "received"]},
  "how": {"type": "string", "enum": ["cash", "bank", "none"]},
  "amount_rupees": {"type": "integer", "minimum": 1, "maximum": 100000000},
  "item": {"type": "string", "maxLength": 100},
  "occasion": {"type": "string", "maxLength": 100},
  "on": {"type": "string", "description": "YYYY-MM-DD; leave out for today"},
  "household": {"type": "boolean"}}}`)},
	{Name: "note_loan", Description: "When the member says they lent, borrowed or were paid back in cash, or that a loan " +
		"is from before they used the app (\"Ravi owes me 10,000 from March\"), put a card on their home screen to record it " +
		"with one tap. Nothing is booked until they tap. Bank or UPI payments are not noted here: they are filed from their " +
		"payment card. amount_rupees is the amount the member said. Can be undone (withdraws the card).",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["person", "kind", "amount_rupees", "how"], "properties": {
  "person": {"type": "string", "minLength": 1, "maxLength": 80},
  "kind": {"type": "string", "enum": ["lent", "borrowed", "repaid_to_me", "repaid_by_me"]},
  "amount_rupees": {"type": "integer", "minimum": 1, "maximum": 100000000},
  "how": {"type": "string", "enum": ["cash", "earlier"]},
  "on": {"type": "string", "description": "YYYY-MM-DD; leave out for today"},
  "due_on": {"type": "string", "description": "YYYY-MM-DD when it is to be paid back, if said"},
  "note": {"type": "string", "maxLength": 200}}}`)},
}

func (s *session) runPeople(ctx context.Context, c router.ToolCall) (out any, ok bool, err error) {
	switch c.Name {
	case "people_ledger":
		out, err = s.peopleLedger(ctx, c.Input)
	case "record_gift":
		out, err = s.recordGift(ctx, c.Input)
	case "note_loan":
		out, err = s.noteLoan(ctx, c.Input)
	default:
		return nil, false, nil
	}
	return out, true, err
}

func (s *session) peopleLedger(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Person string `json:"person"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
	}
	var list []people.Person
	err := s.asMember(ctx, func(tx pgx.Tx) (err error) {
		list, err = people.List(ctx, tx, s.hh, s.member, strings.TrimSpace(in.Person))
		return
	})
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, p := range list {
		d := map[string]any{"person": p.Name}
		if p.LentPaise != 0 {
			d["owes_you"] = Rupees(p.LentPaise)
			if p.LentSince != nil {
				d["owes_you_since"] = *p.LentSince
			}
		}
		if p.OwePaise != 0 {
			d["you_owe"] = Rupees(p.OwePaise)
			if p.OweSince != nil {
				d["you_owe_since"] = *p.OweSince
			}
		}
		if p.SplitwisePaise != 0 {
			d["splitwise_balance"] = Rupees(p.SplitwisePaise) + " (positive: they owe you; separate from loans)"
		}
		if p.GaveThemPaise != 0 {
			d["gifts_given_total"] = Rupees(p.GaveThemPaise)
		}
		if p.TheyGavePaise != 0 {
			d["gifts_received_total"] = Rupees(p.TheyGavePaise)
		}
		var evs []map[string]any
		for _, e := range p.Events {
			x := map[string]any{"what": e.Kind, "on": e.On, "how": e.How}
			if e.AmountPaise != nil {
				x["amount"] = Rupees(*e.AmountPaise)
			}
			if e.Item != nil {
				x["item"] = *e.Item
			}
			if e.Occasion != nil {
				x["occasion"] = *e.Occasion
			}
			if e.DueOn != nil {
				x["due_on"] = *e.DueOn
			}
			if e.EntryID != nil {
				x["entry_id"] = *e.EntryID
			}
			if e.Shared {
				x["household"] = true
			}
			if e.Note != nil {
				x["note"] = *e.Note
			}
			evs = append(evs, x)
		}
		d["events"] = evs
		out = append(out, d)
	}
	return map[string]any{"people": out}, nil
}

func (s *session) recordGift(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Person       string `json:"person"`
		Direction    string `json:"direction"`
		AmountRupees int64  `json:"amount_rupees"`
		Item         string `json:"item"`
		Occasion     string `json:"occasion"`
		On           string `json:"on"`
		Household    bool   `json:"household"`
		How          string `json:"how"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		gi := people.GiftInput{Person: in.Person, Direction: in.Direction, AmountPaise: in.AmountRupees * 100, Item: in.Item,
			Occasion: in.Occasion, On: in.On, Household: in.Household, How: in.How}
		if in.How == people.GiftCash {
			// Money lane: a card the member taps; nothing is booked until then.
			id, err := people.GiftConfirmCard(ctx, tx, s.hh, s.member, gi, s.now)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			aid, err := s.logAction(ctx, tx, "record_gift", in, fmt.Sprintf("Asked to record a cash gift %s %s, %s",
				map[string]string{"given": "to", "received": "from"}[in.Direction], in.Person, Rupees(in.AmountRupees*100)),
				map[string]any{"dismiss_inbox": id})
			out = map[string]any{"done": "card posted; it is booked from their cash when the member taps Record it", "card_id": id, "action_id": aid}
			return err
		}
		e, err := people.AddGift(ctx, tx, s.hh, s.member, gi, "agent", s.now)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		what := in.Item
		if in.AmountRupees > 0 {
			what = Rupees(in.AmountRupees * 100)
		}
		summary := fmt.Sprintf("Noted a gift %s %s: %s", map[string]string{"given": "to", "received": "from"}[in.Direction], e.Person, what)
		aid, err := s.logAction(ctx, tx, "record_gift", in, summary, map[string]any{"delete_gift": e.ID})
		out = map[string]any{"done": "noted", "gift_id": e.ID, "action_id": aid}
		return err
	})
	return out, err
}

func (s *session) noteLoan(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Person       string `json:"person"`
		Kind         string `json:"kind"`
		AmountRupees int64  `json:"amount_rupees"`
		How          string `json:"how"`
		On           string `json:"on"`
		DueOn        string `json:"due_on"`
		Note         string `json:"note"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		li := people.LoanInput{Person: in.Person, Kind: in.Kind, AmountPaise: in.AmountRupees * 100, How: in.How, On: in.On,
			DueOn: in.DueOn, Note: in.Note}
		id, err := people.ConfirmCard(ctx, tx, s.hh, s.member, li, s.now)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		aid, err := s.logAction(ctx, tx, "note_loan", in, fmt.Sprintf("Asked to record: %s %s, %s", in.Kind, in.Person,
			Rupees(in.AmountRupees*100)), map[string]any{"dismiss_inbox": id})
		out = map[string]any{"done": "card posted; it is recorded when the member taps Record it", "card_id": id, "action_id": aid}
		return err
	})
	return out, err
}
