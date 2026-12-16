package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/kin"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/features"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/router"
)

// IST is the calendar the household lives in.
var IST = time.FixedZone("IST", 5*3600+1800)

// session is one run's view of the household: one member, their visibility, the tools they get.
type session struct {
	sys, app *pgxpool.Pool
	hh       int64
	member   int64
	runID    int64
	now      time.Time
	cards    bool // post_card is offered (passes, not chat)
	cardsMax int
	posted   int

	loFrom, loTo time.Time // the window txns covers
	txns         []Txn

	toolText strings.Builder // everything the tools returned this run, for checkFigures
}

func (s *session) today() time.Time {
	l := s.now.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, IST)
}

// load returns the member's transactions covering [from, to), reading more only when needed.
func (s *session) load(ctx context.Context, from, to time.Time) ([]Txn, error) {
	if s.txns != nil && !from.Before(s.loFrom) && !to.After(s.loTo) {
		return s.txns, nil
	}
	if s.txns != nil {
		if s.loFrom.Before(from) {
			from = s.loFrom
		}
		if s.loTo.After(to) {
			to = s.loTo
		}
	}
	var out []Txn
	err := db.AsMember(ctx, s.app, s.hh, s.member, func(tx pgx.Tx) (err error) {
		out, err = LoadTxns(ctx, tx, from, to)
		return
	})
	if err != nil {
		return nil, err
	}
	s.txns, s.loFrom, s.loTo = out, from, to
	if out == nil {
		s.txns = []Txn{}
	}
	return s.txns, nil
}

const filterProps = `
  "from":       {"type": "string", "description": "First day, YYYY-MM-DD. Default: 30 days ago."},
  "to":         {"type": "string", "description": "Last day, inclusive, YYYY-MM-DD. Default: today."},
  "text":       {"type": "string", "description": "Words in the payee or description, e.g. swiggy, rent, Priya."},
  "category":   {"type": "string", "description": "Part of a category name, e.g. Food, Groceries, Travel."},
  "account":    {"type": "string", "description": "Part of an account name or its last 4 digits, e.g. HDFC, 4417."},
  "member":     {"type": "string", "description": "Who spent it (a household member's name)."},
  "context":    {"type": "string", "description": "Part of a trip, event or project name."},
  "kind":       {"type": "string", "enum": ["spend", "income", "transfer", "refund", "any"]},
  "min_rupees": {"type": "integer", "minimum": 0, "description": "Only transactions of at least this many rupees."},
  "max_rupees": {"type": "integer", "minimum": 0, "description": "Only transactions of at most this many rupees."}`

func schemaWith(extra string, required ...string) json.RawMessage {
	req, _ := json.Marshal(required)
	if required == nil {
		req = []byte("[]")
	}
	props := filterProps
	if extra != "" {
		props += ",\n" + extra
	}
	return json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ` + string(req) + `, "properties": {` + props + `}}`)
}

var readTools = []router.Tool{
	{Name: "household_overview", Description: "Who is in the household and who you are talking to, today's date, " +
		"the accounts you can see, active and proposed budgets (trips, events, projects) with what is spent, open " +
		"obligations (refunds, card bills, subscriptions, settlements), payments waiting for an answer, cards already " +
		"on the member's screen, and notes members asked you to remember. Call it first.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {}}`)},
	{Name: "find_transactions", Description: "List transactions that match, newest (or largest) first, with entry ids, " +
		"amounts, category, account, who spent it and budgets. Also returns the count and total of every match.",
		Schema: schemaWith(`"sort": {"type": "string", "enum": ["newest", "largest"]},
  "limit": {"type": "integer", "minimum": 1, "maximum": 50}`)},
	{Name: "summarize_spending", Description: "Total of matching transactions (spending by default, refunds taken " +
		"off), count and average per day, optionally grouped by category, merchant, account, member, context, month, " +
		"week, day or kind, largest first, with each group's share.",
		Schema: schemaWith(`"group_by": {"type": "string", "enum": ["category", "merchant", "account", "member", "context", "month", "week", "day", "kind"]},
  "top": {"type": "integer", "minimum": 1, "maximum": 40}`)},
	{Name: "compare_periods", Description: "Compare two periods with the same filter: both totals, the change and " +
		"percent change, and (with group_by) the groups that changed most. from/to are period A, b_from/b_to period B.",
		Schema: schemaWith(`"b_from": {"type": "string", "description": "Period B first day, YYYY-MM-DD."},
  "b_to": {"type": "string", "description": "Period B last day, inclusive."},
  "group_by": {"type": "string", "enum": ["category", "merchant", "account", "member", "context", "month", "kind"]},
  "top": {"type": "integer", "minimum": 1, "maximum": 30}`, "from", "to", "b_from", "b_to")},
	{Name: "find_unusual", Description: "Checks spending since a date against the six months before it: possible " +
		"duplicate charges, amounts far above a payee's usual, monthly charges whose price changed, large first " +
		"payments to new payees, and categories on course to end the month well above usual. Each finding has a key. " +
		"Duplicates, large new payees and charges far above usual are shown to the member as cards on their own: " +
		"card says what became of it (open, answered, dismissed); don't post another card for those.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "since": {"type": "string", "description": "YYYY-MM-DD. Default: 7 days ago."}}}`)},
}

var writeTools = []router.Tool{
	{Name: "tag_context", Description: "Put transactions into a trip, event or project budget (by its name). Only when " +
		"the member asked for it or answered yes. Can be undone from the app.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["context", "entry_ids"], "properties": {
  "context": {"type": "string"},
  "entry_ids": {"type": "array", "minItems": 1, "maxItems": 100, "items": {"type": "integer"}}}}`)},
	{Name: "remember", Description: "Save a short note about the member's money that you should know next time " +
		"(what a payee is, that a charge is expected, a preference). Only what the member told you. Can be undone.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["note"], "properties": {
  "note": {"type": "string", "minLength": 3, "maxLength": 300},
  "entry_ids": {"type": "array", "maxItems": 20, "items": {"type": "integer"}}}}`)},
	expectRefundTool,
	draftTool,
}

var cardTool = router.Tool{Name: "post_card", Description: "Put a card on the member's home screen. kind insight: " +
	"something worth knowing, no answer needed. kind question: you need the member to decide or tell you something; give " +
	"1 to 3 short, distinct tap options, most likely first, only when you are sure what the likely answers are (they can always reply in their own " +
	"words). key must be stable for the same subject (use a finding's key), so the same card is never shown twice. " +
	"Write amounts exactly as the tools gave them. Never post a card to say nothing happened, and never repeat what a card " +
	"the app already shows says (a bill, refund, subscription, statement or shortfall card): those are refused.",
	Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["kind", "key", "title", "body"], "properties": {
  "kind": {"type": "string", "enum": ["insight", "question"]},
  "key": {"type": "string", "minLength": 3, "maxLength": 80},
  "title": {"type": "string", "minLength": 3, "maxLength": 80},
  "body": {"type": "string", "minLength": 3, "maxLength": 400},
  "entry_ids": {"type": "array", "maxItems": 10, "items": {"type": "integer"}},
  "options": {"type": "array", "maxItems": 3, "items": {"type": "string", "minLength": 1, "maxLength": 30}}}}`)}

func (s *session) tools() []router.Tool {
	records := recordTools
	if !features.Tax() {
		records = make([]router.Tool, 0, len(recordTools))
		for _, t := range recordTools {
			if t.Name != "tax_status" {
				records = append(records, t)
			}
		}
	}
	out := append(append(append(append([]router.Tool{}, readTools...), records...), subTools...), append(append(writeTools, updateSubTool), allowTools...)...)
	out = append(out, purchaseTool)
	out = append(out, medicalTools...)
	out = append(out, peopleTools...)
	out = append(out, planTools...)
	out = append(out, spendingTools...)
	out = append(out, categoriesTool)
	out = append(out, notePayeeTool)
	out = append(out, proposeTools...)
	if s.cards {
		out = append(out, cardTool)
	}
	return out
}

// run executes one tool call and returns what the model reads.
func (s *session) run(ctx context.Context, c router.ToolCall) (string, error) {
	out, ok, err := s.runRecord(ctx, c)
	if ok {
		return s.result(out, err)
	}
	if out, ok, err := s.runAllow(ctx, c); ok {
		return s.result(out, err)
	}
	if out, ok, err := s.runPeople(ctx, c); ok {
		return s.result(out, err)
	}
	if out, ok, err := s.runCategories(ctx, c); ok {
		return s.result(out, err)
	}
	if out, ok, err := s.runSpending(ctx, c); ok {
		return s.result(out, err)
	}
	if out, ok, err := s.runPlan(ctx, c); ok {
		return s.result(out, err)
	}
	if out, ok, err := s.runPropose(ctx, c); ok {
		return s.result(out, err)
	}
	switch c.Name {
	case "note_payee":
		out, err = s.notePayee(ctx, c.Input)
	case "household_overview":
		out, err = s.overview(ctx)
	case "find_transactions":
		var in struct {
			Filter
			Sort  string `json:"sort"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			return "", err
		}
		from, to, werr := in.Filter.window(s.today())
		if werr != nil {
			return "", werr
		}
		txns, lerr := s.load(ctx, from, to)
		if lerr != nil {
			return "", lerr
		}
		out = Find(txns, in.Filter, from, to, in.Sort, in.Limit)
	case "summarize_spending":
		var in struct {
			Filter
			GroupBy string `json:"group_by"`
			Top     int    `json:"top"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			return "", err
		}
		from, to, werr := in.Filter.window(s.today())
		if werr != nil {
			return "", werr
		}
		txns, lerr := s.load(ctx, from, to)
		if lerr != nil {
			return "", lerr
		}
		out = Summarize(txns, in.Filter, from, to, in.GroupBy, in.Top)
	case "compare_periods":
		var in struct {
			Filter
			BFrom   string `json:"b_from"`
			BTo     string `json:"b_to"`
			GroupBy string `json:"group_by"`
			Top     int    `json:"top"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			return "", err
		}
		aFrom, aTo, werr := in.Filter.window(s.today())
		if werr != nil {
			return "", werr
		}
		fb := in.Filter
		fb.From, fb.To = in.BFrom, in.BTo
		bFrom, bTo, werr := fb.window(s.today())
		if werr != nil {
			return "", fmt.Errorf("period B: %w", werr)
		}
		lo, hi := aFrom, aTo
		if bFrom.Before(lo) {
			lo = bFrom
		}
		if bTo.After(hi) {
			hi = bTo
		}
		txns, lerr := s.load(ctx, lo, hi)
		if lerr != nil {
			return "", lerr
		}
		out = Compare(txns, in.Filter, aFrom, aTo, bFrom, bTo, in.GroupBy, in.Top)
	case "find_unusual":
		var in struct {
			Since string `json:"since"`
		}
		if err := json.Unmarshal(c.Input, &in); err != nil {
			return "", err
		}
		since := s.today().AddDate(0, 0, -7)
		if in.Since != "" {
			t, perr := time.ParseInLocation("2006-01-02", in.Since, IST)
			if perr != nil {
				return "", fmt.Errorf("since must be YYYY-MM-DD")
			}
			since = t
		}
		txns, lerr := s.load(ctx, since.AddDate(0, -6, 0), s.today().AddDate(0, 0, 1))
		if lerr != nil {
			return "", lerr
		}
		f := Detect(txns, since, s.today())
		if f == nil {
			f = []Finding{}
		}
		if err := s.cardStates(ctx, f); err != nil {
			return "", err
		}
		out = map[string]any{"since": since.Format("2006-01-02"), "findings": f}
	case "tag_context":
		out, err = s.tagContext(ctx, c.Input)
	case "remember":
		out, err = s.remember(ctx, c.Input)
	case "update_subscription":
		return s.result(s.updateSubscriptionCall(ctx, c.Input))
	case "expect_refund":
		out, err = s.expectRefundCall(ctx, c.Input)
	case "draft_email":
		out, err = s.draftCall(ctx, c.Input)
	case "post_card":
		if !s.cards {
			return "", errors.New("cards can't be posted here; answer in words")
		}
		out, err = s.postCard(ctx, c.Input)
	default:
		return "", fmt.Errorf("no tool %q", c.Name)
	}
	return s.result(out, err)
}

// result is what the model reads; it is kept for the grounding check.
func (s *session) result(out any, err error) (string, error) {
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(out)
	s.toolText.Write(b)
	s.toolText.WriteByte('\n')
	return string(b), err
}

// Overview is household_overview's result.
type Overview struct {
	Today       string            `json:"today"`
	You         string            `json:"you"`
	Members     []string          `json:"members"`
	Accounts    []string          `json:"accounts"`
	Budgets     []any             `json:"budgets"`
	Obligations []any             `json:"open_obligations"`
	Waiting     int               `json:"payments_waiting_for_an_answer"`
	Cards       []string          `json:"cards_on_screen"`
	Recent      []string          `json:"agent_cards_last_30_days"`
	Notes       []string          `json:"notes"`
	Spent       map[string]string `json:"spent"`
}

func (s *session) overview(ctx context.Context) (Overview, error) {
	o := Overview{Today: s.today().Format("Mon 2 Jan 2006"), Members: []string{}, Accounts: []string{}, Budgets: []any{},
		Obligations: []any{}, Cards: []string{}, Recent: []string{}, Notes: []string{}, Spent: map[string]string{}}
	err := db.AsMember(ctx, s.app, s.hh, s.member, func(tx pgx.Tx) error {
		// Each member with who they are to the caller ("Nitin (your dad; admin)"), so "dad" in a
		// question means the right person.
		fam, err := kin.Load(ctx, tx, s.hh, s.member)
		if err != nil {
			return err
		}
		if me, ok := fam.Get(s.member); ok {
			o.You = me.Name
		}
		o.Members = append(o.Members, fam.Describe()...)
		rows, err := tx.Query(ctx, `SELECT a.name, r.kind, r.institution, COALESCE(r.last4, ''),
			(SELECT m.display_name FROM member m WHERE m.id = r.legal_owner_member_id)
			FROM account_registry r JOIN account a ON a.id = r.account_id WHERE r.household_id = $1 AND a.closed_on IS NULL
			ORDER BY r.id LIMIT 60`, s.hh)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name, kind, inst, last4, owner string
			if err := rows.Scan(&name, &kind, &inst, &last4, &owner); err != nil {
				rows.Close()
				return err
			}
			line := Short(name) + " (" + kind
			if last4 != "" && !strings.Contains(name, last4) {
				line += " ••" + last4
			}
			o.Accounts = append(o.Accounts, line+", "+owner+"'s)")
		}
		rows.Close()
		for _, st := range []string{"active", "proposed"} {
			cs, err := contexts.List(ctx, tx, s.hh, s.member, st, s.today())
			if err != nil {
				return err
			}
			for _, c := range cs {
				b := map[string]any{"name": c.Name, "kind": c.Kind, "status": c.Status, "spent": Rupees(c.SpentPaise), "summary": c.Summary}
				if c.BudgetPaise != nil {
					b["budget"] = Rupees(*c.BudgetPaise)
				}
				if c.StartsOn != nil {
					b["starts"] = *c.StartsOn
				}
				if c.EndsOn != nil {
					b["ends"] = *c.EndsOn
				}
				o.Budgets = append(o.Budgets, b)
			}
		}
		rows, err = tx.Query(ctx, `SELECT kind, COALESCE(counterparty, ''), expected_paise, to_char(due_by, 'YYYY-MM-DD'), status
			FROM obligation WHERE household_id = $1 AND status IN ('open', 'escalated') ORDER BY due_by NULLS LAST, id LIMIT 30`, s.hh)
		if err != nil {
			return err
		}
		for rows.Next() {
			var kind, who, status string
			var amt *int64
			var due *string
			if err := rows.Scan(&kind, &who, &amt, &due, &status); err != nil {
				rows.Close()
				return err
			}
			ob := map[string]any{"kind": kind, "with": who, "status": status}
			if amt != nil {
				ob["amount"] = Rupees(*amt)
			}
			if due != nil {
				ob["due_by"] = *due
			}
			o.Obligations = append(o.Obligations, ob)
		}
		rows.Close()
		rows, err = tx.Query(ctx, `SELECT kind, title, status, created_at > now() - interval '30 days' FROM inbox_item
			WHERE status = 'open' OR (kind IN ('agent_insight', 'agent_question') AND created_at > now() - interval '30 days')
			ORDER BY created_at DESC LIMIT 60`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var kind, title, status string
			var recent bool
			if err := rows.Scan(&kind, &title, &status, &recent); err != nil {
				rows.Close()
				return err
			}
			if status == "open" {
				o.Cards = append(o.Cards, title)
			}
			if strings.HasPrefix(kind, "agent_") {
				o.Recent = append(o.Recent, title+" ("+status+")")
			}
		}
		rows.Close()
		return rows.Err()
	})
	if err != nil {
		return o, err
	}
	err = db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		props, err := capture.ListProposals(ctx, tx, capture.Caller{HouseholdID: s.hh, MemberID: s.member}, "pending", 100)
		if err != nil {
			return err
		}
		o.Waiting = len(props)
		rows, err := tx.Query(ctx, `SELECT text, to_char(created_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD') FROM agent_note
			WHERE household_id = $1 AND member_id = $2 AND forgotten_at IS NULL ORDER BY id DESC LIMIT 30`, s.hh, s.member)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var text, day string
			if err := rows.Scan(&text, &day); err != nil {
				return err
			}
			o.Notes = append(o.Notes, day+": "+text)
		}
		return rows.Err()
	})
	if err != nil {
		return o, err
	}
	month := time.Date(s.today().Year(), s.today().Month(), 1, 0, 0, 0, 0, IST)
	txns, err := s.load(ctx, month.AddDate(0, -1, 0), s.today().AddDate(0, 0, 1))
	if err != nil {
		return o, err
	}
	o.Spent["this_month_so_far"] = Summarize(txns, Filter{}, month, s.today().AddDate(0, 0, 1), "", 0).Total
	o.Spent["last_month"] = Summarize(txns, Filter{}, month.AddDate(0, -1, 0), month, "", 0).Total
	return o, nil
}

// logAction writes one agent_log row and returns its id.
func (s *session) logAction(ctx context.Context, q db.Q, tool string, args any, summary string, undo any) (int64, error) {
	a, _ := json.Marshal(args)
	u, _ := json.Marshal(undo)
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO agent_log (actor, tool, args, outcome, household_id, member_id, run_id, summary, undo)
		VALUES ('agent', $1, $2, 'ok', $3, $4, $5, $6, $7) RETURNING id`,
		tool, a, s.hh, s.member, nullID(s.runID), summary, u).Scan(&id)
	return id, err
}

func nullID(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

func (s *session) tagContext(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Context  string  `json:"context"`
		EntryIDs []int64 `json:"entry_ids"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		var cs []contexts.Context
		for _, st := range []string{"active", "proposed", "closed"} {
			l, err := contexts.List(ctx, tx, s.hh, s.member, st, s.today())
			if err != nil {
				return err
			}
			cs = append(cs, l...)
		}
		var hit []contexts.Context
		for _, c := range cs {
			if strings.EqualFold(c.Name, in.Context) {
				hit = []contexts.Context{c}
				break
			}
			if has(c.Name, in.Context) {
				hit = append(hit, c)
			}
		}
		if len(hit) != 1 {
			names := make([]string, len(cs))
			for i, c := range cs {
				names[i] = c.Name
			}
			return fmt.Errorf("no single budget matches %q; the budgets are: %s", in.Context, strings.Join(names, ", "))
		}
		c := hit[0]
		// What each entry was tagged to before, so undo puts it back.
		rows, err := tx.Query(ctx, `SELECT entry_id, context_id, set_by FROM txn_context WHERE entry_id = ANY($1)`, in.EntryIDs)
		if err != nil {
			return err
		}
		type prev struct {
			EntryID   int64  `json:"entry_id"`
			ContextID int64  `json:"context_id"`
			SetBy     string `json:"set_by"`
		}
		before, err := pgx.CollectRows(rows, pgx.RowToStructByPos[prev])
		if err != nil {
			return err
		}
		if err := contexts.TagEntries(ctx, tx, s.hh, s.member, c.ID, in.EntryIDs, s.now); err != nil {
			return err
		}
		summary := fmt.Sprintf("Put %d payment(s) into %s", len(in.EntryIDs), c.Name)
		id, err := s.logAction(ctx, tx, "tag_context", in, summary,
			map[string]any{"untag": map[string]any{"context_id": c.ID, "entry_ids": in.EntryIDs, "before": before}})
		out = map[string]any{"done": summary, "action_id": id}
		return err
	})
	return out, err
}

func (s *session) remember(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Note     string  `json:"note"`
		EntryIDs []int64 `json:"entry_ids"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	if in.EntryIDs == nil {
		in.EntryIDs = []int64{}
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO agent_note (household_id, member_id, text, entry_ids) VALUES ($1, $2, $3, $4) RETURNING id`,
			s.hh, s.member, strings.TrimSpace(in.Note), in.EntryIDs).Scan(&id); err != nil {
			return err
		}
		aid, err := s.logAction(ctx, tx, "remember", in, "Noted: "+in.Note, map[string]any{"forget_note": id})
		out = map[string]any{"done": "noted", "action_id": aid}
		return err
	})
	return out, err
}

// CardPayload is what an agent card carries in inbox_item.payload.
type CardPayload struct {
	Body     string   `json:"body"`
	EntryIDs []int64  `json:"entry_ids,omitempty"`
	Options  []string `json:"options,omitempty"`
	Key      string   `json:"key"`
	RunID    int64    `json:"run_id,omitempty"`
}

// Inbox kinds the agent writes.
const (
	KindInsight  = "agent_insight"
	KindQuestion = "agent_question"
)

func (s *session) postCard(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Kind     string   `json:"kind"`
		Key      string   `json:"key"`
		Title    string   `json:"title"`
		Body     string   `json:"body"`
		EntryIDs []int64  `json:"entry_ids"`
		Options  []string `json:"options"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	if s.posted >= s.cardsMax {
		return nil, fmt.Errorf("that's the most cards for one run (%d); finish with what matters most", s.cardsMax)
	}
	if err := checkFigures(in.Title+" "+in.Body, s.toolText.String()); err != nil {
		return nil, err
	}
	if noNewsRe.MatchString(in.Title + " " + in.Body) {
		return nil, fmt.Errorf("not posted: a card that says nothing happened is noise; post nothing instead")
	}
	if dup, err := s.repeatsOpenCard(ctx, in.Title+" "+in.Body); err != nil {
		return nil, err
	} else if dup != "" {
		return nil, fmt.Errorf("not posted: the member already has a card about this (%q)", dup)
	}
	kind := KindInsight
	if in.Kind == "question" {
		kind = KindQuestion
		opts, err := checkOptions(in.Options)
		if err != nil {
			return nil, err
		}
		in.Options = opts
	} else {
		in.Options = nil
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		member := s.member
		var itemID int64
		isNew, err := inbox.Open(ctx, tx, inbox.Item{HouseholdID: s.hh, MemberID: &member, Kind: kind,
			DedupeKey: fmt.Sprintf("agent:%d:%s", s.member, in.Key), Title: in.Title,
			Payload: CardPayload{Body: in.Body, EntryIDs: in.EntryIDs, Options: in.Options, Key: in.Key, RunID: s.runID}})
		if err != nil {
			return err
		}
		if !isNew {
			out = map[string]any{"done": "not posted: a card with this key was already shown"}
			return nil
		}
		if err := tx.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2`,
			s.hh, fmt.Sprintf("agent:%d:%s", s.member, in.Key)).Scan(&itemID); err != nil {
			return err
		}
		s.posted++
		aid, err := s.logAction(ctx, tx, "post_card", in, "Card: "+in.Title, map[string]any{"dismiss_inbox": itemID})
		out = map[string]any{"done": "posted", "card_id": itemID, "action_id": aid}
		return err
	})
	return out, err
}

// MaxOptions caps a question card's one-tap answers: only the likely ones, the reply box covers the rest.
const MaxOptions = 3

// checkOptions keeps a question's options short and distinct, most likely first (as the model
// ordered them); too many goes back to the model.
func checkOptions(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, o := range in {
		o = strings.TrimSpace(o)
		k := strings.ToLower(strings.Trim(o, ".!? "))
		if o == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, o)
	}
	if len(out) > MaxOptions {
		return nil, fmt.Errorf("a question card takes at most %d options, the likely answers, most likely first; the member can always answer in words", MaxOptions)
	}
	return out, nil
}

// noNewsRe: a card that only says nothing happened (prod 2026-12-16: "Nothing new since 15 Dec ...
// No card needed.").
var noNewsRe = regexp.MustCompile(`(?i)\bnothing\s+new\b|\bno\s+new\s+(?:transactions|entries|payments)\b|\bno\s+card\s+needed\b|\bnothing\s+(?:looks\s+)?unusual\b|\bnothing\s+to\s+report\b`)

// cardAmountRe finds the rupee figures a card names.
var cardAmountRe = regexp.MustCompile(`₹\s?[0-9][0-9,]*(?:\.[0-9]{1,2})?`)

// repeatsOpenCard returns the title of an open card of the app's own (not the agent's) for this
// member that names a figure this card names, so the agent never asks again what a bill, refund or
// subscription card already asks (prod 2026-12-16: "Who pays the Airtel mobile bill?" next to the
// found-bill card for the same ₹2,533.46; "Old refunds still not back" over three refund cards).
func (s *session) repeatsOpenCard(ctx context.Context, text string) (string, error) {
	figs := cardAmountRe.FindAllString(text, -1)
	if len(figs) == 0 {
		return "", nil
	}
	norm := make([]string, 0, len(figs))
	for _, f := range figs {
		norm = append(norm, strings.ReplaceAll(strings.ReplaceAll(f, " ", ""), ",", ""))
	}
	var title string
	err := s.sys.QueryRow(ctx, `SELECT title FROM inbox_item WHERE household_id = $1 AND status = 'open'
		AND (member_id = $2 OR member_id IS NULL) AND kind NOT IN ('agent_insight', 'agent_question', 'digest')
		AND replace(replace(title, ' ', ''), ',', '') LIKE ANY (SELECT '%' || f || '%' FROM unnest($3::text[]) f)
		ORDER BY id LIMIT 1`, s.hh, s.member, norm).Scan(&title)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return title, err
}
