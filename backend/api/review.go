package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/plan"
	"github.com/kairavsheth/money-agent/backend/spending"
)

func (s *Server) reviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /review/week", s.weekReview)
	mux.HandleFunc("GET /due/{src}/{id}", s.member(s.dueDetail))
}

// Week is the weekly two-minute review: what changed in the last 7 days against the 7 before,
// what falls due in the next 14 days, and the agent's own summary of the week when it wrote one.
// What needs a decision is the home screen's cards, which the app already has.
type Week struct {
	From           string `json:"from"` // first day of the week, YYYY-MM-DD
	To             string `json:"to"`   // last day (today)
	SpentPaise     int64  `json:"spent_paise"`
	PrevSpentPaise int64  `json:"prev_spent_paise"`
	// ObligationPaise: bills, rent, insurance, EMIs, SIPs, staff pay and fees this week, kept out of
	// SpentPaise and the categories (backend/spending): spends are what could be avoided.
	ObligationPaise int64          `json:"obligation_paise"`
	IncomePaise     int64          `json:"income_paise"`
	Payments        int            `json:"payments"`
	Categories      []WeekCategory `json:"categories"`
	Biggest         []home.Row     `json:"biggest"`
	Due             []DueItem      `json:"due"`
	Summary         *WeekSummary   `json:"summary,omitempty"`
	Ahead           *WeekAhead     `json:"ahead,omitempty"`
}

// WeekAhead is the next 30 days of the caller's own accounts (backend/plan).
type WeekAhead struct {
	BalancePaise  int64  `json:"balance_paise"`
	LowestPaise   int64  `json:"lowest_paise"`
	LowestOn      string `json:"lowest_on"`
	ShortPaise    int64  `json:"short_paise"`
	SetAsidePaise int64  `json:"set_aside_paise"`
	FreePaise     int64  `json:"free_paise"`
}

// WeekCategory is one category's spend this week and the week before.
type WeekCategory struct {
	Name      string `json:"name"`
	Paise     int64  `json:"paise"`
	PrevPaise int64  `json:"prev_paise"`
}

// DueItem is a bill, deadline or awaited money falling due (or overdue).
type DueItem struct {
	Kind        string `json:"kind"` // bill | deadline | refund | reimbursement | return_window | card_bill ...
	Title       string `json:"title"`
	DueOn       string `json:"due_on"`
	AmountPaise *int64 `json:"amount_paise,omitempty"`
	Who         string `json:"who,omitempty"` // the member responsible, "" for the caller or nobody
	Overdue     bool   `json:"overdue"`
	// Incoming: money owed to the household (a refund), not money to pay.
	Incoming bool `json:"incoming"`
	// Ref opens its detail (GET /due/{ref}): "bill/3", "deadline/4", "obligation/12", "purchase/9".
	Ref string `json:"ref"`
}

// WeekSummary is the agent's "Your week" card from its Sunday pass.
type WeekSummary struct {
	CardID   int64      `json:"card_id"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	EntryIDs []int64    `json:"entry_ids"`
	Entries  []home.Row `json:"entries"`
	At       string     `json:"at"`
}

const dueAhead = 14 // days

func (s *Server) weekReview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	var members []home.Member
	var ahead *WeekAhead
	if err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		if members, err = householdMembers(ctx, tx, c.HouseholdID, c.MemberID); err != nil {
			return err
		}
		f, err := plan.Compute(ctx, tx, c.HouseholdID, c.MemberID, s.now(), plan.DefaultDays, nil)
		if err == nil && len(f.Accounts) > 0 {
			ahead = &WeekAhead{BalancePaise: f.StartPaise, LowestPaise: f.LowestPaise, LowestOn: f.LowestOn, ShortPaise: f.ShortPaise,
				SetAsidePaise: f.SetAsidePaise, FreePaise: f.FreePaise}
		}
		return err
	}); err != nil {
		s.fail(w, err)
		return
	}
	today := contexts.Today(s.now())
	out := Week{Ahead: ahead}
	var rows []home.Row
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		var err error
		if rows, err = home.Timeline(ctx, tx, today.AddDate(0, 0, -13), today.AddDate(0, 0, 1), "", 0); err != nil {
			return err
		}
		if out.Due, err = dueSoon(ctx, tx, today, c.MemberID, members); err != nil {
			return err
		}
		out.Summary, err = weekSummary(ctx, tx, today)
		return err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	classes, err := spending.LoadClasses(ctx, s.Sys, c.HouseholdID)
	if err != nil {
		s.fail(w, err)
		return
	}
	links, err := spending.LoadLinks(ctx, s.Sys, c.HouseholdID)
	if err != nil {
		s.fail(w, err)
		return
	}
	weekStats(&out, rows, today, func(r home.Row) bool { return spending.RowClass(r, classes, links) == spending.Obligation })
	if err := s.badgeRows(ctx, c.HouseholdID, out.Biggest); err != nil {
		s.fail(w, err)
		return
	}
	if out.Summary != nil {
		if out.Summary.Entries, err = s.citedRows(ctx, c, out.Summary.EntryIDs); err != nil {
			s.fail(w, err)
			return
		}
	}
	writeJSON(w, 200, out)
}

// weekStats fills the spend figures from 14 days of History rows ending today.
// Obligations are counted apart (ObligationPaise).
func weekStats(out *Week, rows []home.Row, today time.Time, obligation func(home.Row) bool) {
	start := today.AddDate(0, 0, -6).Format("2006-01-02")
	out.From, out.To = start, today.Format("2006-01-02")
	cats := map[string]*WeekCategory{}
	var spends []home.Row
	for _, r := range rows {
		this := r.Date >= start
		switch r.Kind {
		case "spend":
			amt := -r.AmountPaise
			if obligation != nil && obligation(r) {
				if this {
					out.ObligationPaise += amt
				}
				continue
			}
			name := r.Category
			if name == "" {
				name = "Other"
			}
			c := cats[name]
			if c == nil {
				c = &WeekCategory{Name: name}
				cats[name] = c
			}
			if this {
				out.SpentPaise += amt
				out.Payments++
				c.Paise += amt
				spends = append(spends, r)
			} else {
				out.PrevSpentPaise += amt
				c.PrevPaise += amt
			}
		case "income":
			if this {
				out.IncomePaise += r.AmountPaise
			}
		}
	}
	out.Categories = []WeekCategory{}
	for _, c := range cats {
		if c.Paise > 0 {
			out.Categories = append(out.Categories, *c)
		}
	}
	sort.Slice(out.Categories, func(i, j int) bool {
		a, b := out.Categories[i], out.Categories[j]
		if a.Paise != b.Paise {
			return a.Paise > b.Paise
		}
		return a.Name < b.Name
	})
	if len(out.Categories) > 5 {
		out.Categories = out.Categories[:5]
	}
	sort.SliceStable(spends, func(i, j int) bool { return spends[i].AmountPaise < spends[j].AmountPaise })
	if len(spends) > 3 {
		spends = spends[:3]
	}
	out.Biggest = append([]home.Row{}, spends...)
}

// dueSoon: active bills and deadlines due within dueAhead days (or overdue), and money awaited
// with a due date, soonest first. tx runs as the member.
func dueSoon(ctx context.Context, tx pgx.Tx, today time.Time, me int64, members []home.Member) ([]DueItem, error) {
	name := func(id int64) string {
		if id == me {
			return ""
		}
		for _, m := range members {
			if m.ID == id {
				return m.Name
			}
		}
		return ""
	}
	horizon := today.AddDate(0, 0, dueAhead).Format("2006-01-02")
	day := today.Format("2006-01-02")
	out := []DueItem{}
	bl, err := bills.List(ctx, tx)
	if err != nil {
		return nil, err
	}
	for _, b := range bl {
		if !b.Active || b.NextDueOn > horizon {
			continue
		}
		amt := b.ExpectedPaise
		if amt == nil {
			amt = b.LastPaidPaise
		}
		out = append(out, DueItem{Ref: fmt.Sprintf("bill/%d", b.ID), Kind: "bill", Title: b.Name, DueOn: b.NextDueOn, AmountPaise: amt, Who: name(b.PayerMemberID), Overdue: b.NextDueOn < day})
	}
	dl, err := deadlines.List(ctx, tx)
	if err != nil {
		return nil, err
	}
	for _, d := range dl {
		if d.Status != "active" || d.DueOn > horizon {
			continue
		}
		out = append(out, DueItem{Ref: fmt.Sprintf("deadline/%d", d.ID), Kind: "deadline", Title: d.Title, DueOn: d.DueOn, AmountPaise: d.AmountPaise, Who: name(d.ResponsibleMemberID), Overdue: d.DueOn < day})
	}
	rows, err := tx.Query(ctx, `SELECT id, kind, title, expected_paise, due_by::text, COALESCE(member_id, 0)
		FROM obligation WHERE status IN ('open', 'escalated') AND due_by IS NOT NULL AND due_by <= $1::date
		ORDER BY due_by, id LIMIT 50`, horizon)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var it DueItem
		var id, mid int64
		if err := rows.Scan(&id, &it.Kind, &it.Title, &it.AmountPaise, &it.DueOn, &mid); err != nil {
			rows.Close()
			return nil, err
		}
		it.Ref = fmt.Sprintf("obligation/%d", id)
		it.Who, it.Overdue = name(mid), it.DueOn < day
		it.Incoming = it.Kind == "refund" || it.Kind == "reimbursement"
		out = append(out, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Return windows closing on things bought (package C3), unless the member said they keep it.
	rows, err = tx.Query(ctx, `SELECT p.id, coalesce(p.item, initcap(p.merchant) || ' order'), p.amount_paise,
			coalesce(p.return_by, p.delivered_on + p.return_days)::text, coalesce(p.member_id, 0)
		FROM purchase p WHERE p.cancelled_on IS NULL AND coalesce(p.verdict, '') NOT IN ('kept', 'returning', 'dismissed')
		  AND coalesce(p.return_by, p.delivered_on + p.return_days) BETWEEN $1::date AND $2::date
		ORDER BY 3 LIMIT 20`, day, horizon)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		it := DueItem{Kind: "return_window"}
		var id, mid int64
		if err := rows.Scan(&id, &it.Title, &it.AmountPaise, &it.DueOn, &mid); err != nil {
			rows.Close()
			return nil, err
		}
		it.Title, it.Who, it.Ref = "Last day to return "+it.Title, name(mid), fmt.Sprintf("purchase/%d", id)
		out = append(out, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].DueOn < out[j].DueOn })
	return out, nil
}

// weekSummary: the newest "Your week" card from the last 7 days, open or not.
func weekSummary(ctx context.Context, tx pgx.Tx, today time.Time) (*WeekSummary, error) {
	var sum WeekSummary
	var payload []byte
	var at time.Time
	err := tx.QueryRow(ctx, `SELECT id, title, payload, created_at FROM inbox_item
		WHERE kind = $1 AND payload->>'key' LIKE 'weekly:%' AND created_at >= $2
		ORDER BY created_at DESC, id DESC LIMIT 1`, agent.KindInsight, today.AddDate(0, 0, -7)).Scan(&sum.CardID, &sum.Title, &payload, &at)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p agent.CardPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, err
	}
	sum.Body, sum.EntryIDs, sum.At = p.Body, p.EntryIDs, at.Format(time.RFC3339)
	if sum.EntryIDs == nil {
		sum.EntryIDs = []int64{}
	}
	return &sum, nil
}
