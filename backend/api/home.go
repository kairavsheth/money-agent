package api

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/kin"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/cards"
	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/features"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/settle"
	"github.com/kairavsheth/money-agent/backend/sources"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/system1"
	"github.com/kairavsheth/money-agent/backend/taxview"
)

func (s *Server) homeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /home", s.homeFeed)
	mux.HandleFunc("GET /timeline", s.member(s.timeline))
	mux.HandleFunc("POST /inbox/{id}/dismiss", s.member(s.dismissInbox))
	mux.HandleFunc("POST /cards/events", s.member(s.cardEvents))
	mux.HandleFunc("GET /proposals/{id}/card", s.system(s.proposalCard))
	mux.HandleFunc("POST /proposals/{id}/say", s.system(s.sayToCard))
	mux.HandleFunc("POST /proposals/{id}/reply", s.system(s.replyToCard))
	mux.HandleFunc("POST /accounts/{id}/reply", s.system(s.replyToAccount))
}

// homeFeed: the phone's one screen. Proposals and household balances are read on the system pool
// filtered to the caller (as GET /proposals and GET /settle/balances do); everything else runs as
// the member under row-level security.
func (s *Server) homeFeed(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	out, err := s.buildHome(ctx, c, true)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// buildHome builds the member's Home: its cards ranked (by System 1's stored order below the pinned
// safety band when useS1, else by the rules alone) and, with glance, the figures on top.
func (s *Server) buildHome(ctx context.Context, c auth.Caller, useS1 bool) (home.Home, error) {
	now := s.now()
	var props []capture.Proposal
	var members []home.Member
	var transfers settle.Report
	var net int64
	var hist map[int64][]home.Past
	var prior map[string][]home.ForCount
	var hints map[int64]people.Hint
	var splits map[string][]home.Past
	var s1 map[int64]home.S1Payment
	var s1Trust map[string]bool
	var order cards.S1Order
	err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		cc := capture.Caller{HouseholdID: c.HouseholdID, MemberID: c.MemberID, DeviceID: c.DeviceID}
		var err error
		if props, err = capture.ListProposals(ctx, tx, cc, "pending", 200); err != nil {
			return err
		}
		// Filed payments another member asked this one about.
		shared, err := capture.ListShared(ctx, tx, cc, 50)
		if err != nil {
			return err
		}
		props = append(props, shared...)
		if members, err = householdMembers(ctx, tx, c.HouseholdID, c.MemberID); err != nil {
			return err
		}
		ids := make([]int64, len(props))
		for i, p := range props {
			ids[i] = p.ID
		}
		if hist, err = historyPerPayee(ctx, tx, c.HouseholdID, c.MemberID, ids, now); err != nil {
			return err
		}
		if prior, err = forPrior(ctx, tx, c.HouseholdID, c.MemberID, now); err != nil {
			return err
		}
		if hints, err = people.Hints(ctx, tx, c.HouseholdID, c.MemberID, ids); err != nil {
			return err
		}
		if splits, err = splitPrior(ctx, tx, c.HouseholdID, c.MemberID, now); err != nil {
			return err
		}
		// System 1's stored decisions and order (worked out ahead of time; nothing here calls a model).
		if s1, err = system1.LoadPayments(ctx, tx, c.HouseholdID, ids); err != nil {
			return err
		}
		if s1Trust, err = system1.LoadTrust(ctx, tx, c.HouseholdID); err != nil {
			return err
		}
		if useS1 {
			if order, _, err = system1.LoadOrder(ctx, tx, c.MemberID); err != nil {
				return err
			}
		}
		rep, err := settle.Compute(ctx, tx, c.HouseholdID)
		if err != nil {
			return err
		}
		transfers = rep.For(c.MemberID, false)
		for _, b := range rep.For(c.MemberID, false).Balances {
			if b.Creditor == c.MemberID {
				net += b.AmountPaise
			}
			if b.Debtor == c.MemberID {
				net -= b.AmountPaise
			}
		}
		return nil
	})
	if err != nil {
		return home.Home{}, err
	}
	var out home.Home
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		items, err := openInbox(ctx, tx)
		if err != nil {
			return err
		}
		env := home.Env{Members: members, Me: c.MemberID, History: hist, ForPrior: prior, SplitPrior: splits, People: hints, S1: s1, S1Trust: s1Trust}
		if env.NoGroup, err = splitGroups(ctx, tx); err != nil {
			return err
		}
		running, err := contexts.List(ctx, tx, c.HouseholdID, c.MemberID, "active", contexts.Today(now))
		if err != nil {
			return err
		}
		env.Plans = plansFrom(running)
		for _, x := range running {
			env.Contexts = append(env.Contexts, home.Option{Key: strconv.FormatInt(x.ID, 10), Label: x.Name})
		}
		if env.Categories, err = usedCategories(ctx, tx, c.HouseholdID); err != nil {
			return err
		}
		if env.Splitwise, err = splitwise.Contacts(ctx, tx, c.MemberID); err != nil {
			return err
		}
		if !features.Tax() {
			kept := items[:0]
			for _, it := range items {
				if !features.TaxCardKinds[it.Kind] {
					kept = append(kept, it)
				}
			}
			items = kept
		}
		out.Cards = home.CardsFor(props, items, env)
		// "Who is Nitin to you?" until the member has placed everyone (so "dad" means someone).
		fam, err := kin.Load(ctx, tx, c.HouseholdID, c.MemberID)
		if err != nil {
			return err
		}
		out.Cards = append(out.Cards, relationCards(fam, now)...)
		out.Cards = append(out.Cards, transferCards(transfers, members, c.MemberID, now)...)
		if out.Cards, err = cards.Visible(ctx, tx, out.Cards, now); err != nil {
			return err
		}
		if c.IsAdmin && features.Tax() {
			y, m, d := now.In(dictation.IST).Date()
			n, blocking, err := taxview.Pending(ctx, s.Sys, time.Date(y, m, d, 0, 0, 0, 0, time.UTC))
			if err != nil {
				return err
			}
			if blocking {
				out.Cards = append(out.Cards, home.TaxRulesCard(n, now))
			}
		}
		// Order by the ranker's fixed rules and what the member did with cards over the last 60 days,
		// then (below the pinned safety band) by System 1's stored scores.
		st, err := cards.LoadStats(ctx, tx, s.Sys, c.HouseholdID, now.AddDate(0, 0, -60))
		if err != nil {
			return err
		}
		out.Cards = cards.ApplyS1(cards.Rank(out.Cards, st, now), order)

		from, to, _ := dictation.Window("month", now)
		spent, n, err := dictation.Spent(ctx, tx, from, to)
		if err != nil {
			return err
		}
		note := strconv.Itoa(n) + " payments"
		if n == 1 {
			note = "1 payment"
		}
		out.Glance = append(out.Glance, home.Glance{Key: "month", Label: now.In(dictation.IST).Format("January") + " spent", ValuePaise: spent, Note: note})

		active, err := contexts.List(ctx, tx, c.HouseholdID, c.MemberID, "active", contexts.Today(now))
		if err != nil {
			return err
		}
		if g, ok := contextGlance(active); ok {
			out.Glance = append(out.Glance, g)
		}

		var sw int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0)::bigint
			FROM splitwise_person sp JOIN posting p ON p.account_id = sp.account_id WHERE sp.member_id = $1`, c.MemberID).Scan(&sw); err != nil {
			return err
		}
		total := net + sw
		pn := "all square"
		switch {
		case total > 0:
			pn = "owed to you, net"
		case total < 0:
			pn = "you owe, net"
		}
		out.Glance = append(out.Glance, home.Glance{Key: "people", Label: "With people", ValuePaise: total, Note: pn})
		return nil
	})
	if err != nil {
		return home.Home{}, err
	}
	if err := addCardBadges(ctx, s, c.HouseholdID, out.Cards); err != nil {
		return home.Home{}, err
	}
	return out, nil
}

// addCardBadges puts the source icons and place on each payment card (read for the household:
// the cards are already the member's).
func addCardBadges(ctx context.Context, s *Server, hh int64, cards []home.Card) error {
	var ids []int64
	for _, c := range cards {
		if c.Txn != nil {
			ids = append(ids, c.Txn.ProposalID)
		}
	}
	badges, err := sources.ForProposals(ctx, s.Sys, hh, ids)
	if err != nil {
		return err
	}
	for _, c := range cards {
		if c.Txn != nil {
			b := badges[c.Txn.ProposalID]
			c.Txn.Sources, c.Txn.Place = b.Sources, b.Place
			if c.Txn.Sources == nil {
				c.Txn.Sources = []string{}
			}
		}
	}
	return nil
}

// contextGlance picks the budget to show: a running context with a budget first, the one that
// started last.
func contextGlance(list []contexts.Context) (home.Glance, bool) {
	sort.SliceStable(list, func(i, j int) bool {
		bi, bj := list[i].BudgetPaise != nil, list[j].BudgetPaise != nil
		if bi != bj {
			return bi
		}
		si, sj := "", ""
		if list[i].StartsOn != nil {
			si = *list[i].StartsOn
		}
		if list[j].StartsOn != nil {
			sj = *list[j].StartsOn
		}
		return si > sj
	})
	if len(list) == 0 {
		return home.Glance{}, false
	}
	c := list[0]
	id := c.ID
	return home.Glance{Key: "context", Label: c.Name, ValuePaise: c.SpentPaise, BudgetPaise: c.BudgetPaise, ContextID: &id, Note: c.Summary}, true
}

// householdMembers lists the caller's household, the caller first.
func householdMembers(ctx context.Context, tx pgx.Tx, hh, me int64) ([]home.Member, error) {
	// The caller first; each with what the caller calls them ("Dad") for chips and buttons.
	fam, err := kin.Load(ctx, tx, hh, me)
	if err != nil {
		return nil, err
	}
	out := make([]home.Member, 0, len(fam.Members))
	for _, m := range fam.Members {
		hm := home.Member{ID: m.ID, Name: m.Name}
		if l := m.Label(); l != m.Name && m.SetBy != "derived" {
			hm.Label = l
		}
		out = append(out, hm)
	}
	return out, nil
}

func openInbox(ctx context.Context, tx pgx.Tx) ([]home.InboxItem, error) {
	// Statement cards also say when their mail came and to which address (sent_to: the alias).
	rows, err := tx.Query(ctx, `SELECT i.id, i.kind, i.title,
		  CASE WHEN m.raw_event_id IS NULL THEN i.payload ELSE i.payload || jsonb_strip_nulls(jsonb_build_object(
		    'mail_sent_at', to_char(m.sent_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
		    'mail_to', m.sent_to, 'mailbox', g.address)) END,
		  i.created_at
		FROM inbox_item i
		LEFT JOIN email_attachment a ON i.kind LIKE 'statement\_%' AND i.payload->>'attachment_id' ~ '^[0-9]+$'
		  AND a.id = (i.payload->>'attachment_id')::bigint
		LEFT JOIN email_message m ON m.raw_event_id = a.raw_event_id
		LEFT JOIN gmail_connection g ON g.id = m.gmail_connection_id
		WHERE i.status = 'open' ORDER BY i.created_at DESC, i.id DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (home.InboxItem, error) {
		var it home.InboxItem
		var payload []byte
		err := r.Scan(&it.ID, &it.Kind, &it.Title, &payload, &it.CreatedAt)
		it.Payload = json.RawMessage(payload)
		return it, err
	})
}

// timeline: History and search, one page at a time. ?q= words, ?context_id=, ?kind= (spend |
// income | transfer | split), ?cursor= (the last page's next_cursor), ?limit= (default 100, at
// most 400). Filters and each day's spending ("days": date -> the member's share) are worked out on
// the server over every row, never over the rows the phone has loaded.
func (s *Server) timeline(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	q := r.URL.Query()
	hq := home.Query{BeforeDate: contexts.Today(s.now()).AddDate(0, 0, 1)}
	if v := q.Get("cursor"); v != "" {
		d, id, ok := home.ParseCursor(v)
		if !ok {
			return 0, nil, bad("cursor must be YYYY-MM-DD.id")
		}
		hq.BeforeDate, hq.BeforeID = d, id
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > home.MaxRows {
			return 0, nil, bad("limit must be 1 to 400")
		}
		hq.Limit = n
	}
	if v := q.Get("context_id"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return 0, nil, bad("context_id must be a positive number")
		}
		hq.ContextID = n
	}
	switch k := q.Get("kind"); k {
	case "", "spend", "income", "transfer", "split":
		hq.Kind = k
	default:
		return 0, nil, bad("kind must be spend, income, transfer or split")
	}
	hq.Words = strings.TrimSpace(q.Get("q"))
	if len(hq.Words) > 100 {
		return 0, nil, bad("q is too long")
	}
	// family=1: everyone's payments, not only the member's (shares and day totals stay theirs).
	if q.Get("family") == "1" {
		if err := db.OpenFamily(ctx, tx); err != nil {
			return 0, nil, err
		}
	}
	page, err := home.History(ctx, tx, hq)
	if err != nil {
		return 0, nil, err
	}
	// The rows are the member's to see; their sources are read for the household.
	if err := s.badgeRows(ctx, c.HouseholdID, page.Rows); err != nil {
		return 0, nil, err
	}
	return 200, page, nil
}

// dismissInbox: "Got it" on a card. Only an item the member can see (row-level security) changes.
func (s *Server) dismissInbox(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM inbox_item WHERE id = $1`, id).Scan(&status)
	if err == pgx.ErrNoRows {
		return 0, nil, apiErr{404, "not found"}
	}
	if err != nil {
		return 0, nil, err
	}
	if status == "open" {
		if _, err := tx.Exec(ctx, `UPDATE inbox_item SET status = 'dismissed', resolved_at = now() WHERE id = $1`, id); err != nil {
			return 0, nil, err
		}
		status = "dismissed"
	}
	return 200, map[string]any{"id": id, "status": status}, nil
}

// usedCategories: the categories the member's household filed most in the last 90 days.
func usedCategories(ctx context.Context, tx pgx.Tx, hh int64) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT a.name FROM posting p JOIN account a ON a.id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE a.household_id = $1 AND a.kind IN ('expense','income') AND a.closed_on IS NULL AND a.name NOT LIKE '%Uncategorized' AND a.name NOT LIKE 'Expenses:Splitwise%' AND e.entry_date > current_date - 90
		GROUP BY a.name ORDER BY count(*) DESC, a.name LIMIT 12`, hh)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// proposalCard: one transaction as an editable card, to change it after it was filed (History).
func (s *Server) proposalCard(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	p, err := capture.GetProposal(ctx, tx, c, id)
	if err != nil {
		return 0, nil, err
	}
	env, err := s.cardEnv(ctx, tx, c, id)
	if err != nil {
		return 0, nil, err
	}
	t := home.TxnFor(p, env)
	t.Editable = p.Status != "rejected"
	badges, err := sources.ForProposals(ctx, tx, c.HouseholdID, []int64{id})
	if err != nil {
		return 0, nil, err
	}
	t.Sources, t.Place = badges[id].Sources, badges[id].Place
	if t.Sources == nil {
		t.Sources = []string{}
	}
	return 200, t, nil
}

// cardEnv is what one payment's card is built against (pid's payee history included).
func (s *Server) cardEnv(ctx context.Context, tx pgx.Tx, c capture.Caller, pid int64) (home.Env, error) {
	env := home.Env{Me: c.MemberID}
	var err error
	if env.History, err = historyPerPayee(ctx, tx, c.HouseholdID, c.MemberID, []int64{pid}, s.now()); err != nil {
		return env, err
	}
	if env.ForPrior, err = forPrior(ctx, tx, c.HouseholdID, c.MemberID, s.now()); err != nil {
		return env, err
	}
	if env.People, err = people.Hints(ctx, tx, c.HouseholdID, c.MemberID, []int64{pid}); err != nil {
		return env, err
	}
	if env.SplitPrior, err = splitPrior(ctx, tx, c.HouseholdID, c.MemberID, s.now()); err != nil {
		return env, err
	}
	if env.Members, err = householdMembers(ctx, tx, c.HouseholdID, c.MemberID); err != nil {
		return env, err
	}
	running, err := contexts.List(ctx, tx, c.HouseholdID, c.MemberID, "active", contexts.Today(s.now()))
	if err != nil {
		return env, err
	}
	for _, x := range running {
		env.Contexts = append(env.Contexts, home.Option{Key: strconv.FormatInt(x.ID, 10), Label: x.Name})
	}
	env.Plans = plansFrom(running)
	if env.Categories, err = usedCategories(ctx, tx, c.HouseholdID); err != nil {
		return env, err
	}
	if env.Splitwise, err = splitwise.Contacts(ctx, tx, c.MemberID); err != nil {
		return env, err
	}
	if env.S1, err = system1.LoadPayments(ctx, tx, c.HouseholdID, []int64{pid}); err != nil {
		return env, err
	}
	env.S1Trust, err = system1.LoadTrust(ctx, tx, c.HouseholdID)
	return env, err
}

// sayToCard: the member spoke (or typed) to one card. What they said is read into the card's
// fields and sent back for the phone to show; nothing is filed (POST /proposals/{id}/reply files).
func (s *Server) sayToCard(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	_, f, _, err := s.readCard(ctx, tx, c, r)
	return 200, f, err
}

// cardRequest is a reply in words; Fills is what the member already tapped on the card (sent by app
// 0.14 and later, which then gets the next question instead of a filing with only the words).
type cardRequest struct {
	Text  string      `json:"text"`
	Fills *home.Fills `json:"fills"`
}

func (s *Server) readCard(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (capture.Proposal, dictation.Fill, *home.Fills, error) {
	p, f, req, err := s.readCardReq(ctx, tx, c, r)
	return p, f, req.Fills, err
}

func (s *Server) readCardReq(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (capture.Proposal, dictation.Fill, cardRequest, error) {
	var f dictation.Fill
	var req cardRequest
	id, err := pathID(r)
	if err != nil {
		return capture.Proposal{}, f, req, err
	}
	if err := decode(r, &req); err != nil {
		return capture.Proposal{}, f, req, err
	}
	if strings.TrimSpace(req.Text) == "" || len(req.Text) > 1000 {
		return capture.Proposal{}, f, req, bad("say something about the payment (at most 1000 characters)")
	}
	p, err := capture.GetProposal(ctx, tx, c, id)
	if err != nil {
		return p, f, req, err
	}
	running, err := contexts.List(ctx, tx, c.HouseholdID, c.MemberID, "active", contexts.Today(s.now()))
	if err != nil {
		return p, f, req, err
	}
	var rs []dictation.Running
	for _, x := range running {
		rs = append(rs, dictation.Running{ID: x.ID, Name: x.Name})
	}
	merchant := ""
	if p.Counterparty != nil {
		merchant = *p.Counterparty
	}
	f, err = s.dictationService().ReadCard(ctx, tx, c.HouseholdID, c.MemberID, req.Text, merchant, rs)
	if err != nil {
		return p, f, req, err
	}
	if err := personCategory(ctx, tx, c, p, req.Text, &f); err != nil {
		return p, f, req, err
	}
	if p.Direction != "debit" {
		f.For, f.SplitWith = "", nil
	}
	return p, f, req, nil
}

// Reply is what the phone shows after a typed or spoken reply to a card.
type Reply struct {
	Filed bool `json:"filed"`
	// Done is the line for the toast ("Filed as Food · Dining, split with Rohan").
	Done string `json:"done,omitempty"`
	// Question: what is still missing when nothing could be filed ("What was it?").
	Question string         `json:"question,omitempty"`
	Fill     dictation.Fill `json:"fill"`
	// Fills / Next (when the request carried fills): the answers so far, words included, and the
	// card's next question; the phone shows Next on the same card and keeps Fills.
	Fills home.Fills `json:"fills,omitempty"`
	Next  *home.Step `json:"next,omitempty"`
}

// replyToCard: the member answered a card in their own words because no option fit. What they
// said is read and filed in one go; when the words don't say what it was and nothing was guessed,
// the card asks again.
func (s *Server) replyToCard(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	p, f, fills, err := s.readCard(ctx, tx, c, r)
	if err != nil {
		return 0, nil, err
	}
	out := Reply{Fill: f}
	if f.Cash {
		// Cash paid into (or drawn from) the account: the other side is the speaker's wallet, so
		// it is neither income nor spending (Kairav 2026-12-17).
		dir, err := capture.FileAsCash(ctx, tx, c, p.ID, c.MemberID, "", s.now())
		if err != nil {
			return 0, nil, err
		}
		out.Filed, out.Done = true, "Filed as a cash deposit: it came from your cash wallet"
		if dir == "debit" {
			out.Done = "Filed as a cash withdrawal: it went to your cash wallet"
		}
		return 200, out, nil
	}
	if f.SelfTransfer {
		if p.Status == "rejected" {
			return 0, nil, bad("this payment was left out")
		}
		paired, err := settle.MarkTransfer(ctx, tx, c.HouseholdID, p.ID, "member", f.Heard, s.now())
		if err != nil {
			return 0, nil, err
		}
		out.Filed, out.Done = true, "Marked as a transfer between your own accounts. It will be matched with the other account when that side shows up"
		if paired {
			out.Done = "Marked as a transfer between your own accounts and matched with the other side"
		}
		return 200, out, nil
	}
	if f.NotPayment {
		if _, err := capture.Apply(ctx, tx, c, capture.Answer{ProposalID: p.ID, Action: "reject", Note: f.Heard}, s.now()); err != nil {
			return 0, nil, err
		}
		out.Filed, out.Done = true, "Left out: not a payment"
		return 200, out, nil
	}
	if f.Which != nil {
		// "dad" with two members it could mean: ask before anything is filed.
		out.Question = f.Which.Question()
		return 200, out, nil
	}
	if f.By != 0 && (p.Status == "pending" || p.Status == "auto_posted") {
		// "Dad spent it": the payment is his, so his phone gets the details question.
		if _, err := capture.Apply(ctx, tx, c, capture.Answer{ProposalID: p.ID, Action: "who", SpentBy: &f.By}, s.now()); err != nil {
			return 0, nil, err
		}
		// The caller keeps seeing it (shared) but is no longer asked.
		if _, err := tx.Exec(ctx, `UPDATE nudge SET status = 'shared', answered_at = $3
			WHERE proposal_id = $1 AND member_id = $2 AND kind IN ('details','auto_posted') AND status IN ('pending','digested')`,
			p.ID, c.MemberID, s.now()); err != nil {
			return 0, nil, err
		}
		if f.Category == "" {
			who := "them"
			for _, u := range f.Understood {
				if strings.HasSuffix(u, " made it") {
					who = strings.TrimSuffix(u, " made it")
				}
			}
			out.Filed, out.Done = true, "Marked as made by "+who+". They'll be asked what it was"
			return 200, out, nil
		}
	}
	if fills != nil {
		return s.replyStep(ctx, tx, c, p, f, *fills, out)
	}
	a := capture.Answer{ProposalID: p.ID, Note: f.Note, SplitWith: f.SplitWith}
	// "split in Goa trip": a name that is one of the member's Splitwise groups picks the group.
	if len(f.SplitWith) > 0 {
		if list, err := splitwise.Contacts(ctx, tx, c.MemberID); err == nil {
			var people []string
			for _, n := range f.SplitWith {
				hit := false
				for _, k := range list {
					if k.Kind == "group" && strings.EqualFold(strings.TrimSpace(n), k.Name) {
						id := k.ID
						a.SplitGroupID, hit = &id, true
						break
					}
				}
				if !hit {
					people = append(people, n)
				}
			}
			a.SplitWith = people
		}
	}
	current := ""
	switch {
	case p.Category != nil:
		current = *p.Category
	case p.Suggested != nil:
		current = *p.Suggested
	}
	switch {
	case f.Category != "" && f.Category != current:
		a.Action, a.Category = "change", f.Category
	case current != "":
		a.Action = "confirm"
		if p.Category != nil && p.Status != "auto_posted" && p.Status != "pending" {
			a.Action, a.Category = "change", current
		}
	default:
		out.Question = "What was it? Say what you bought or pick a category."
		return 200, out, nil
	}
	switch {
	case f.For == "me":
		a.SpentFor = "member"
	case f.For == "family", f.For == "shared":
		a.SpentFor = f.For
	case strings.HasPrefix(f.For, "member:"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(f.For, "member:"), 10, 64)
		a.SpentFor, a.SpentForMember = "member", &id
	}
	if f.ContextID != 0 {
		a.ContextID = &f.ContextID
	}
	if _, err := capture.Apply(ctx, tx, c, a, s.now()); err != nil {
		return 0, nil, err
	}
	cat := f.Category
	if cat == "" {
		cat = current
	}
	parts := []string{"Filed as " + categorize.Label(cat)}
	for _, u := range f.Understood {
		if u != categorize.Label(cat) {
			parts = append(parts, u)
		}
	}
	out.Filed, out.Done = true, strings.Join(parts, ", ")
	return 200, out, nil
}

var (
	notSureRe = regexp.MustCompile(`\b(?:don'?t know|do not know|not sure|no idea|maybe)\b`)
	notOursRe = regexp.MustCompile(`\b(?:not ours|not mine|not my|isn'?t ours|isn'?t mine|nobody'?s|no one'?s)\b`)
)

var possessive = regexp.MustCompile(`(?i)^(?:it'?s |its |this is |that'?s )?(?:my )?([a-z]+)(?:'s|s)\b`)

// Joint accounts in words: "mine, Dad manages it", "managed by Mom", "joint with Dad".
var (
	managesRe = regexp.MustCompile(`\b(?:([a-z]+) manages?\b|managed by ([a-z]+)|([a-z]+) (?:handles|looks after|runs) it)`)
	jointRe   = regexp.MustCompile(`\bjoint(?:ly)?(?: held)? with ([a-z]+)`)
	mineRe    = regexp.MustCompile(`^(?:it'?s |its |this is |that'?s )?(?:mine|my own|my account|my card)\b`)
)

// replyToAccount: the member said something about an account card in their own words: whose it
// is ("Dad's"), that it isn't theirs ("not ours"), or a name for it ("salary account").
var fourDigitsRe = regexp.MustCompile(`\b[0-9]{4}\b`)

func (s *Server) replyToAccount(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	text := strings.TrimSpace(req.Text)
	if text == "" || len(text) > 200 {
		return 0, nil, bad("say whose account it is or what to call it (at most 200 characters)")
	}
	low := strings.ToLower(text)
	now := s.now()
	// Words never stop tracking an account on their own: "not ours" is asked back with the card's
	// Not ours button (which has an Undo), and "don't know" leaves the card for later.
	if notSureRe.MatchString(low) {
		return 200, Reply{Done: "No problem. It stays on the list to check later"}, nil
	}
	if notOursRe.MatchString(low) {
		a, err := household.GetAccount(ctx, tx, id)
		if err != nil {
			return 0, nil, err
		}
		return 200, Reply{Question: "Stop tracking " + a.Label + "? Tap Not ours to confirm. Its payments stay until you do."}, nil
	}
	// A debit card: "9260 and 1492" names the bank accounts it takes money from.
	if digits := fourDigitsRe.FindAllString(text, -1); len(digits) > 0 {
		var kind string
		if err := tx.QueryRow(ctx, `SELECT kind FROM account_registry WHERE id = $1 AND household_id = $2`, id, c.HouseholdID).
			Scan(&kind); err != nil {
			return 0, nil, err
		}
		if kind == "debit_card" {
			rows, err := tx.Query(ctx, `SELECT id, COALESCE(nickname, institution || ' a/c ··' || last4) FROM account_registry
				WHERE household_id = $1 AND kind = 'bank' AND archived_at IS NULL AND last4 = ANY($2) ORDER BY id`, c.HouseholdID, digits)
			if err != nil {
				return 0, nil, err
			}
			var ids []int64
			var names []string
			for rows.Next() {
				var b int64
				var n string
				if err := rows.Scan(&b, &n); err != nil {
					rows.Close()
					return 0, nil, err
				}
				ids, names = append(ids, b), append(names, n)
			}
			rows.Close()
			if len(ids) == 0 {
				return 200, Reply{Question: "I don't know a bank account ending " + strings.Join(digits, " or ") +
					" yet. Add it under Accounts and cards, or wait for its first alert."}, nil
			}
			yes := true
			if err := household.UpdateAccount(ctx, tx, c.HouseholdID, c.MemberID, id,
				household.AccountPatch{Verified: &yes, AddDrawsFrom: ids}, now); err != nil {
				return 0, nil, err
			}
			return 200, Reply{Filed: true, Done: "Takes money from " + strings.Join(names, " and ")}, nil
		}
	}
	members, err := householdMembers(ctx, tx, c.HouseholdID, c.MemberID)
	if err != nil {
		return 0, nil, err
	}
	yes := true
	patch := household.AccountPatch{Verified: &yes}
	done := "Saved"
	if m := possessive.FindStringSubmatch(low); m != nil {
		who, err := dictation.ResolveMember(ctx, tx, c.HouseholdID, c.MemberID, m[1])
		if err != nil {
			return 0, nil, err
		}
		for _, x := range members {
			if who != nil && x.ID == *who && x.ID != c.MemberID {
				owner := x.ID
				patch.LegalOwnerMemberID = &owner
				done = "Marked as " + x.Name + "’s"
			}
		}
	}
	// "I", "me" and "mine" are the member replying; a name is a household member.
	resolve := func(word string) (int64, string, error) {
		if word == "i" || word == "me" || word == "myself" {
			return c.MemberID, "you", nil
		}
		who, err := dictation.ResolveMember(ctx, tx, c.HouseholdID, c.MemberID, word)
		if err != nil || who == nil {
			return 0, "", err
		}
		for _, x := range members {
			if x.ID == *who {
				return x.ID, x.Name, nil
			}
		}
		return 0, "", nil
	}
	said := patch.LegalOwnerMemberID != nil
	if mineRe.MatchString(low) {
		said, done = true, "Marked as yours"
	}
	if m := managesRe.FindStringSubmatch(low); m != nil {
		word := m[1] + m[2] + m[3]
		who, name, err := resolve(word)
		if err != nil {
			return 0, nil, err
		}
		if who != 0 {
			owner := c.MemberID
			if patch.LegalOwnerMemberID != nil {
				owner = *patch.LegalOwnerMemberID
			} else if !mineRe.MatchString(low) {
				a, err := household.GetAccount(ctx, tx, id)
				if err != nil {
					return 0, nil, err
				}
				owner = a.LegalOwnerMemberID
			}
			mgr := []int64{}
			if who != owner {
				mgr = []int64{who}
			}
			patch.Managers = &mgr
			// Whoever manages a joint account is on it.
			if who != owner {
				patch.AddUsers = append(patch.AddUsers, who)
			}
			if owner != c.MemberID && patch.LegalOwnerMemberID != nil {
				patch.AddUsers = append(patch.AddUsers, c.MemberID)
			}
			phrase := name + " manages it"
			if who == c.MemberID {
				phrase = "you manage it"
			}
			if done == "Saved" {
				done = strings.ToUpper(phrase[:1]) + phrase[1:]
			} else {
				done += ", " + phrase
			}
			said = true
		}
	}
	if m := jointRe.FindStringSubmatch(low); m != nil {
		who, name, err := resolve(m[1])
		if err != nil {
			return 0, nil, err
		}
		if who != 0 && who != c.MemberID {
			patch.AddUsers = append(patch.AddUsers, who)
			said = true
			if done == "Saved" {
				done = "Joint with " + name
			}
		}
	}
	if !said {
		patch.Nickname = &text
		done = "Named it “" + text + "”"
	}
	if err := household.UpdateAccount(ctx, tx, c.HouseholdID, c.MemberID, id, patch, now); err != nil {
		return 0, nil, err
	}
	return 200, Reply{Filed: true, Done: done}, nil
}

// cardEvents: POST /cards/events {"events": [...]}: what the member did with their cards, queued
// on the phone and sent with its usual sync. Snoozes and hides then hold on every phone.
func (s *Server) cardEvents(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var body struct {
		Events []cards.Event `json:"events"`
	}
	if err := decode(r, &body); err != nil {
		return 0, nil, err
	}
	if len(body.Events) == 0 || len(body.Events) > cards.MaxBatch {
		return 0, nil, bad("events must hold 1 to 500 events")
	}
	for i, e := range body.Events {
		if err := e.Validate(); err != nil {
			return 0, nil, bad(fmt.Sprintf("event %d: %v", i, err))
		}
	}
	n, err := cards.Record(ctx, tx, c.HouseholdID, c.MemberID, body.Events)
	if err != nil {
		return 0, nil, err
	}
	if n > 0 {
		s.kickSystem1(ctx, c.HouseholdID, c.MemberID) // cards were answered: re-decide and re-order
	}
	return 200, map[string]any{"recorded": n}, nil
}
