package spending

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Card kinds.
const (
	KindJump  = "spend_jump"  // a category (or all spends) well above usual: review it
	KindKudos = "spend_kudos" // spends fell, or a category that jumped is back to usual
)

const (
	maxJumpCards = 2  // new category cards per member per run
	jumpEvery    = 7  // days before the same category can have another card
	quietDays    = 30 // "It's expected"
	backWithin   = 35 // a jump card this recent can be followed by "back to usual"
)

// Payload is what a spending card carries; home draws it (amounts, trend, biggest payments).
type Payload struct {
	Period     string  `json:"period"`
	Group      string  `json:"group"` // "" for all spends together
	Name       string  `json:"name"`
	From       string  `json:"from"`
	To         string  `json:"to"`
	Paise      int64   `json:"paise"`
	UsualPaise int64   `json:"usual_paise"`
	Change     string  `json:"change"` // up | new | down | back
	Trend      []int64 `json:"trend,omitempty"`
	Lines      []Line  `json:"lines,omitempty"` // categories behind an all-spends card
	Biggest    []Pay   `json:"biggest,omitempty"`
}

// Result is what one run did.
type Result struct {
	Members int `json:"members"`
	Jumps   int `json:"jumps"`
	Kudos   int `json:"kudos"`
}

// Run watches each member's spends once a day (the spending job, after the plan job):
//   - a category up on its usual week (≥1.5× and ≥₹1,000 more, paid at least twice) or new
//     (≥₹3,000 with nothing usual): spend_jump, at most 2 new a day, once a week per category;
//   - on Mondays, last week (Mon–Sun) against the usual week: all spends up gets one spend_jump,
//     down (≤0.8× and ≥₹1,000 less) gets spend_kudos;
//   - on the 1st to 5th, last month against the 3 before (whole months): the same;
//   - a category that had a spend_jump in the last 5 weeks and is now at or under usual gets one
//     "back to usual" spend_kudos.
//
// sys runs the writes (and reads every member's links); app reads each member's History as them.
func Run(ctx context.Context, sys, app *pgxpool.Pool, hh int64, now time.Time) (Result, error) {
	var res Result
	rows, err := sys.Query(ctx, `SELECT id FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return res, err
	}
	members, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return res, err
	}
	for _, m := range members {
		j, k, err := runMember(ctx, sys, app, hh, m, now)
		if err != nil {
			return res, fmt.Errorf("member %d: %w", m, err)
		}
		res.Members++
		res.Jumps += j
		res.Kudos += k
	}
	return res, nil
}

func runMember(ctx context.Context, sys, app *pgxpool.Pool, hh, m int64, now time.Time) (jumps, kudos int, err error) {
	today := contexts.Today(now)
	lastMonthEnd := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	from := Need(Month, lastMonthEnd)
	if f := Need(Week, today); f.Before(from) {
		from = f
	}
	in, err := Read(ctx, sys, app, hh, m, from, today)
	if err != nil || in.First == "" {
		return 0, 0, err
	}
	quiet, err := quietGroups(ctx, sys, m, today)
	if err != nil {
		return 0, 0, err
	}
	open := func(kind, key, title string, p Payload) (bool, error) {
		if p.Trend == nil {
			p.Trend = []int64{}
		}
		return inbox.Open(ctx, sys, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: kind, DedupeKey: key, Title: title, Payload: p})
	}

	// Categories this week, rolling.
	wk := Compute(Week, today, in.Rows, in.Classes, in.Links, in.First)
	if !wk.Learning {
		for _, l := range wk.Groups {
			if jumps >= maxJumpCards {
				break
			}
			if (l.Change != "up" && l.Change != "new") || quiet[l.Group] {
				continue
			}
			recent, err := recentJump(ctx, sys, hh, m, l.Group, today.AddDate(0, 0, -jumpEvery))
			if err != nil {
				return jumps, kudos, err
			}
			if recent {
				continue
			}
			title := l.Name + " spends are up this week"
			if l.Change == "new" {
				title = "New spending on " + l.Name + " this week"
			}
			ok, err := open(KindJump, fmt.Sprintf("spend_jump:%d:%s:%s", m, l.Group, wk.To), title,
				Payload{Period: Week, Group: l.Group, Name: l.Name, From: wk.From, To: wk.To, Paise: l.Paise, UsualPaise: l.UsualPaise,
					Change: l.Change, Trend: groupTrend(in, Week, today, l.Group), Biggest: l.Biggest})
			if err != nil {
				return jumps, kudos, err
			}
			if ok {
				jumps++
			}
		}
		// Back to usual: a category that had a card lately and isn't up any more.
		for _, l := range wk.Groups {
			if l.Change == "up" || l.Change == "new" || l.UsualPaise == 0 || l.Paise > l.UsualPaise || quiet[l.Group] {
				continue
			}
			var id int64
			err := sys.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND member_id = $2 AND kind = $3
				AND payload->>'group' = $4 AND payload->>'period' = 'week' AND created_at::date BETWEEN $5 AND $6
				ORDER BY id DESC LIMIT 1`, hh, m, KindJump, l.Group, today.AddDate(0, 0, -backWithin), today.AddDate(0, 0, -jumpEvery)).Scan(&id)
			if err == pgx.ErrNoRows {
				continue
			}
			if err != nil {
				return jumps, kudos, err
			}
			ok, err := open(KindKudos, fmt.Sprintf("spend_back:%d:%d", m, id), l.Name+" is back to usual",
				Payload{Period: Week, Group: l.Group, Name: l.Name, From: wk.From, To: wk.To, Paise: l.Paise, UsualPaise: l.UsualPaise,
					Change: "back", Trend: groupTrend(in, Week, today, l.Group)})
			if err != nil {
				return jumps, kudos, err
			}
			if ok {
				kudos++
			}
		}
	}

	// Last week, on Mondays; last month, on the 1st to 5th.
	type whole struct {
		period string
		end    time.Time
		label  string
		due    bool
	}
	for _, w := range []whole{
		{Week, today.AddDate(0, 0, -1), "last week", today.Weekday() == time.Monday},
		{Month, lastMonthEnd, lastMonthEnd.Format("January"), today.Day() <= 5},
	} {
		if !w.due {
			continue
		}
		r := Compute(w.period, w.end, in.Rows, in.Classes, in.Links, in.First)
		p := Payload{Period: w.period, Name: "All spends", From: r.From, To: r.To, Paise: r.SpendPaise, UsualPaise: r.UsualPaise,
			Change: r.Verdict, Trend: r.Trend}
		label := w.label
		if w.period == Month {
			label += "'s"
		} else {
			label = "Last week's"
		}
		switch r.Verdict {
		case "up":
			if quiet[""] {
				continue
			}
			for _, l := range r.Groups {
				if l.Paise > l.UsualPaise && len(p.Lines) < 3 {
					p.Lines = append(p.Lines, Line{Group: l.Group, Name: l.Name, Paise: l.Paise, UsualPaise: l.UsualPaise, Change: l.Change})
				}
			}
			ok, err := open(KindJump, fmt.Sprintf("spend_jump:%d:all:%s:%s", m, w.period, r.To),
				fmt.Sprintf("%s spends were up %d%%", label, pct(r.SpendPaise, r.UsualPaise)), p)
			if err != nil {
				return jumps, kudos, err
			}
			if ok {
				jumps++
			}
		case "down":
			for _, l := range r.Groups {
				if l.Paise < l.UsualPaise && len(p.Lines) < 3 {
					p.Lines = append(p.Lines, Line{Group: l.Group, Name: l.Name, Paise: l.Paise, UsualPaise: l.UsualPaise, Change: l.Change})
				}
			}
			ok, err := open(KindKudos, fmt.Sprintf("spend_kudos:%d:%s:%s", m, w.period, r.To),
				fmt.Sprintf("Well done: %s spends were down %d%%", strings.ToLower(label[:1])+label[1:], -pct(r.SpendPaise, r.UsualPaise)), p)
			if err != nil {
				return jumps, kudos, err
			}
			if ok {
				kudos++
			}
		}
	}
	return jumps, kudos, nil
}

// groupTrend: one category's spends in each earlier period and this one.
func groupTrend(in Inputs, period string, end time.Time, group string) []int64 {
	cur, base := windows(period, end)
	its := items(in.Rows, in.Classes, in.Links)
	sum := func(w window) int64 {
		var t int64
		for _, it := range its {
			if it.group == group && it.class == Spend && it.budget == "" && w.has(it.date) {
				t += it.paise
			}
		}
		return t
	}
	var out []int64
	for i := len(base) - 1; i >= 0; i-- {
		if base[i].from.Format("2006-01-02") >= in.First {
			out = append(out, sum(base[i]))
		}
	}
	return append(out, sum(cur))
}

// pct: how far p is from usual, in whole percent (+32 for 32% more).
func pct(p, usual int64) int {
	if usual <= 0 {
		return 0
	}
	return int((p - usual) * 100 / usual)
}

func recentJump(ctx context.Context, sys *pgxpool.Pool, hh, m int64, group string, since time.Time) (bool, error) {
	var ok bool
	err := sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_item WHERE household_id = $1 AND member_id = $2 AND kind = $3
		AND payload->>'group' = $4 AND payload->>'period' = 'week' AND created_at::date > $5)`, hh, m, KindJump, group, since).Scan(&ok)
	return ok, err
}

func quietGroups(ctx context.Context, sys *pgxpool.Pool, m int64, today time.Time) (map[string]bool, error) {
	rows, err := sys.Query(ctx, `SELECT grp FROM spend_quiet WHERE member_id = $1 AND until >= $2`, m, today)
	if err != nil {
		return nil, err
	}
	gs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, g := range gs {
		out[g] = true
	}
	return out, err
}

// Quiet keeps a member's cards about a category ("" for all spends) away for days.
func Quiet(ctx context.Context, sys db.Q, hh, m int64, group string, days int, now time.Time) error {
	if days <= 0 || days > 365 {
		days = quietDays
	}
	until := contexts.Today(now).AddDate(0, 0, days)
	_, err := sys.Exec(ctx, `INSERT INTO spend_quiet (household_id, member_id, grp, until) VALUES ($1, $2, $3, $4)
		ON CONFLICT (member_id, grp) DO UPDATE SET until = EXCLUDED.until`, hh, m, group, until)
	if err != nil {
		return err
	}
	// The open card about it is answered.
	_, err = sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE household_id = $1 AND member_id = $2
		AND kind = $3 AND status = 'open' AND payload->>'group' = $4`, hh, m, KindJump, group)
	return err
}

// SetClass records the household's choice for a category account or group; class "" goes back to
// the default.
func SetClass(ctx context.Context, sys db.Q, hh, m int64, category string, class Class) error {
	if !strings.HasPrefix(category, "Expenses:") || len(category) > 200 {
		return ErrInvalid
	}
	switch class {
	case "":
		_, err := sys.Exec(ctx, `DELETE FROM spend_class WHERE household_id = $1 AND category = $2`, hh, category)
		return err
	case Spend, Obligation:
	default:
		return ErrInvalid
	}
	_, err := sys.Exec(ctx, `INSERT INTO spend_class (household_id, category, class, set_by_member_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT (household_id, category) DO UPDATE SET class = EXCLUDED.class, set_by_member_id = EXCLUDED.set_by_member_id, updated_at = now()`,
		hh, category, string(class), m)
	if err != nil {
		return err
	}
	if class == Obligation {
		// Cards about it as a spend no longer apply.
		_, err = sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE household_id = $1 AND kind = $2
			AND status = 'open' AND payload->>'group' <> '' AND (payload->>'group' = $3 OR payload->>'group' LIKE $3 || ':%')`, hh, KindJump, category)
	}
	return err
}

// ErrInvalid: a category or class that can't be set.
var ErrInvalid = fmt.Errorf("invalid category or class")

// Rupees formats paise for card text.
func Rupees(p int64) string { return splitwise.Rupees(p) }
