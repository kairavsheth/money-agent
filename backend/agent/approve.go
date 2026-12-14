package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Money-lane changes the agent may propose but never make. A propose_* tool checks the change
// against the books now and puts an approval card on the member's Home; nothing moves until the
// member taps its first option. The tap is handled here in Go, without a model, as the member
// (capture.Apply checks they may answer that payment). Each applied change is one agent_log row
// with an undo; a Splitwise write is undone by deleting what was added.

// Proposal is the change an approval card carries (payload.proposal).
type Proposal struct {
	Action string          `json:"action"` // recategorize | split | splitwise_settle_up
	Args   json.RawMessage `json:"args"`
}

// Approval card actions.
const (
	ActRecategorize = "recategorize"
	ActSplit        = "split"
	ActSettleUp     = "splitwise_settle_up"
)

// The taps on an approval card: the first applies, the second leaves things as they are.
var approveOptions = map[string][2]string{
	ActRecategorize: {"Yes, change it", "Leave it"},
	ActSplit:        {"Yes, it was split", "Not split"},
	ActSettleUp:     {"Record in Splitwise", "Not a settle-up"},
}

type recatArgs struct {
	EntryIDs []int64 `json:"entry_ids"`
	Category string  `json:"category"`
}

type splitArgs struct {
	EntryID int64    `json:"entry_id"`
	With    []string `json:"with"`
}

type settleArgs struct {
	FriendID   int64  `json:"splitwise_user_id"`
	Name       string `json:"name"`
	Paise      int64  `json:"paise"`
	YouPaid    bool   `json:"you_paid"`
	Date       string `json:"date"` // YYYY-MM-DD
	ProposalID int64  `json:"proposal_id,omitempty"`
}

var proposeTools = []router.Tool{
	{Name: "propose_recategorize", Description: "Ask the member to approve moving filed payments to another " +
		"category. Puts an approval card on their Home; nothing changes until they tap yes. Use the exact category " +
		"name (e.g. Expenses:Food:Groceries) of one the household has. Payments still waiting on their own card " +
		"are answered there, not here.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["entry_ids", "category", "why"], "properties": {
  "entry_ids": {"type": "array", "minItems": 1, "maxItems": 20, "items": {"type": "integer"}},
  "category": {"type": "string"},
  "why": {"type": "string", "minLength": 3, "maxLength": 200, "description": "One sentence the member reads on the card."}}}`)},
	{Name: "propose_split", Description: "Ask the member to approve marking a filed payment as split with people " +
		"(evenly). Once approved, the app expects a matching Splitwise expense and offers to add it. Approval card " +
		"only; nothing changes until they tap yes.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["entry_id", "with", "why"], "properties": {
  "entry_id": {"type": "integer"},
  "with": {"type": "array", "minItems": 1, "maxItems": 10, "items": {"type": "string", "minLength": 1, "maxLength": 60}},
  "why": {"type": "string", "minLength": 3, "maxLength": 200}}}`)},
	{Name: "propose_splitwise_settle_up", Description: "Ask the member to approve recording a settle-up with one " +
		"of their Splitwise friends in Splitwise (you_paid: the member paid the friend; else the friend paid the " +
		"member). Use the amount and name from a tool result. Approval card only; Splitwise is written only after " +
		"they tap yes, and the member can undo it.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["person", "rupees", "you_paid", "why"], "properties": {
  "person": {"type": "string"},
  "rupees": {"type": "number", "exclusiveMinimum": 0},
  "you_paid": {"type": "boolean"},
  "date": {"type": "string", "description": "YYYY-MM-DD the money moved. Default: today."},
  "why": {"type": "string", "minLength": 3, "maxLength": 200}}}`)},
}

// runPropose handles the propose_* tools.
func (s *session) runPropose(ctx context.Context, c router.ToolCall) (any, bool, error) {
	switch c.Name {
	case "propose_recategorize":
		out, err := s.proposeRecategorize(ctx, c.Input)
		return out, true, err
	case "propose_split":
		out, err := s.proposeSplit(ctx, c.Input)
		return out, true, err
	case "propose_splitwise_settle_up":
		out, err := s.proposeSettleUp(ctx, c.Input)
		return out, true, err
	}
	return nil, false, nil
}

var categoryRe = regexp.MustCompile(`^(Expenses|Income|Assets:Investing)(:[A-Z0-9][A-Za-z0-9-]*)+$`)

// filedPayment is a posted entry's payment card, as the member may answer it.
type filedPayment struct {
	ProposalID int64
	EntryID    int64
	Status     string
	Category   string
	Payee      string
	Paise      int64
	Debit      bool
}

// filed loads the payment behind each entry the member can see; an entry with none (a statement
// line no phone saw) or one still waiting for an answer is an error the model reads.
func (s *session) filed(ctx context.Context, ids []int64) ([]filedPayment, error) {
	var out []filedPayment
	err := db.AsMember(ctx, s.app, s.hh, s.member, func(tx pgx.Tx) error {
		for _, id := range ids {
			var seen bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry WHERE id = $1)`, id).Scan(&seen); err != nil {
				return err
			}
			if !seen {
				return fmt.Errorf("entry %d isn't one you can see", id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		for _, id := range ids {
			var p filedPayment
			err := tx.QueryRow(ctx, `SELECT tp.id, tp.entry_id, tp.status, COALESCE(a.name, ''), COALESCE(tp.counterparty, ''),
				tp.amount_paise, tp.direction = 'debit'
				FROM txn_proposal tp LEFT JOIN account a ON a.id = tp.category_account_id
				WHERE tp.household_id = $1 AND tp.entry_id = $2 AND (tp.member_id = $3
				  OR EXISTS (SELECT 1 FROM nudge n WHERE n.proposal_id = tp.id AND n.member_id = $3))
				ORDER BY tp.id LIMIT 1`, s.hh, id, s.member).
				Scan(&p.ProposalID, &p.EntryID, &p.Status, &p.Category, &p.Payee, &p.Paise, &p.Debit)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("entry %d has no payment card the member can answer (a statement line, or someone else's)", id)
			}
			if err != nil {
				return err
			}
			if p.Status == "pending" || p.Status == "rejected" {
				return fmt.Errorf("entry %d is still waiting on its own card; it's answered there", id)
			}
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

func (s *session) proposeRecategorize(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		recatArgs
		Why string `json:"why"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	in.Category = strings.TrimSpace(in.Category)
	if !categoryRe.MatchString(in.Category) {
		return nil, errors.New("category must look like Expenses:Food:Groceries")
	}
	var known bool
	if err := s.sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE household_id = $1 AND name = $2
		AND (kind IN ('expense', 'income') OR name LIKE 'Assets:Investing:%') AND owner_member_id IS NULL AND closed_on IS NULL)`, s.hh, in.Category).Scan(&known); err != nil {
		return nil, err
	}
	if !known {
		return nil, fmt.Errorf("the household has no category %q; use one it has", in.Category)
	}
	ps, err := s.filed(ctx, dedupe(in.EntryIDs))
	if err != nil {
		return nil, err
	}
	var total int64
	var move []int64
	for _, p := range ps {
		if p.Category == in.Category {
			continue
		}
		if p.Debit && strings.HasPrefix(in.Category, "Income:") {
			return nil, fmt.Errorf("entry %d is money out; it can't be income", p.EntryID)
		}
		total += p.Paise
		move = append(move, p.EntryID)
	}
	if len(move) == 0 {
		return map[string]any{"done": "nothing to ask: they're all in " + in.Category + " already"}, nil
	}
	label := catLabel(in.Category)
	title := fmt.Sprintf("Move %s to %s?", paymentsPhrase(ps, move), label)
	body := fmt.Sprintf("%s %s in all. Nothing changes until you tap “%s”.", strings.TrimSpace(in.Why), Rupees(total),
		approveOptions[ActRecategorize][0])
	return s.postApproval(ctx, "recat:"+in.Category+":"+idsKey(move), title, body, move,
		ActRecategorize, recatArgs{EntryIDs: move, Category: in.Category})
}

func (s *session) proposeSplit(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		splitArgs
		Why string `json:"why"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	ps, err := s.filed(ctx, []int64{in.EntryID})
	if err != nil {
		return nil, err
	}
	p := ps[0]
	if !p.Debit {
		return nil, errors.New("only money the member paid out can be split")
	}
	var names []string
	for _, n := range in.With {
		if n = strings.TrimSpace(n); n != "" && !nameIn(n, names) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("name who it was split with")
	}
	title := fmt.Sprintf("Was %s at %s split with %s?", Rupees(p.Paise), display(p.Payee), joinNames(names))
	body := fmt.Sprintf("%s If yes, I'll mark it split evenly and offer to add it to Splitwise. Nothing changes until you tap “%s”.",
		strings.TrimSpace(in.Why), approveOptions[ActSplit][0])
	return s.postApproval(ctx, fmt.Sprintf("split:%d", p.EntryID), title, body, []int64{p.EntryID},
		ActSplit, splitArgs{EntryID: p.EntryID, With: names})
}

func (s *session) proposeSettleUp(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Person  string  `json:"person"`
		Rupees  float64 `json:"rupees"`
		YouPaid bool    `json:"you_paid"`
		Date    string  `json:"date"`
		Why     string  `json:"why"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	paise := int64(in.Rupees*100 + 0.5)
	if paise <= 0 {
		return nil, errors.New("the amount must be more than zero")
	}
	day := s.today()
	if in.Date != "" {
		t, err := time.ParseInLocation("2006-01-02", in.Date, IST)
		if err != nil {
			return nil, errors.New("date must be YYYY-MM-DD")
		}
		day = t
	}
	if err := checkFigures(Rupees(paise), s.toolText.String()); err != nil {
		return nil, err
	}
	conn, err := splitwise.GetConnection(ctx, s.sys, s.member)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (conn.Status != splitwise.StatusActive || conn.SplitwiseUserID == 0)) {
		return nil, errors.New("the member's Splitwise isn't linked, so nothing can be recorded there")
	}
	if err != nil {
		return nil, err
	}
	fs, err := splitwise.FriendBalances(ctx, s.sys, s.member)
	if err != nil {
		return nil, err
	}
	f, err := splitwise.FindFriend(fs, in.Person)
	if err != nil {
		return nil, err
	}
	a := settleArgs{FriendID: f.UserID, Name: f.Name, Paise: paise, YouPaid: in.YouPaid, Date: day.Format("2006-01-02")}
	title, body := settleCopy(a, f.BalancePaise)
	body = strings.TrimSpace(in.Why) + " " + body
	return s.postApproval(ctx, fmt.Sprintf("settle:%d:%d:%s", f.UserID, paise, a.Date), title, body, nil, ActSettleUp, a)
}

// settleCopy words a settle-up card; balance is what the books say the friend owes the member.
func settleCopy(a settleArgs, balance int64) (string, string) {
	who := firstName(a.Name)
	title := fmt.Sprintf("Record %s from %s to you in Splitwise?", Rupees(a.Paise), who)
	if a.YouPaid {
		title = fmt.Sprintf("Record %s you paid %s in Splitwise?", Rupees(a.Paise), who)
	}
	var where string
	switch {
	case balance < 0:
		where = fmt.Sprintf("Splitwise says you owe %s %s.", who, Rupees(-balance))
	case balance > 0:
		where = fmt.Sprintf("Splitwise says %s owes you %s.", who, Rupees(balance))
	default:
		where = fmt.Sprintf("You and %s are settled up in Splitwise right now.", who)
	}
	return title, where + " I'll add it there as a settle-up only if you tap “" + approveOptions[ActSettleUp][0] + "”; you can undo it."
}

// postApproval puts an approval card on the member's Home and logs that it was asked.
func (s *session) postApproval(ctx context.Context, key, title, body string, entryIDs []int64, action string, args any) (any, error) {
	if s.cards && s.posted >= s.cardsMax {
		return nil, fmt.Errorf("that's the most cards for one run (%d); finish with what matters most", s.cardsMax)
	}
	a, _ := json.Marshal(args)
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		id, isNew, err := openApproval(ctx, tx, s.hh, s.member, key, title, body, entryIDs, Proposal{Action: action, Args: a}, s.runID)
		if err != nil || !isNew {
			out = map[string]any{"done": "not posted: the member was already asked this"}
			return err
		}
		s.posted++
		aid, err := s.logAction(ctx, tx, "propose_"+action, json.RawMessage(a), "Asked: "+title, map[string]any{"dismiss_inbox": id})
		out = map[string]any{"done": "approval card posted on the member's Home; nothing has changed yet", "card_id": id, "action_id": aid}
		return err
	})
	return out, err
}

// approvalCard is an approval card's payload.
type approvalCard struct {
	CardPayload
	Proposal *Proposal `json:"proposal,omitempty"`
}

// openApproval writes the card (an agent_question with two taps); it reports whether it is new.
func openApproval(ctx context.Context, q db.Q, hh, member int64, key, title, body string, entryIDs []int64, p Proposal, runID int64) (int64, bool, error) {
	opts := approveOptions[p.Action]
	dk := fmt.Sprintf("agent:%d:approve:%s", member, key)
	isNew, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: KindQuestion, DedupeKey: dk, Title: title,
		Payload: approvalCard{CardPayload{Body: body, EntryIDs: entryIDs, Options: opts[:], Key: "approve:" + key, RunID: runID}, &p}})
	if err != nil || !isNew {
		return 0, false, err
	}
	var id int64
	err = q.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2`, hh, dk).Scan(&id)
	return id, true, err
}

// answerApproval handles a tap on an approval card. Words go to the model instead.
func (a *Agent) answerApproval(ctx context.Context, hh, member, itemID int64, card flagCard, p Proposal, option string) (Answer, bool, error) {
	opts, ok := approveOptions[p.Action]
	if !ok {
		return Answer{}, false, nil
	}
	switch option {
	case opts[1]:
		done := "OK, I've left it as it is."
		return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
	case opts[0]:
	default:
		return Answer{}, false, nil
	}
	// Claim the card first so a second tap can't apply it twice.
	tag, err := a.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE id = $1 AND status = 'open'`, itemID)
	if err != nil {
		return Answer{}, true, err
	}
	if tag.RowsAffected() == 0 {
		return Answer{Answer: "That's done already.", EntryIDs: []int64{}, Done: "Already done"}, true, nil
	}
	done, err := a.apply(ctx, hh, member, p)
	if err != nil {
		// Nothing was changed: the card stays, with what went wrong.
		if _, rerr := a.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'open', resolved_at = NULL WHERE id = $1`, itemID); rerr != nil {
			return Answer{}, true, rerr
		}
		msg := "I couldn't do that: " + err.Error()
		return Answer{Answer: msg, EntryIDs: []int64{}, Question: msg}, true, nil
	}
	thread := append(card.Thread, replyTurn{"user", option}, replyTurn{"assistant", done})
	_, err = a.Sys.Exec(ctx, `UPDATE inbox_item SET payload = jsonb_set(payload, '{thread}', $2::jsonb) WHERE id = $1`, itemID, mustJSON(thread))
	return Answer{Answer: done, EntryIDs: card.EntryIDs, Done: done}, true, err
}

// apply makes the approved change and logs it with its undo.
func (a *Agent) apply(ctx context.Context, hh, member int64, p Proposal) (string, error) {
	s := a.session(hh, member, 0)
	c := capture.Caller{HouseholdID: hh, MemberID: member}
	switch p.Action {
	case ActRecategorize:
		var in recatArgs
		if err := json.Unmarshal(p.Args, &in); err != nil {
			return "", err
		}
		ps, err := s.filed(ctx, in.EntryIDs)
		if err != nil {
			return "", err
		}
		var done string
		err = db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
			var before []refile
			for _, fp := range ps {
				if fp.Category == in.Category {
					continue
				}
				if _, err := capture.Apply(ctx, tx, c, capture.Answer{ProposalID: fp.ProposalID, Action: "change", Category: in.Category}, s.now); err != nil {
					return err
				}
				before = append(before, refile{fp.ProposalID, fp.Category})
			}
			done = fmt.Sprintf("Moved %d payment(s) to %s.", len(before), catLabel(in.Category))
			_, err := s.logAction(ctx, tx, "recategorize", in, done+" (you approved)", map[string]any{"refile": before})
			return err
		})
		return done, err
	case ActSplit:
		var in splitArgs
		if err := json.Unmarshal(p.Args, &in); err != nil {
			return "", err
		}
		ps, err := s.filed(ctx, []int64{in.EntryID})
		if err != nil {
			return "", err
		}
		var done string
		err = db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
			if _, err := capture.Apply(ctx, tx, c, capture.Answer{ProposalID: ps[0].ProposalID, Action: "confirm", SplitWith: in.With}, s.now); err != nil {
				return err
			}
			done = "Marked split with " + joinNames(in.With) + ". I'll look for it in Splitwise and offer to add it if it isn't there."
			_, err := s.logAction(ctx, tx, "split", in, "Marked split with "+joinNames(in.With)+" (you approved)",
				map[string]any{"unsplit_entry": in.EntryID})
			return err
		})
		return done, err
	case ActSettleUp:
		var in settleArgs
		if err := json.Unmarshal(p.Args, &in); err != nil {
			return "", err
		}
		return a.settleUp(ctx, s, in)
	}
	return "", fmt.Errorf("%w: unknown change %q", ErrInvalid, p.Action)
}

type refile struct {
	ProposalID int64  `json:"proposal_id"`
	Category   string `json:"category"`
}

// settleUp records the settle-up in the member's Splitwise. The write runs outside any transaction.
func (a *Agent) settleUp(ctx context.Context, s *session, in settleArgs) (string, error) {
	if a.Splitwise == nil {
		return "", errors.New("Splitwise isn't set up on this server")
	}
	conn, err := splitwise.GetConnection(ctx, a.Sys, s.member)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (conn.Status != splitwise.StatusActive || conn.SplitwiseUserID == 0)) {
		return "", errors.New("link your Splitwise first")
	}
	if err != nil {
		return "", err
	}
	api, err := a.Splitwise(conn)
	if err != nil {
		return "", err
	}
	cr, ok := api.(splitwise.Creator)
	if !ok {
		return "", splitwise.ErrCantWrite
	}
	day, err := time.ParseInLocation("2006-01-02", in.Date, IST)
	if err != nil {
		return "", err
	}
	su := splitwise.SettleUp{PayerID: in.FriendID, ReceiverID: conn.SplitwiseUserID, Receiver: conn.MemberName, Paise: in.Paise,
		Date: day.Add(12 * time.Hour)}
	if in.YouPaid {
		su = splitwise.SettleUp{PayerID: conn.SplitwiseUserID, ReceiverID: in.FriendID, Receiver: in.Name, Paise: in.Paise, Date: su.Date}
	}
	id, err := cr.CreateExpense(ctx, su.Expense())
	if errors.Is(err, splitwise.ErrRelink) {
		return "", errors.New("Splitwise needs linking again")
	}
	if err != nil {
		return "", fmt.Errorf("Splitwise didn't take it (%v)", err)
	}
	done := fmt.Sprintf("Recorded in Splitwise: %s, you paid %s.", Rupees(in.Paise), firstName(in.Name))
	if !in.YouPaid {
		done = fmt.Sprintf("Recorded in Splitwise: %s, %s paid you.", Rupees(in.Paise), firstName(in.Name))
	}
	_, err = s.logAction(ctx, a.Sys, "splitwise_settle_up", in, done+" (you approved)", map[string]any{"splitwise_delete": id})
	return done, err
}

// undoSplitwise deletes a Splitwise expense the member approved; done reports it was such an undo.
func (a *Agent) undoSplitwise(ctx context.Context, hh, member, actionID int64) (bool, error) {
	var undo []byte
	var undone *time.Time
	err := a.Sys.QueryRow(ctx, `SELECT undo, undone_at FROM agent_log WHERE id = $1 AND household_id = $2 AND member_id = $3`,
		actionID, hh, member).Scan(&undo, &undone)
	if err != nil || undone != nil {
		return false, nil // Undo reports these
	}
	var u struct {
		Delete *int64 `json:"splitwise_delete"`
	}
	if json.Unmarshal(undo, &u) != nil || u.Delete == nil {
		return false, nil
	}
	if a.Splitwise == nil {
		return true, fmt.Errorf("%w: Splitwise isn't set up on this server", ErrInvalid)
	}
	conn, err := splitwise.GetConnection(ctx, a.Sys, member)
	if err != nil {
		return true, fmt.Errorf("%w: link your Splitwise first", ErrInvalid)
	}
	api, err := a.Splitwise(conn)
	if err != nil {
		return true, err
	}
	d, ok := api.(splitwise.Deleter)
	if !ok {
		return true, fmt.Errorf("%w: delete it in Splitwise", ErrInvalid)
	}
	if err := d.DeleteExpense(ctx, *u.Delete); err != nil {
		return true, fmt.Errorf("%w: Splitwise didn't delete it (%v); delete it there", ErrInvalid, err)
	}
	return true, nil
}

// SuggestSettleUps asks, once per payment, to record a settle-up in Splitwise when a member paid
// (or was paid by) a Splitwise friend exactly what Splitwise says is owed, a few days ago, and no
// Splitwise settlement has matched it. Fixed wording, no model; the tap is answerApproval's.
func SuggestSettleUps(ctx context.Context, sys *pgxpool.Pool, hh int64, now time.Time) (int, error) {
	rows, err := sys.Query(ctx, `SELECT member_id FROM splitwise_connection WHERE household_id = $1 AND status = 'active'
		AND splitwise_user_id IS NOT NULL`, hh)
	if err != nil {
		return 0, err
	}
	members, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	today := now.In(IST)
	posted := 0
	for _, m := range members {
		fs, err := splitwise.FriendBalances(ctx, sys, m)
		if err != nil {
			return posted, err
		}
		if len(fs) == 0 {
			continue
		}
		rows, err := sys.Query(ctx, `SELECT tp.id, tp.direction = 'debit', tp.amount_paise, to_char(tp.occurred_on, 'YYYY-MM-DD'), tp.counterparty
			FROM txn_proposal tp
			WHERE tp.household_id = $1 AND tp.member_id = $2 AND tp.counterparty IS NOT NULL AND tp.status <> 'rejected'
			  AND tp.split_with IS NULL AND tp.occurred_on BETWEEN $3 AND $4
			  AND NOT EXISTS (SELECT 1 FROM splitwise_match x WHERE x.bank_entry_id = tp.entry_id)
			ORDER BY tp.occurred_on, tp.id`, hh, m, today.AddDate(0, 0, -21), today.AddDate(0, 0, -2))
		if err != nil {
			return posted, err
		}
		type cand struct {
			id    int64
			debit bool
			paise int64
			day   string
			payee string
		}
		cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
			var c cand
			err := r.Scan(&c.id, &c.debit, &c.paise, &c.day, &c.payee)
			return c, err
		})
		if err != nil {
			return posted, err
		}
		for _, c := range cs {
			f, ok := settleFriend(fs, c.payee, c.paise, c.debit)
			if !ok {
				continue
			}
			args := settleArgs{FriendID: f.UserID, Name: f.Name, Paise: c.paise, YouPaid: c.debit, Date: c.day, ProposalID: c.id}
			a, _ := json.Marshal(args)
			title, body := settleCopy(args, f.BalancePaise)
			day, _ := time.Parse("2006-01-02", c.day)
			lead := fmt.Sprintf("%s got %s from you on %s.", firstName(f.Name), Rupees(c.paise), day.Format("2 Jan"))
			if !c.debit {
				lead = fmt.Sprintf("%s sent you %s on %s.", firstName(f.Name), Rupees(c.paise), day.Format("2 Jan"))
			}
			_, isNew, err := openApproval(ctx, sys, hh, m, fmt.Sprintf("settle:p%d", c.id), title, lead+" "+body, nil,
				Proposal{Action: ActSettleUp, Args: a}, 0)
			if err != nil {
				return posted, err
			}
			if isNew {
				posted++
			}
		}
	}
	return posted, nil
}

// settleFriend is the one friend a payment settles: the payee names them (a word of the payee is
// their first name) and the amount is exactly the balance in the payment's direction.
func settleFriend(fs []splitwise.Owed, payee string, paise int64, debit bool) (splitwise.Owed, bool) {
	words := strings.Fields(strings.ToLower(strings.NewReplacer(".", " ", "@", " ", "_", " ", "-", " ").Replace(payee)))
	var hit []splitwise.Owed
	for _, f := range fs {
		owed := f.BalancePaise == -paise && debit || f.BalancePaise == paise && !debit
		if !owed {
			continue
		}
		fn := strings.ToLower(firstName(f.Name))
		if len(fn) < 3 {
			continue
		}
		for _, w := range words {
			if w == fn {
				hit = append(hit, f)
				break
			}
		}
	}
	if len(hit) != 1 {
		return splitwise.Owed{}, false
	}
	return hit[0], true
}

func firstName(n string) string {
	if f := strings.Fields(n); len(f) > 0 {
		return f[0]
	}
	return n
}

func catLabel(c string) string {
	parts := strings.Split(c, ":")
	return strings.Join(parts[1:], " › ")
}

func paymentsPhrase(ps []filedPayment, ids []int64) string {
	if len(ids) == 1 {
		for _, p := range ps {
			if p.EntryID == ids[0] {
				return fmt.Sprintf("%s at %s", Rupees(p.Paise), display(p.Payee))
			}
		}
	}
	return fmt.Sprintf("%d payments", len(ids))
}

func joinNames(ns []string) string {
	switch len(ns) {
	case 0:
		return ""
	case 1:
		return ns[0]
	}
	return strings.Join(ns[:len(ns)-1], ", ") + " and " + ns[len(ns)-1]
}

func nameIn(n string, ns []string) bool {
	for _, x := range ns {
		if strings.EqualFold(x, n) {
			return true
		}
	}
	return false
}

func dedupe(ids []int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func idsKey(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprint(id)
	}
	k := strings.Join(parts, ",")
	if len(k) > 120 {
		k = k[:120]
	}
	return k
}
