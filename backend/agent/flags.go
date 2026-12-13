package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Charge flags: duplicate charges, a large first payment to a payee the records don't know, and a
// charge far above a payee's usual become cards without a model (Detect finds them and works the
// figures out; the wording is fixed here). Each card asks one question with two taps and takes an
// answer in words too. Saying the charge is wrong opens a refund to expect (context lane: an
// obligation, never a ledger entry), which closes when the money comes back.

// Flag is what a flag card carries in its payload ("flag"), so a tap is handled without a model.
type Flag struct {
	Kind         string  `json:"kind"` // a Finding kind, or oblig.KindRefundWatch
	Merchant     string  `json:"merchant,omitempty"`
	ExpectPaise  int64   `json:"expect_paise,omitempty"` // refund to expect when the member says it's wrong
	EntryIDs     []int64 `json:"entry_ids,omitempty"`
	ObligationID int64   `json:"obligation_id,omitempty"` // refund_watch: the refund being watched
	PurchaseID   int64   `json:"purchase_id,omitempty"`   // purchase_*: the purchase (purchases.go)
	ClaimID      int64   `json:"claim_id,omitempty"`      // medical_*: the claim (medical.go)
	ItemID       int64   `json:"item_id,omitempty"`       // emergency_nominee: the emergency item (medical.go)
}

type flagCopy struct {
	title        func(f Finding) string
	body         func(f Finding) string
	wrong, right string // the two options: wrong opens a refund to expect
	why          string // put on the refund's title
}

var flagCopies = map[string]flagCopy{
	"possible_duplicate": {
		title: func(f Finding) string { return fmt.Sprintf("Charged twice by %s?", display(f.merchant)) },
		body: func(f Finding) string {
			return f.Summary + ". If one is a double charge, tap " + `"Charged twice"` + " and I'll watch for the money back."
		},
		wrong: "Charged twice", right: "Both are real", why: "charged twice",
	},
	"unusual_amount": {
		title: func(f Finding) string { return fmt.Sprintf("%s charged more than usual", display(f.merchant)) },
		body: func(f Finding) string {
			return f.Summary + fmt.Sprintf(". If you were overcharged, tap "+`"Overcharged"`+" and I'll watch for the extra %s back.", Rupees(f.expect))
		},
		wrong: "Overcharged", right: "That's right", why: "overcharged",
	},
	"new_merchant_large": {
		title: func(f Finding) string { return fmt.Sprintf("Do you know %s?", display(f.merchant)) },
		body: func(f Finding) string {
			return f.Summary + ". If it isn't yours, tap " + `"Not mine"` + ": call your bank to block the card or UPI and dispute it, and I'll watch for the money back."
		},
		wrong: "Not mine", right: "I know them", why: "not recognised",
	},
}

// display is a payee word as a name: "swiggy" -> "Swiggy".
func display(m string) string {
	if m == "" {
		return "this payee"
	}
	return strings.ToUpper(m[:1]) + m[1:]
}

// FlagResult counts one flag pass.
type FlagResult struct {
	Cards   int `json:"cards"`
	Settled int `json:"refund_cards_settled"`
}

// FlagWindow: a member is checked when entries they can see were recorded this recently (the
// obligations job runs every 15 minutes; a card's key keeps a re-run from showing it twice).
const FlagWindow = 45 * time.Minute

// flagSince: spending dated this many days back counts as new.
const flagSince = 3

// FlagCharges posts flag cards for each member with new entries, and settles refund watch cards
// whose refund has come back (or was closed). /tick runs it after the obligations pass.
func FlagCharges(ctx context.Context, sys, app *pgxpool.Pool, hh int64, now time.Time) (FlagResult, error) {
	var res FlagResult
	tag, err := sys.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
		FROM obligation o WHERE i.household_id = $1 AND i.kind = 'agent_question' AND i.status = 'open'
		  AND i.payload->'flag'->>'kind' = $2 AND o.id = (i.payload->'flag'->>'obligation_id')::bigint
		  AND o.status NOT IN ('open', 'escalated')`, hh, oblig.KindRefundWatch)
	if err != nil {
		return res, err
	}
	res.Settled = int(tag.RowsAffected())
	rows, err := sys.Query(ctx, `SELECT id FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return res, err
	}
	members, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return res, err
	}
	for _, m := range members {
		n, err := flagMember(ctx, sys, app, hh, m, now)
		if err != nil {
			return res, fmt.Errorf("member %d: %w", m, err)
		}
		res.Cards += n
	}
	return res, nil
}

func flagMember(ctx context.Context, sys, app *pgxpool.Pool, hh, member int64, now time.Time) (int, error) {
	s := &session{sys: sys, app: app, hh: hh, member: member, now: now}
	var fresh bool
	if err := db.AsMember(ctx, app, hh, member, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry WHERE created_at > $1)`, now.Add(-FlagWindow)).Scan(&fresh)
	}); err != nil || !fresh {
		return 0, err
	}
	today := s.today()
	txns, err := s.load(ctx, today.AddDate(0, -6, -flagSince), today.AddDate(0, 0, 1))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range Detect(txns, today.AddDate(0, 0, -flagSince), today) {
		c, ok := flagCopies[f.Kind]
		if !ok || f.expect <= 0 {
			continue
		}
		posted, err := postFlag(ctx, sys, hh, member, f, c)
		if err != nil {
			return n, err
		}
		if posted {
			n++
		}
	}
	return n, nil
}

func postFlag(ctx context.Context, sys *pgxpool.Pool, hh, member int64, f Finding, c flagCopy) (bool, error) {
	if f.Kind == "possible_duplicate" {
		// A payment that failed and was paid again is already a refund being watched.
		var watched bool
		if err := sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obligation WHERE household_id = $1 AND kind = 'refund'
			AND expected_paise = $2 AND created_at > now() - interval '10 days')`, hh, f.expect).Scan(&watched); err != nil || watched {
			return false, err
		}
	}
	return inbox.Open(ctx, sys, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: KindQuestion,
		DedupeKey: fmt.Sprintf("agent:%d:%s", member, f.Key), Title: c.title(f),
		Payload: struct {
			CardPayload
			Flag Flag `json:"flag"`
		}{CardPayload{Body: c.body(f), EntryIDs: f.EntryIDs, Options: []string{c.wrong, c.right}, Key: f.Key},
			Flag{Kind: f.Kind, Merchant: f.merchant, ExpectPaise: f.expect, EntryIDs: f.EntryIDs}}})
}

// refundDays: how long a refund the member says is owed may take (a dispute is slower than a reversal).
const refundDays = 15

// answerFlag handles a tapped option on a flag card. ok is false when the option isn't one of the
// card's (the reply then goes to the model like words would).
func (a *Agent) answerFlag(ctx context.Context, hh, member, itemID int64, title string, card flagCard, option string) (Answer, bool, error) {
	f := *card.Flag
	if strings.HasPrefix(f.Kind, "sub_") {
		return a.answerSub(ctx, hh, member, itemID, card, option)
	}
	if strings.HasPrefix(f.Kind, "purchase_") {
		return a.answerPurchase(ctx, hh, member, itemID, card, option)
	}
	if strings.HasPrefix(f.Kind, "medical_") || f.Kind == KindEmergencyNom {
		return a.answerMedical(ctx, hh, member, itemID, card, option)
	}
	s := a.session(hh, member, 0)
	if f.Kind == oblig.KindRefundWatch {
		switch option {
		case oblig.RefundBackOption:
			if err := oblig.Cancel(ctx, a.Sys, hh, f.ObligationID); err != nil {
				return Answer{}, true, err
			}
			done := "Good. I've stopped watching for it."
			return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
		case "OK":
			done := "I'll let you know when it's back, or if it's late."
			return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
		}
		return Answer{}, false, nil
	}
	c, ok := flagCopies[f.Kind]
	if !ok {
		return Answer{}, false, nil
	}
	switch option {
	case c.wrong:
		var done string
		err := db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
			_, due, err := s.expectRefund(ctx, tx, f.Merchant, f.ExpectPaise, c.why, "flag:"+card.Key, f.EntryIDs)
			if err != nil {
				return err
			}
			done = fmt.Sprintf("I'll watch for %s back from %s by %s.", Rupees(f.ExpectPaise), display(f.Merchant), due.Format("2 Jan"))
			w, err := postChargeDraft(ctx, tx, hh, member, f.Merchant, c.why, f.ExpectPaise, f.EntryIDs, "flag:"+card.Key)
			done += w
			return err
		})
		if err != nil {
			return Answer{}, true, err
		}
		return Answer{Answer: done, EntryIDs: f.EntryIDs, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
	case c.right:
		in, _ := json.Marshal(map[string]any{"note": title + ": " + option, "entry_ids": f.EntryIDs})
		if _, err := s.remember(ctx, in); err != nil {
			return Answer{}, true, err
		}
		done := "Noted. Thanks."
		return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
	}
	return Answer{}, false, nil
}

// flagCard is an agent card's payload with its flag, if any.
type flagCard struct {
	CardPayload
	Flag     *Flag       `json:"flag"`
	Proposal *Proposal   `json:"proposal"`
	Thread   []replyTurn `json:"thread"`
}

// expectRefund opens a refund to expect from a payee (logged, and undone by cancelling it). It
// returns the obligation and its due date.
func (s *session) expectRefund(ctx context.Context, q db.Q, merchant string, paise int64, why, key string, entryIDs []int64) (int64, time.Time, error) {
	today := s.today()
	due := today.AddDate(0, 0, refundDays)
	member := s.member
	title := fmt.Sprintf("Refund from %s: %s (%s)", display(merchant), Rupees(paise), why)
	mt := oblig.Matcher{Direction: "credit", CounterpartyWords: oblig.Words(merchant), OpenEnded: true}
	id, isNew, err := oblig.Open(ctx, q, oblig.Obligation{HouseholdID: s.hh, MemberID: &member, Kind: oblig.Refund, Title: title,
		ExpectedPaise: &paise, DueFrom: &today, DueBy: &due, Counterparty: display(merchant), Matcher: mt.Map(),
		OpenedBy: "user", DedupeKey: "refund:" + key})
	if err != nil || !isNew {
		return id, due, err
	}
	_, err = s.logAction(ctx, q, "expect_refund", map[string]any{"merchant": merchant, "why": why, "entry_ids": entryIDs},
		"Watching for "+title, map[string]any{"cancel_obligation": id})
	return id, due, err
}

var expectRefundTool = router.Tool{Name: "expect_refund", Description: "Start watching for money a payee owes back, when the member says a " +
	"charge was wrong: charged_twice (the amount of one charge), overcharged (what is above the payee's usual, worked " +
	"out for you), not_mine (the whole charge; also tell them to call the bank to block and dispute) or " +
	"failed_payment (the whole charge). It closes when the credit arrives and follows up if it's late. Only after the " +
	"member said so. Can be undone.",
	Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["entry_id", "why"], "properties": {
  "entry_id": {"type": "integer"},
  "why": {"type": "string", "enum": ["charged_twice", "overcharged", "not_mine", "failed_payment"]}}}`)}

// expectRefundCall is the model's expect_refund: the amount comes from the records, never the model.
func (s *session) expectRefundCall(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		EntryID int64  `json:"entry_id"`
		Why     string `json:"why"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	today := s.today()
	txns, err := s.load(ctx, today.AddDate(0, -6, -flagSince), today.AddDate(0, 0, 1))
	if err != nil {
		return nil, err
	}
	var t *Txn
	for i := range txns {
		if txns[i].EntryID == in.EntryID && txns[i].Kind == "spend" {
			t = &txns[i]
		}
	}
	if t == nil {
		return nil, fmt.Errorf("%w: no payment %d in the last six months the member can see", ErrInvalid, in.EntryID)
	}
	paise, merchant := t.AmountPaise, Merchant(t.Narration)
	if in.Why == "overcharged" {
		paise = 0
		for _, f := range Detect(txns, t.Date, today) {
			if f.Kind == "unusual_amount" && len(f.EntryIDs) == 1 && f.EntryIDs[0] == t.EntryID {
				paise = f.expect
			}
		}
		if paise == 0 {
			return nil, errors.New("this payment isn't far above the payee's usual; ask the member what they expect back, " +
				"or use charged_twice or not_mine for the whole charge")
		}
	}
	why := strings.ReplaceAll(in.Why, "_", " ")
	var out any
	err = db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		id, due, err := s.expectRefund(ctx, tx, merchant, paise, why, fmt.Sprintf("agent:%d:%s", t.EntryID, in.Why), []int64{t.EntryID})
		out = map[string]any{"done": "watching", "obligation_id": id, "amount": Rupees(paise), "from": display(merchant),
			"due_by": due.Format("2006-01-02")}
		return err
	})
	return out, err
}

// cardStates marks each finding with what became of its card, if it has one.
func (s *session) cardStates(ctx context.Context, fs []Finding) error {
	if len(fs) == 0 {
		return nil
	}
	keys := make([]string, len(fs))
	for i, f := range fs {
		keys[i] = fmt.Sprintf("agent:%d:%s", s.member, f.Key)
	}
	rows, err := s.sys.Query(ctx, `SELECT dedupe_key, status, COALESCE((SELECT t->>'text' FROM jsonb_array_elements(
		  COALESCE(payload->'thread', '[]'::jsonb)) t WHERE t->>'role' = 'user' LIMIT 1), '')
		FROM inbox_item WHERE household_id = $1 AND dedupe_key = ANY($2)`, s.hh, keys)
	if err != nil {
		return err
	}
	defer rows.Close()
	state := map[string]string{}
	for rows.Next() {
		var k, st, said string
		if err := rows.Scan(&k, &st, &said); err != nil {
			return err
		}
		if said != "" {
			st = "answered: " + said
		}
		state[k] = st
	}
	for i := range fs {
		fs[i].Card = state[keys[i]]
	}
	return rows.Err()
}
