package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/settle"
	"github.com/kairavsheth/money-agent/backend/sources"
)

func (s *Server) homeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /home", s.homeFeed)
	mux.HandleFunc("GET /timeline", s.member(s.timeline))
	mux.HandleFunc("POST /inbox/{id}/dismiss", s.member(s.dismissInbox))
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
	now := s.now()
	var props []capture.Proposal
	var members []home.Member
	var net int64
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		cc := capture.Caller{HouseholdID: c.HouseholdID, MemberID: c.MemberID, DeviceID: c.DeviceID}
		if props, err = capture.ListProposals(ctx, tx, cc, "pending", 50); err != nil {
			return err
		}
		if members, err = householdMembers(ctx, tx, c.HouseholdID, c.MemberID); err != nil {
			return err
		}
		rep, err := settle.Compute(ctx, tx, c.HouseholdID)
		if err != nil {
			return err
		}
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
		s.fail(w, err)
		return
	}
	var out home.Home
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		items, err := openInbox(ctx, tx)
		if err != nil {
			return err
		}
		out.Cards = home.Cards(props, items, members, c.MemberID)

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
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, out)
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
	rows, err := tx.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1 ORDER BY id = $2 DESC, id`, hh, me)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (home.Member, error) {
		var m home.Member
		err := r.Scan(&m.ID, &m.Name)
		return m, err
	})
}

func openInbox(ctx context.Context, tx pgx.Tx) ([]home.InboxItem, error) {
	rows, err := tx.Query(ctx, `SELECT id, kind, title, payload, created_at FROM inbox_item
		WHERE status = 'open' ORDER BY created_at DESC, id DESC LIMIT 100`)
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

// timeline: History and search. ?q= words, ?context_id=, ?before=YYYY-MM-DD (exclusive, default
// tomorrow), ?days= window length (default 90, at most 400). next_before pages further back.
func (s *Server) timeline(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	q := r.URL.Query()
	to := contexts.Today(s.now()).AddDate(0, 0, 1)
	if b := q.Get("before"); b != "" {
		t, err := time.Parse("2006-01-02", b)
		if err != nil {
			return 0, nil, bad("before must be YYYY-MM-DD")
		}
		to = t
	}
	days := 90
	if d := q.Get("days"); d != "" {
		n, err := strconv.Atoi(d)
		if err != nil || n < 1 || n > 400 {
			return 0, nil, bad("days must be 1 to 400")
		}
		days = n
	}
	var cid int64
	if v := q.Get("context_id"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return 0, nil, bad("context_id must be a positive number")
		}
		cid = n
	}
	words := strings.TrimSpace(q.Get("q"))
	if len(words) > 100 {
		return 0, nil, bad("q is too long")
	}
	from := to.AddDate(0, 0, -days)
	rows, err := home.Timeline(ctx, tx, from, to, words, cid)
	if err != nil {
		return 0, nil, err
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.EntryID
	}
	// The rows are the member's to see; their sources are read for the household.
	badges, err := sources.ForEntries(ctx, s.Sys, c.HouseholdID, ids)
	if err != nil {
		return 0, nil, err
	}
	for i := range rows {
		if b, ok := badges[rows[i].EntryID]; ok {
			rows[i].Sources, rows[i].Place = b.Sources, b.Place
		}
	}
	return 200, map[string]any{"items": rows, "from": from.Format("2006-01-02"), "next_before": from.Format("2006-01-02")}, nil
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
