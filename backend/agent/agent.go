package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Runner runs a tool-using model task (router.Router does).
type Runner interface {
	RunTools(ctx context.Context, c router.Converse) (*router.ConverseResult, error)
}

// Agent reasons over one household's records for one member at a time.
type Agent struct {
	Sys *pgxpool.Pool // owner pool: agent tables, cards, logged writes
	App *pgxpool.Pool // member pool: every read runs under row-level security
	// Models runs the loops; nil: Ask has no model, passes don't run.
	Models Runner
	Now    func() time.Time
	Log    *slog.Logger
	// Splitwise opens a member's Splitwise connection; only an approved settle-up (and its undo)
	// writes through it. Nil: settle-ups can be asked about but not recorded.
	Splitwise func(splitwise.Connection) (splitwise.API, error)
}

var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid request")
	ErrNoModel  = errors.New("the agent has no model configured")
)

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Agent) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

func (a *Agent) session(hh, member, runID int64) *session {
	return &session{sys: a.Sys, app: a.App, hh: hh, member: member, runID: runID, now: a.now()}
}

// The shared part of every system prompt. Stable text first, so the provider can cache it.
const basePrompt = `You are the money agent of one Indian household. You work for one member at a time and see only
what they may see. You have tools over the household's records: transactions (SMS, notification, email, statement,
Splitwise and dictation all land in one ledger), budgets of any kind with their burn, dues (refunds, card bills with
the minimum due, settlements, reimbursements, subscriptions, return windows), household bills and who pays them, the
family deadline calendar, account balances, cash handed between members, the member's own investments and capital
gains, where each transaction came from, and notes members asked you to keep. Use the specific tool rather than
guessing from transactions: list_dues, list_bills, list_deadlines, account_balances, cash_floats, domestic_staff, budget_status,
holdings, tax_status, transaction_sources, card_statements (each card's statement, minimum due and reward points).

Rules:
- Every amount, total, count, average or change you state must be copied exactly from a tool result, written the way
  the tool wrote it (₹1,24,000). Never add, subtract, multiply, round or estimate figures yourself: if you need a sum
  or a comparison, call summarize_spending or compare_periods. An answer with a figure no tool returned is rejected.
- Dates: today is in household_overview. "This month" runs from the 1st to today; months and weeks are calendar ones
  (weeks start Monday); "last month" is the whole previous calendar month; the financial year starts on 1 April.
- People: household_overview's members say who each one is to the member you work for ("Nitin (your dad)").
  "Dad", "my wife" or a nickname means that member; tools take the member's name. If a word fits two members, or
  none has that relation yet, ask which one instead of guessing.
- When a question is ambiguous, pick the most likely reading, answer it, and say which reading you used.
- If the records can't answer, say what is missing (for example, an account whose statements aren't in yet).
- Writes: you may only put payments into a budget (tag_context), keep notes (remember), watch for refunds
  (expect_refund) and put an email draft on their screen (draft_email), and only when the member asked for it or said
  yes. You never move money, post or change ledger entries, pay anyone or send anything: emails are opened in the
  member's own mail app and they press send.
- Write for a phone: short plain sentences, no markdown tables, no headings.`

const chatPrompt = basePrompt + `

The member asked you something in the app. Use the tools, then answer in at most 5 short sentences. Put the entry
ids of the transactions your answer rests on in entry_ids (at most 10) so the app can open them. follow_ups: up to 3
short questions the member might ask next, in their voice; empty when nothing obvious follows. view: how the app
should lay out the cited transactions under your answer: "total" (one figure for them all), "by_category" (bars per
category), "list" (just the rows) or "none". Never put a figure in view: the app works every figure out itself.`

const replyPrompt = basePrompt + `

Earlier you put a card on the member's screen. They have now replied to it. Act on the reply: if it tells you
something worth keeping (what a payee is, that a charge is fine or expected), call remember; if they say payments
belong to a budget, call tag_context. Then answer in one or two short sentences. Set resolved to true when the
card's question is settled, false when you need one more answer (then your answer is that question).`

const passPrompt = basePrompt + `

You are running on your own, without the member watching. Look at what changed and decide what, if anything, is
worth the member's attention. Post a card (post_card) only when it helps the member act or understand something they
would want to know: a possible duplicate or wrong charge, a price that went up, a payee or amount that looks off, a
budget running hot, a refund or bill to watch. Ask a question card when you need the member to tell you something.
Never post about something already on their screen or in agent_cards_last_30_days, and never post a card that only
says nothing happened. Posting no card is a good outcome. When done, summary says in one line what you looked at
and what you posted.`

var chatSchema = json.RawMessage(`{"type": "object", "additionalProperties": false,
  "required": ["answer", "entry_ids", "follow_ups"],
  "properties": {
    "answer": {"type": "string", "minLength": 1, "maxLength": 1200},
    "entry_ids": {"type": "array", "maxItems": 10, "items": {"type": "integer"}},
    "follow_ups": {"type": "array", "maxItems": 3, "items": {"type": "string", "maxLength": 80}},
    "view": {"type": "string", "enum": ["total", "by_category", "list", "none"]}}}`)

var replySchema = json.RawMessage(`{"type": "object", "additionalProperties": false,
  "required": ["answer", "entry_ids", "resolved"],
  "properties": {
    "answer": {"type": "string", "minLength": 1, "maxLength": 600},
    "entry_ids": {"type": "array", "maxItems": 10, "items": {"type": "integer"}},
    "resolved": {"type": "boolean"}}}`)

var passSchema = json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["summary"],
  "properties": {"summary": {"type": "string", "minLength": 1, "maxLength": 400}}}`)

// figureRE finds rupee figures: ₹450, ₹ 1,24,000, ₹99.50, -₹2,000.
var figureRE = regexp.MustCompile(`₹\s?[0-9][0-9,]*(\.[0-9]+)?`)

// checkFigures fails when text names a rupee figure that appears nowhere in the sources.
func checkFigures(text string, sources ...string) error {
	src := strings.Join(sources, "\n")
	norm := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, " ", ""), ",", "") }
	nsrc := norm(src)
	for _, f := range figureRE.FindAllString(text, -1) {
		f = strings.TrimRight(f, ".,")
		if !strings.Contains(nsrc, norm(f)) {
			return fmt.Errorf("%s is not in any tool result; get figures from the tools and copy them exactly", f)
		}
	}
	return nil
}

// checkEntries fails when an answer cites an entry id no tool returned.
func checkEntries(ids []int64, toolText string) error {
	for _, id := range ids {
		s := strconv.FormatInt(id, 10)
		if !regexp.MustCompile(`(^|[^0-9])` + s + `([^0-9]|$)`).MatchString(toolText) {
			return fmt.Errorf("entry %d was not in any tool result; cite only entries the tools listed", id)
		}
	}
	return nil
}

// startRun opens an agent_run row.
func (a *Agent) startRun(ctx context.Context, hh, member int64, kind string) (int64, error) {
	var id int64
	err := a.Sys.QueryRow(ctx, `INSERT INTO agent_run (household_id, member_id, kind, started_at) VALUES ($1, $2, $3, $4) RETURNING id`,
		hh, member, kind, a.now()).Scan(&id)
	return id, err
}

func (a *Agent) finishRun(ctx context.Context, id int64, res *router.ConverseResult, cards int, summary string, runErr error) {
	var model, errText *string
	steps, calls := 0, 0
	if res != nil {
		model, steps, calls = &res.Model, res.Steps, res.ToolCalls
	}
	if runErr != nil {
		e := runErr.Error()
		if len(e) > 1000 {
			e = e[:1000]
		}
		errText = &e
	}
	if _, err := a.Sys.Exec(ctx, `UPDATE agent_run SET finished_at = $2, model = $3, ok = $4, error = $5, steps = $6,
		tool_calls = $7, cards = $8, summary = NULLIF($9, '') WHERE id = $1`,
		id, a.now(), model, runErr == nil, errText, steps, calls, cards, summary); err != nil {
		a.log().Warn("agent: finish run", "run", id, "err", err)
	}
}

// AskRequest is POST /ask.
type AskRequest struct {
	Question       string `json:"question"`
	ConversationID int64  `json:"conversation_id,omitempty"`
	// Deep: "think harder" (chat_deep, Sonnet).
	Deep bool `json:"deep,omitempty"`
}

// Answer is what Ask and a card reply return.
type Answer struct {
	ConversationID int64    `json:"conversation_id,omitempty"`
	Answer         string   `json:"answer"`
	EntryIDs       []int64  `json:"entry_ids"`
	FollowUps      []string `json:"follow_ups,omitempty"`
	// View: how the model asked for the cited rows to be laid out (total | by_category | list |
	// none). Only a label: the blocks under the answer are worked out in code (home.AskBlocks).
	View  string `json:"view,omitempty"`
	Model string `json:"model,omitempty"`
	// Card replies, in the phone's card contract: Done hides the card; Question keeps it open with
	// a new question.
	Done     string `json:"done,omitempty"`
	Question string `json:"question,omitempty"`
}

const historyTurns = 12

// Ask answers a member's question with the tools. A conversation_id continues an earlier one.
func (a *Agent) Ask(ctx context.Context, hh, member int64, req AskRequest) (Answer, error) {
	q := strings.TrimSpace(req.Question)
	if q == "" || len(q) > 1000 {
		return Answer{}, fmt.Errorf("%w: question must be 1 to 1000 characters", ErrInvalid)
	}
	if a.Models == nil {
		return Answer{}, ErrNoModel
	}
	var history []router.Message
	var histText strings.Builder
	if req.ConversationID != 0 {
		rows, err := a.Sys.Query(ctx, `SELECT role, text FROM (SELECT id, role, text FROM agent_turn
			WHERE conversation_id = $1 AND member_id = $2 AND household_id = $3 ORDER BY id DESC LIMIT $4) t ORDER BY id`,
			req.ConversationID, member, hh, historyTurns)
		if err != nil {
			return Answer{}, err
		}
		for rows.Next() {
			var m router.Message
			if err := rows.Scan(&m.Role, &m.Text); err != nil {
				rows.Close()
				return Answer{}, err
			}
			history = append(history, m)
			histText.WriteString(m.Text + "\n")
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Answer{}, err
		}
		if len(history) == 0 {
			return Answer{}, fmt.Errorf("%w: conversation", ErrNotFound)
		}
	}
	runID, err := a.startRun(ctx, hh, member, "ask")
	if err != nil {
		return Answer{}, err
	}
	s := a.session(hh, member, runID)
	task := "chat"
	if req.Deep {
		task = "chat_deep"
	}
	var out struct {
		Answer    string   `json:"answer"`
		EntryIDs  []int64  `json:"entry_ids"`
		FollowUps []string `json:"follow_ups"`
		View      string   `json:"view"`
	}
	res, err := a.Models.RunTools(ctx, router.Converse{HouseholdID: hh, Task: task, Subject: fmt.Sprintf("agent_run:%d", runID),
		System: chatPrompt, History: history, Input: q, Tools: s.tools(), Run: s.run, Schema: chatSchema, MaxSteps: 10,
		Check: func(o json.RawMessage, toolText string) error {
			if err := json.Unmarshal(o, &out); err != nil {
				return err
			}
			if err := checkFigures(out.Answer, toolText, q, histText.String()); err != nil {
				return err
			}
			return checkEntries(out.EntryIDs, toolText)
		}})
	a.finishRun(ctx, runID, res, 0, "", err)
	if err != nil {
		return Answer{}, err
	}
	if err := json.Unmarshal(res.Output, &out); err != nil {
		return Answer{}, err
	}
	if out.EntryIDs == nil {
		out.EntryIDs = []int64{}
	}
	conv := req.ConversationID
	err = db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
		var qid int64
		if err := tx.QueryRow(ctx, `INSERT INTO agent_turn (household_id, member_id, conversation_id, role, text, run_id)
			VALUES ($1, $2, $3, 'user', $4, $5) RETURNING id`, hh, member, conv, q, runID).Scan(&qid); err != nil {
			return err
		}
		if conv == 0 {
			conv = qid
			if _, err := tx.Exec(ctx, `UPDATE agent_turn SET conversation_id = id WHERE id = $1`, qid); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO agent_turn (household_id, member_id, conversation_id, role, text, entry_ids, run_id)
			VALUES ($1, $2, $3, 'assistant', $4, $5, $6)`, hh, member, conv, out.Answer, out.EntryIDs, runID)
		return err
	})
	if err != nil {
		return Answer{}, err
	}
	return Answer{ConversationID: conv, Answer: out.Answer, EntryIDs: out.EntryIDs, FollowUps: out.FollowUps, View: out.View, Model: res.Model}, nil
}

// ReplyRequest is a member's answer to an agent card: a tapped option or their own words.
type ReplyRequest struct {
	Option string `json:"option,omitempty"`
	Text   string `json:"text,omitempty"`
}

type replyTurn struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Reply takes a member's answer to one of the agent's cards. Without a model the answer is kept
// as a note and the card closes.
func (a *Agent) Reply(ctx context.Context, hh, member, itemID int64, req ReplyRequest) (Answer, error) {
	said := strings.TrimSpace(req.Text)
	if said == "" {
		said = strings.TrimSpace(req.Option)
	}
	if said == "" || len(said) > 1000 {
		return Answer{}, fmt.Errorf("%w: send an option or text (at most 1000 characters)", ErrInvalid)
	}
	var kind, title, status string
	var payload []byte
	err := db.AsMember(ctx, a.App, hh, member, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT kind, title, status, payload FROM inbox_item WHERE id = $1 AND member_id = $2`,
			itemID, member).Scan(&kind, &title, &status, &payload)
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && kind != KindInsight && kind != KindQuestion) {
		return Answer{}, ErrNotFound
	}
	if err != nil {
		return Answer{}, err
	}
	var card flagCard
	_ = json.Unmarshal(payload, &card)
	if status != "open" {
		return Answer{Answer: "That card is already closed.", EntryIDs: []int64{}, Done: "Already done"}, nil
	}
	if card.Proposal != nil && strings.TrimSpace(req.Text) == "" {
		// A tap on an approval card applies (or declines) the change in Go, without a model.
		if ans, ok, err := a.answerApproval(ctx, hh, member, itemID, card, *card.Proposal, said); ok || err != nil {
			return ans, err
		}
	}
	if card.Flag != nil && (strings.TrimSpace(req.Text) == "" || card.Flag.Kind == KindEmergencyNom) {
		// A tap on a flag card is handled here, without a model; words go to the model below (on a
		// nominee card, words are the nominee).
		if ans, ok, err := a.answerFlag(ctx, hh, member, itemID, title, card, said); ok || err != nil {
			return ans, err
		}
	}
	if a.Models == nil {
		s := a.session(hh, member, 0)
		note := title + ": " + said
		if len(note) > 300 {
			note = note[:300]
		}
		in, _ := json.Marshal(map[string]any{"note": note, "entry_ids": card.EntryIDs})
		if _, err := s.remember(ctx, in); err != nil {
			return Answer{}, err
		}
		if err := a.closeCard(ctx, itemID, card.Thread, said, "Noted"); err != nil {
			return Answer{}, err
		}
		return Answer{Answer: "Noted. Thanks.", EntryIDs: []int64{}, Done: "Noted"}, nil
	}
	runID, err := a.startRun(ctx, hh, member, "card_reply")
	if err != nil {
		return Answer{}, err
	}
	s := a.session(hh, member, runID)
	var b strings.Builder
	fmt.Fprintf(&b, "Your card said:\n%s\n%s\n", title, card.Body)
	if len(card.EntryIDs) > 0 {
		fmt.Fprintf(&b, "It was about entries %v.\n", card.EntryIDs)
	}
	for _, t := range card.Thread {
		fmt.Fprintf(&b, "%s: %s\n", map[string]string{"user": "Member", "assistant": "You"}[t.Role], t.Text)
	}
	fmt.Fprintf(&b, "The member replied: %s", said)
	input := b.String()
	var out struct {
		Answer   string  `json:"answer"`
		EntryIDs []int64 `json:"entry_ids"`
		Resolved bool    `json:"resolved"`
	}
	res, err := a.Models.RunTools(ctx, router.Converse{HouseholdID: hh, Task: "chat", Subject: fmt.Sprintf("agent_run:%d", runID),
		System: replyPrompt, Input: input, Tools: s.tools(), Run: s.run, Schema: replySchema, MaxSteps: 8,
		Check: func(o json.RawMessage, toolText string) error {
			if err := json.Unmarshal(o, &out); err != nil {
				return err
			}
			if err := checkFigures(out.Answer, toolText, input); err != nil {
				return err
			}
			return checkEntries(out.EntryIDs, toolText+" "+input)
		}})
	a.finishRun(ctx, runID, res, 0, "", err)
	if err != nil {
		return Answer{}, err
	}
	if err := json.Unmarshal(res.Output, &out); err != nil {
		return Answer{}, err
	}
	if out.EntryIDs == nil {
		out.EntryIDs = []int64{}
	}
	ans := Answer{Answer: out.Answer, EntryIDs: out.EntryIDs, Model: res.Model}
	thread := append(card.Thread, replyTurn{"user", said}, replyTurn{"assistant", out.Answer})
	if out.Resolved || len(thread) >= 8 {
		ans.Done = out.Answer
		err = a.closeCard(ctx, itemID, card.Thread, said, out.Answer)
	} else {
		ans.Question = out.Answer
		_, err = a.Sys.Exec(ctx, `UPDATE inbox_item SET payload = jsonb_set(payload, '{thread}', $2::jsonb) WHERE id = $1`,
			itemID, mustJSON(thread))
	}
	return ans, err
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (a *Agent) closeCard(ctx context.Context, itemID int64, thread []replyTurn, said, answer string) error {
	thread = append(thread, replyTurn{"user", said}, replyTurn{"assistant", answer})
	_, err := a.Sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now(),
		payload = jsonb_set(payload, '{thread}', $2::jsonb) WHERE id = $1 AND status = 'open'`, itemID, mustJSON(thread))
	return err
}
