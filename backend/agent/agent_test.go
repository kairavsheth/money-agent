package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// script plays the model's side of a tool loop: it calls tools through the loop's Run (as the
// router does), then returns an answer, which goes through the loop's Check like a real one.
type script struct {
	t     *testing.T
	play  func(ctx context.Context, c router.Converse, call func(name, input string) string) string
	seen  []router.Converse
	tools string
}

func (s *script) RunTools(ctx context.Context, c router.Converse) (*router.ConverseResult, error) {
	s.seen = append(s.seen, c)
	s.tools = ""
	calls := 0
	call := func(name, input string) string {
		calls++
		out, err := c.Run(ctx, router.ToolCall{ID: "x", Name: name, Input: json.RawMessage(input)})
		if err != nil {
			return "ERROR: " + err.Error()
		}
		s.tools += out + "\n"
		return out
	}
	out := s.play(ctx, c, call)
	if c.Check != nil {
		if err := c.Check(json.RawMessage(out), s.tools); err != nil {
			return nil, err
		}
	}
	return &router.ConverseResult{Model: "scripted", Output: json.RawMessage(out), Steps: calls + 1, ToolCalls: calls}, nil
}

type env struct {
	t              *testing.T
	ctx            context.Context
	d              *testdb.DB
	hh             int64
	kairav, priya  int64
	kAcc, pAcc     int64 // ledger accounts
	kReg           int64
	dining, travel int64
	now            time.Time
	a              *agent.Agent
	s              *script
}

func key(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i) + seed
	}
	return b
}

func str(s string) *string { return &s }

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, ctx: context.Background(), d: testdb.New(t), now: time.Date(2026, 12, 7, 15, 0, 0, 0, agent.IST)}
	var dad int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		for i, name := range []string{"Kairav", "Priya"} {
			code, err := household.CreateInvite(e.ctx, tx, e.hh, &dad, household.InviteRequest{DisplayName: name})
			if err != nil {
				return err
			}
			dev, err := household.RegisterDevice(e.ctx, tx, code, key(byte(i*50+1)), "phone", nil)
			if err != nil {
				return err
			}
			if i == 0 {
				e.kairav = dev.MemberID
			} else {
				e.priya = dev.MemberID
			}
		}
		if e.dining, err = ledger.EnsureAccount(e.ctx, tx, e.hh, "Expenses:Food:Dining", "expense", nil); err != nil {
			return err
		}
		e.travel, err = ledger.EnsureAccount(e.ctx, tx, e.hh, "Expenses:Travel", "expense", nil)
		return err
	}))
	mk := func(as int64, last4 string) (reg household.Account, acc int64) {
		e.must(db.AsMember(e.ctx, e.d.App, e.hh, as, func(tx pgx.Tx) (err error) {
			reg, err = household.CreateAccount(e.ctx, tx, e.hh, as, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str(last4)})
			return
		}))
		e.must(e.d.Sys.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg.ID).Scan(&acc))
		return
	}
	var kReg household.Account
	kReg, e.kAcc = mk(e.kairav, "2210")
	e.kReg = kReg.ID
	_, e.pAcc = mk(e.priya, "7788")
	e.s = &script{t: t}
	e.a = &agent.Agent{Sys: e.d.Sys, App: e.d.App, Models: e.s, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// spend posts a payment from acc to cat on the day.
func (e *env) spend(acc, cat int64, paise int64, d string, narration string) int64 {
	e.t.Helper()
	on, _ := time.ParseInLocation("2006-01-02", d, agent.IST)
	var id int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: on, Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: -paise}, {AccountID: cat, Paise: paise}}})
		if err != nil || acc != e.kAcc {
			return err
		}
		k := e.kairav
		return attrib.Record(e.ctx, tx, e.hh, id, e.kReg, attrib.Facts{SpentBy: &k, SpentFor: "member", SpentForMember: &k,
			Inferred: map[string]string{}}, nil, true)
	}))
	return id
}

func (e *env) count(q string, args ...any) (n int) {
	e.t.Helper()
	e.must(e.d.Sys.QueryRow(e.ctx, q, args...).Scan(&n))
	return
}

func TestIntegrationAskUsesToolsUnderRLS(t *testing.T) {
	e := setup(t)
	e.spend(e.kAcc, e.dining, 450_00, "2026-12-02", "UPI/SWIGGY/1111")
	sw := e.spend(e.kAcc, e.dining, 650_00, "2026-12-05", "UPI/SWIGGY/2222")
	e.spend(e.kAcc, e.travel, 3200_00, "2026-11-20", "IRCTC")
	e.spend(e.pAcc, e.dining, 9999_00, "2026-12-03", "Priya's private dinner") // Kairav may not see it

	var overview, summary string
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		overview = call("household_overview", `{}`)
		summary = call("summarize_spending", `{"from":"2026-12-01","to":"2026-12-07","category":"food","group_by":"merchant"}`)
		call("find_transactions", `{"from":"2026-12-01","text":"swiggy"}`)
		return `{"answer":"₹1,100 on food so far this month, all Swiggy.","entry_ids":[` + itoa(sw) + `],"follow_ups":["And last month?"]}`
	}
	ans, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "how much on food this month?"})
	if err != nil {
		t.Fatal(err)
	}
	if ans.Answer != "₹1,100 on food so far this month, all Swiggy." || ans.ConversationID == 0 || len(ans.EntryIDs) != 1 {
		t.Fatalf("%+v", ans)
	}
	if strings.Contains(summary, "9,999") || !strings.Contains(summary, `"total":"₹1,100"`) || !strings.Contains(summary, `"key":"swiggy"`) {
		t.Fatalf("summary under RLS: %s", summary)
	}
	if !strings.Contains(overview, `"you":"Kairav"`) || !strings.Contains(overview, "Synthetic-Bank-2210") ||
		strings.Contains(overview, "7788") {
		t.Fatalf("overview: %s", overview)
	}
	if c := e.s.seen[0]; c.Task != "chat" || len(c.History) != 0 {
		t.Fatalf("converse %+v", c)
	}

	// A follow-up carries the conversation; "think harder" uses chat_deep.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		call("compare_periods", `{"from":"2026-11-01","to":"2026-11-30","b_from":"2026-12-01","b_to":"2026-12-07"}`)
		return `{"answer":"November was ₹3,200, December so far ₹1,100.","entry_ids":[],"follow_ups":[]}`
	}
	ans2, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "and compared with last month?", ConversationID: ans.ConversationID, Deep: true})
	if err != nil {
		t.Fatal(err)
	}
	if ans2.ConversationID != ans.ConversationID || e.s.seen[1].Task != "chat_deep" || len(e.s.seen[1].History) != 2 {
		t.Fatalf("follow-up %+v / %+v", ans2, e.s.seen[1])
	}
	// Priya can't continue Kairav's conversation.
	if _, err := e.a.Ask(e.ctx, e.hh, e.priya, agent.AskRequest{Question: "and?", ConversationID: ans.ConversationID}); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("other member's conversation: %v", err)
	}

	// A figure no tool returned is refused.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		call("summarize_spending", `{"from":"2026-12-01"}`)
		return `{"answer":"Roughly ₹1,500.","entry_ids":[],"follow_ups":[]}`
	}
	if _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "total?"}); err == nil || !strings.Contains(err.Error(), "₹1,500") {
		t.Fatalf("invented figure: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM agent_run WHERE kind = 'ask' AND ok`); n != 2 {
		t.Fatalf("ok runs %d", n)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestIntegrationPassPostsCardsOnceAndUndo(t *testing.T) {
	e := setup(t)
	for _, d := range []string{"2026-09-05", "2026-10-05", "2026-11-05"} {
		e.spend(e.kAcc, e.dining, 649_00, d, "NETFLIX.COM")
	}
	nf := e.spend(e.kAcc, e.dining, 799_00, "2026-12-05", "NETFLIX.COM")

	var findings string
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		f := call("find_unusual", `{"since":"2026-12-01"}`)
		if strings.Contains(f, `"findings":[]`) {
			return `{"summary":"Nothing stood out."}` // Priya: none of this is hers
		}
		findings = f
		call("post_card", `{"kind":"question","key":"price:`+itoa(nf)+`","title":"Netflix went up to ₹799","body":"It was ₹649 a month. Did you change plans?","entry_ids":[`+itoa(nf)+`],"options":["Yes, I upgraded","No, check it"]}`)
		dup := call("post_card", `{"kind":"question","key":"price:`+itoa(nf)+`","title":"Netflix went up to ₹799","body":"Again"}`)
		if !strings.Contains(dup, "already shown") {
			e.t.Errorf("same key posted twice: %s", dup)
		}
		bad := call("post_card", `{"kind":"insight","key":"made-up","title":"You saved ₹5,000","body":"Nice"}`)
		if !strings.Contains(bad, "ERROR") {
			e.t.Errorf("card with an invented figure: %s", bad)
		}
		return `{"summary":"Looked at the week; Netflix's price went up, asked about it."}`
	}
	e.now = time.Date(2026, 12, 7, 21, 30, 0, 0, agent.IST)
	res, err := e.a.RunDue(e.ctx, e.hh, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// Kairav and Priya have phones; Dad doesn't. Both are due their daily pass at 21:30.
	if len(res) != 2 || res[0].Kind != agent.PassDaily || res[0].Member != e.kairav || res[0].Cards != 1 {
		t.Fatalf("passes %+v", res)
	}
	if !strings.Contains(findings, "price_change") || !strings.Contains(findings, "₹649 to ₹799") {
		t.Fatalf("findings %s", findings)
	}
	if e.s.seen[0].Task != "agent_daily" {
		t.Fatalf("task %s", e.s.seen[0].Task)
	}
	var cardID int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM inbox_item WHERE kind = 'agent_question' AND member_id = $1 AND status = 'open'`, e.kairav).Scan(&cardID))
	// Not due again until tomorrow evening; nothing new came in.
	if res, err := e.a.RunDue(e.ctx, e.hh, time.Now().Add(time.Minute)); err != nil || len(res) != 0 {
		t.Fatalf("second run %+v %v", res, err)
	}

	acts, err := e.a.Actions(e.ctx, e.hh, e.kairav, 0)
	if err != nil || len(acts) != 1 || acts[0].Tool != "post_card" || !acts[0].Undoable {
		t.Fatalf("actions %+v %v", acts, err)
	}
	if _, err := e.a.Undo(e.ctx, e.hh, e.priya, acts[0].ID); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("Priya undid Kairav's action: %v", err)
	}
	if x, err := e.a.Undo(e.ctx, e.hh, e.kairav, acts[0].ID); err != nil || !x.Undone {
		t.Fatalf("undo %+v %v", x, err)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE id = $1 AND status = 'dismissed'`, cardID); n != 1 {
		t.Fatal("card not dismissed by undo")
	}
}

func TestIntegrationReplyRemembersAndTags(t *testing.T) {
	e := setup(t)
	tr := e.spend(e.kAcc, e.travel, 3200_00, "2026-12-05", "IRCTC")
	var ctxID int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		from, to := time.Date(2026, 12, 4, 0, 0, 0, 0, agent.IST), time.Date(2026, 12, 10, 0, 0, 0, 0, agent.IST)
		ctxID, _, err = contexts.Create(e.ctx, tx, e.hh, contexts.New{Kind: "trip", Name: "Goa trip", CreatedBy: &e.kairav,
			StartsOn: &from, EndsOn: &to, Status: "active", ProposedFrom: "manual", MemberIDs: []int64{e.kairav}})
		return err
	}))
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		call("find_transactions", `{"from":"2026-12-01","text":"irctc"}`)
		call("post_card", `{"kind":"question","key":"irctc","title":"Is the IRCTC ticket for Goa?","body":"₹3,200 on 5 Dec.","entry_ids":[`+itoa(tr)+`],"options":["Yes","No"]}`)
		return `{"summary":"asked"}`
	}
	if _, err := e.a.Pass(e.ctx, e.hh, e.kairav, agent.PassEvents, e.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	var card int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM inbox_item WHERE kind = 'agent_question'`).Scan(&card))

	// The reply: the model tags the payment and keeps a note, then says it's settled.
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		if !strings.Contains(c.Input, "Is the IRCTC ticket for Goa?") || !strings.Contains(c.Input, "Yes, and the return too") {
			e.t.Errorf("reply input: %s", c.Input)
		}
		out := call("tag_context", `{"context":"goa","entry_ids":[`+itoa(tr)+`]}`)
		if strings.Contains(out, "ERROR") {
			e.t.Errorf("tag: %s", out)
		}
		call("remember", `{"note":"IRCTC tickets in December are for the Goa trip"}`)
		return `{"answer":"Added it to Goa trip.","entry_ids":[],"resolved":true}`
	}
	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, card, agent.ReplyRequest{Text: "Yes, and the return too"})
	if err != nil {
		t.Fatal(err)
	}
	if ans.Done == "" || ans.Question != "" {
		t.Fatalf("%+v", ans)
	}
	if n := e.count(`SELECT count(*) FROM txn_context WHERE entry_id = $1 AND context_id = $2`, tr, ctxID); n != 1 {
		t.Fatal("not tagged")
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE id = $1 AND status = 'resolved'`, card); n != 1 {
		t.Fatal("card not resolved")
	}
	// Priya can't answer Kairav's card.
	if _, err := e.a.Reply(e.ctx, e.hh, e.priya, card, agent.ReplyRequest{Option: "No"}); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("Priya replied: %v", err)
	}
	// Undo the tag and the note.
	acts, err := e.a.Actions(e.ctx, e.hh, e.kairav, 0)
	if err != nil || len(acts) != 3 {
		t.Fatalf("%+v %v", acts, err)
	}
	for _, x := range acts {
		if x.Tool == "post_card" {
			continue
		}
		if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, x.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(`SELECT count(*) FROM txn_context WHERE entry_id = $1`, tr); n != 0 {
		t.Fatal("tag not undone")
	}
	if n := e.count(`SELECT count(*) FROM agent_note WHERE forgotten_at IS NULL`); n != 0 {
		t.Fatal("note not forgotten")
	}
}

func TestIntegrationNoModel(t *testing.T) {
	e := setup(t)
	e.a.Models = nil
	if _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "food?"}); !errors.Is(err, agent.ErrNoModel) {
		t.Fatalf("%v", err)
	}
	if res, err := e.a.RunDue(e.ctx, e.hh, time.Now().Add(time.Minute)); err != nil || res != nil {
		t.Fatalf("%v %v", res, err)
	}
}
