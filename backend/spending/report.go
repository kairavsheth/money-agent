package spending

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
)

// Periods.
const (
	Week  = "week"
	Month = "month"
)

// Baselines and thresholds. "Usual" is the median of the periods before (a week: the 8 weeks
// before it; a month: the 3 months before it, up to the same day of the month), so one big week
// doesn't move it. A category is "up" only when it is both well above usual and by a real amount,
// and paid at least twice (one big payment is C1's "above usual charge" card, not a trend).
const (
	baseWeeks  = 8
	baseMonths = 3
	minBase    = 3 // periods of history before anything is called usual

	upRatio      = 1.5 // a category at 1.5× its usual or more
	downRatio    = 0.6 // a category at 0.6× its usual or less
	totalUp      = 1.3 // all spends at 1.3× usual or more
	totalDown    = 0.8 // all spends at 0.8× usual or less
	minPayments  = 2
	weekStep     = 100000 // ₹1,000: the least a category's week must move to count
	monthStep    = 300000 // ₹3,000
	weekTotStep  = 200000 // ₹2,000: the least the whole week must move
	monthTotStep = 500000 // ₹5,000
	newWeek      = 300000 // ₹3,000 in a category with no usual at all is "new"
	newMonth     = 500000
)

// Report is one period of the member's money: voluntary spends by category against their usual,
// obligations apart, and spends inside a budget (a trip, an event) apart too, since the budget
// already watches them.
type Report struct {
	Period string `json:"period"`
	From   string `json:"from"` // first day, YYYY-MM-DD
	To     string `json:"to"`   // last day
	// Learning: fewer than 3 earlier periods of history, so nothing is called usual yet.
	Learning   bool  `json:"learning"`
	SpendPaise int64 `json:"spend_paise"`
	UsualPaise int64 `json:"usual_paise"`
	// Verdict: up | down | usual | learning, for all spends together.
	Verdict string `json:"verdict"`
	Groups  []Line `json:"groups"` // spends, biggest first

	ObligationPaise      int64  `json:"obligation_paise"`
	UsualObligationPaise int64  `json:"usual_obligation_paise"`
	Obligations          []Line `json:"obligations"`

	BudgetPaise int64  `json:"budget_paise"`
	Budgets     []Line `json:"budgets"` // by budget name

	// Trend: all spends in each earlier period, oldest first, then this one.
	Trend []int64 `json:"trend"`
	// Categories: every category seen, with its class, for "count it as an obligation".
	Categories []CategoryChoice `json:"categories"`
}

// Line is one category (or budget) in a period.
type Line struct {
	Group      string `json:"group"` // "Expenses:Food"; a budget's name for budgets
	Name       string `json:"name"`
	Paise      int64  `json:"paise"`
	UsualPaise int64  `json:"usual_paise"`
	Payments   int    `json:"payments"`
	// Change: up | down | new | "" (about usual, or not enough history).
	Change  string `json:"change,omitempty"`
	Subs    []Sub  `json:"subs,omitempty"`
	Biggest []Pay  `json:"biggest,omitempty"`
}

// Sub is a sub-category's share of a line.
type Sub struct {
	Name  string `json:"name"`
	Paise int64  `json:"paise"`
}

// Pay is one payment in a line, for "what changed".
type Pay struct {
	Label   string `json:"label"`
	Paise   int64  `json:"paise"`
	Date    string `json:"date"`
	EntryID int64  `json:"entry_id"`
}

// item is one History row as analytics sees it.
type item struct {
	date    string
	account string
	group   string
	class   Class
	budget  string
	paise   int64
	label   string
	entry   int64
}

func items(rows []home.Row, cs Classes, links Links) []item {
	var out []item
	for _, r := range rows {
		linked := links.Entries[r.EntryID] || (r.ProposalID != nil && links.Proposals[*r.ProposalID])
		switch {
		case r.Kind == "spend" && r.MySharePaise != 0:
			acct := r.CategoryAccount
			if acct == "" {
				acct = "Expenses:Uncategorized"
			}
			it := item{date: r.Date, account: acct, group: Group(acct), paise: r.MySharePaise, label: r.Name, entry: r.EntryID}
			it.class, _ = cs.Of(acct)
			if linked {
				it.class = Obligation
			}
			if it.class == Spend && len(r.Contexts) > 0 {
				it.budget = r.Contexts[0]
			}
			out = append(out, it)
		case r.Kind == "transfer" && (linked || strings.HasPrefix(r.CategoryAccount, "Assets:Investing:")) && r.AmountPaise != 0:
			// Money put into an investment the member filed as such (Assets:Investing:*) counts too.
			// A SIP instalment (or another known obligation paid as a transfer): an obligation.
			p := r.AmountPaise
			if p < 0 {
				p = -p
			}
			out = append(out, item{date: r.Date, account: "Expenses:Investments", group: "Expenses:Investments", class: Obligation,
				paise: p, label: r.Name, entry: r.EntryID})
		}
	}
	return out
}

// window is [from, to] by date.
type window struct{ from, to time.Time }

func (w window) has(d string) bool {
	return d >= w.from.Format("2006-01-02") && d <= w.to.Format("2006-01-02")
}

// windows: the period ending on `end` (a week: the 7 days to end; a month: the 1st to end), then the
// earlier periods it is compared with, newest first.
func windows(period string, end time.Time) (window, []window) {
	if period == Month {
		start := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, time.UTC)
		cur := window{start, end}
		whole := end.AddDate(0, 0, 1).Day() == 1 // a whole month is compared with whole months
		var base []window
		for k := 1; k <= baseMonths; k++ {
			s := start.AddDate(0, -k, 0)
			last := s.AddDate(0, 1, -1)
			to := s.AddDate(0, 0, end.Day()-1)
			if whole || to.After(last) {
				to = last
			}
			base = append(base, window{s, to})
		}
		return cur, base
	}
	cur := window{end.AddDate(0, 0, -6), end}
	var base []window
	for k := 1; k <= baseWeeks; k++ {
		base = append(base, window{cur.from.AddDate(0, 0, -7*k), cur.to.AddDate(0, 0, -7*k)})
	}
	return cur, base
}

// Need is the first day Compute reads for a period ending on end.
func Need(period string, end time.Time) time.Time {
	_, base := windows(period, end)
	return base[len(base)-1].from
}

// Compute works out the period ending on `end` from the member's items. first is the day their
// history starts (earlier periods that start before it don't count as usual).
func Compute(period string, end time.Time, rows []home.Row, cs Classes, links Links, first string) Report {
	cur, base := windows(period, end)
	its := items(rows, cs, links)
	var usable []window
	for _, w := range base {
		if first != "" && w.from.Format("2006-01-02") >= first {
			usable = append(usable, w)
		}
	}
	r := Report{Period: period, From: cur.from.Format("2006-01-02"), To: cur.to.Format("2006-01-02"), Learning: len(usable) < minBase,
		Groups: []Line{}, Obligations: []Line{}, Budgets: []Line{}, Trend: []int64{}}
	step, totStep, newStep := int64(weekStep), int64(weekTotStep), int64(newWeek)
	if period == Month {
		step, totStep, newStep = monthStep, monthTotStep, newMonth
	}
	sum := func(w window, keep func(item) bool) (int64, int) {
		var t int64
		n := 0
		for _, it := range its {
			if w.has(it.date) && keep(it) {
				t += it.paise
				n++
			}
		}
		return t, n
	}
	usual := func(keep func(item) bool) int64 {
		if len(usable) < minBase {
			return 0
		}
		var xs []int64
		for _, w := range usable {
			t, _ := sum(w, keep)
			xs = append(xs, t)
		}
		return median(xs)
	}
	everyday := func(it item) bool { return it.class == Spend && it.budget == "" }
	oblig := func(it item) bool { return it.class == Obligation }
	r.SpendPaise, _ = sum(cur, everyday)
	r.UsualPaise = usual(everyday)
	r.ObligationPaise, _ = sum(cur, oblig)
	r.UsualObligationPaise = usual(oblig)
	for i := len(base) - 1; i >= 0; i-- {
		if first != "" && base[i].from.Format("2006-01-02") >= first {
			t, _ := sum(base[i], everyday)
			r.Trend = append(r.Trend, t)
		}
	}
	r.Trend = append(r.Trend, r.SpendPaise)
	switch {
	case r.Learning:
		r.Verdict = "learning"
	case r.SpendPaise >= ratio(r.UsualPaise, totalUp) && r.SpendPaise-r.UsualPaise >= totStep:
		r.Verdict = "up"
	case r.SpendPaise <= ratio(r.UsualPaise, totalDown) && r.UsualPaise-r.SpendPaise >= totStep/2:
		r.Verdict = "down"
	default:
		r.Verdict = "usual"
	}

	// Lines: every group with money this period or usually.
	groups := map[string]Class{}
	budgets := map[string]bool{}
	var accounts []string
	seenAcct := map[string]bool{}
	for _, it := range its {
		if !seenAcct[it.account] && it.account != "Expenses:Investments" {
			seenAcct[it.account] = true
			accounts = append(accounts, it.account)
		}
		if it.budget != "" {
			if cur.has(it.date) {
				budgets[it.budget] = true
			}
			continue
		}
		groups[it.group+"|"+string(it.class)] = it.class
	}
	for key, class := range groups {
		g := key[:len(key)-len(class)-1]
		keep := func(it item) bool { return it.group == g && it.class == class && it.budget == "" }
		l := Line{Group: g, Name: GroupName(g)}
		if g == "Expenses:Investments" {
			l.Name = "Investments and SIPs"
		}
		l.Paise, l.Payments = sum(cur, keep)
		l.UsualPaise = usual(keep)
		if l.Paise == 0 && l.UsualPaise == 0 {
			continue
		}
		if class == Spend && !r.Learning {
			switch {
			case l.UsualPaise == 0 && l.Paise >= newStep && l.Payments >= minPayments:
				l.Change = "new"
			case l.UsualPaise > 0 && l.Paise >= ratio(l.UsualPaise, upRatio) && l.Paise-l.UsualPaise >= step && l.Payments >= minPayments:
				l.Change = "up"
			case l.UsualPaise > 0 && l.Paise <= ratio(l.UsualPaise, downRatio) && l.UsualPaise-l.Paise >= step:
				l.Change = "down"
			}
		}
		l.Subs, l.Biggest = detail(its, cur, keep)
		if class == Obligation {
			r.Obligations = append(r.Obligations, l)
		} else {
			r.Groups = append(r.Groups, l)
		}
	}
	for b := range budgets {
		keep := func(it item) bool { return it.budget == b }
		l := Line{Group: b, Name: b}
		l.Paise, l.Payments = sum(cur, keep)
		l.Subs, l.Biggest = detail(its, cur, keep)
		r.BudgetPaise += l.Paise
		r.Budgets = append(r.Budgets, l)
	}
	for _, ls := range [][]Line{r.Groups, r.Obligations, r.Budgets} {
		sort.Slice(ls, func(i, j int) bool {
			if ls[i].Paise != ls[j].Paise {
				return ls[i].Paise > ls[j].Paise
			}
			return ls[i].Name < ls[j].Name
		})
	}
	r.Categories = Choices(cs, accounts)
	if r.Categories == nil {
		r.Categories = []CategoryChoice{}
	}
	return r
}

// detail: a line's sub-categories and its 3 biggest payments in the window.
func detail(its []item, w window, keep func(item) bool) ([]Sub, []Pay) {
	subs := map[string]int64{}
	var pays []Pay
	for _, it := range its {
		if !w.has(it.date) || !keep(it) {
			continue
		}
		subs[subName(it.account)] += it.paise
		pays = append(pays, Pay{Label: it.label, Paise: it.paise, Date: it.date, EntryID: it.entry})
	}
	var out []Sub
	if len(subs) > 1 {
		for n, p := range subs {
			out = append(out, Sub{Name: n, Paise: p})
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].Paise > out[j].Paise || out[i].Paise == out[j].Paise && out[i].Name < out[j].Name
		})
	}
	sort.SliceStable(pays, func(i, j int) bool { return pays[i].Paise > pays[j].Paise })
	if len(pays) > 3 {
		pays = pays[:3]
	}
	return out, pays
}

// ratio: p × f in paise, rounded down (integer arithmetic on tenths).
func ratio(p int64, f float64) int64 { return p * int64(f*10+0.5) / 10 }

func median(xs []int64) int64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]int64(nil), xs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// Inputs is what Compute needs for one member, read once and reused for several periods.
type Inputs struct {
	Rows    []home.Row
	Classes Classes
	Links   Links
	First   string // the member's first day with anything in History
}

// Read loads a member's History from `from` to `end` (paging through it), the household's classes
// and links, and when their history starts. sys sees every row; app runs as the member.
func Read(ctx context.Context, sys db.Q, app *pgxpool.Pool, hh, member int64, from, end time.Time) (Inputs, error) {
	var in Inputs
	var err error
	if in.Classes, err = LoadClasses(ctx, sys, hh); err != nil {
		return in, err
	}
	if in.Links, err = LoadLinks(ctx, sys, hh); err != nil {
		return in, err
	}
	err = db.AsMember(ctx, app, hh, member, func(tx pgx.Tx) error {
		var first *time.Time
		if err := tx.QueryRow(ctx, `SELECT min(entry_date) FROM journal_entry`).Scan(&first); err != nil {
			return err
		}
		if first != nil {
			in.First = first.Format("2006-01-02")
		}
		q := home.Query{BeforeDate: end.AddDate(0, 0, 1), Floor: from, Limit: home.MaxRows}
		for i := 0; i < 50; i++ {
			p, err := home.History(ctx, tx, q)
			if err != nil {
				return err
			}
			in.Rows = append(in.Rows, p.Rows...)
			if p.Next == "" {
				return nil
			}
			d, id, ok := home.ParseCursor(p.Next)
			if !ok {
				return nil
			}
			q.BeforeDate, q.BeforeID = d, id
		}
		return nil
	})
	return in, err
}
