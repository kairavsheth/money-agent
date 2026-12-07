package agent

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Filter picks transactions. Every field is optional; text fields match case-insensitively
// anywhere in the value.
type Filter struct {
	From     string `json:"from,omitempty"` // YYYY-MM-DD, inclusive
	To       string `json:"to,omitempty"`   // YYYY-MM-DD, inclusive
	Text     string `json:"text,omitempty"` // narration or merchant
	Category string `json:"category,omitempty"`
	Account  string `json:"account,omitempty"`
	Member   string `json:"member,omitempty"`
	Context  string `json:"context,omitempty"`
	Kind     string `json:"kind,omitempty"` // spend (default for sums) | income | transfer | refund | any
	// Whole rupees. Bounds for picking rows only: never a figure in an answer.
	MinRupees int64 `json:"min_rupees,omitempty"`
	MaxRupees int64 `json:"max_rupees,omitempty"`
}

// window turns the filter's dates into [from, to). Defaults: the 30 days up to today.
func (f Filter) window(today time.Time) (time.Time, time.Time, error) {
	to := today.AddDate(0, 0, 1)
	from := today.AddDate(0, 0, -29)
	if f.To != "" {
		t, err := time.ParseInLocation("2006-01-02", f.To, today.Location())
		if err != nil {
			return from, to, fmt.Errorf("to must be YYYY-MM-DD")
		}
		to = t.AddDate(0, 0, 1)
		if f.From == "" {
			from = to.AddDate(0, 0, -30)
		}
	}
	if f.From != "" {
		t, err := time.ParseInLocation("2006-01-02", f.From, today.Location())
		if err != nil {
			return from, to, fmt.Errorf("from must be YYYY-MM-DD")
		}
		from = t
	}
	if !from.Before(to) {
		return from, to, fmt.Errorf("from must be on or before to")
	}
	if to.Sub(from) > 3*366*24*time.Hour {
		return from, to, fmt.Errorf("a window is at most 3 years")
	}
	return from, to, nil
}

func has(v, want string) bool {
	return want == "" || strings.Contains(strings.ToLower(v), strings.ToLower(strings.TrimSpace(want)))
}

// match reports whether t passes the filter; kind "" means defaultKind.
func (f Filter) match(t Txn, defaultKind string) bool {
	kind := f.Kind
	if kind == "" {
		kind = defaultKind
	}
	if kind != "" && kind != "any" && t.Kind != kind {
		return false
	}
	if f.Text != "" && !has(t.Narration, f.Text) && !has(Merchant(t.Narration), f.Text) {
		return false
	}
	if !has(t.Category, f.Category) || !has(t.Account, f.Account) || !has(t.Member, f.Member) {
		return false
	}
	if f.Context != "" {
		ok := false
		for _, c := range t.Contexts {
			if has(c, f.Context) {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	if f.MinRupees > 0 && t.AmountPaise < f.MinRupees*100 {
		return false
	}
	if f.MaxRupees > 0 && t.AmountPaise > f.MaxRupees*100 {
		return false
	}
	return true
}

func pick(txns []Txn, f Filter, from, to time.Time, defaultKind string) []Txn {
	var out []Txn
	for _, t := range txns {
		if t.Date.Before(from) || !t.Date.Before(to) {
			continue
		}
		if f.match(t, defaultKind) {
			out = append(out, t)
		}
	}
	return out
}

// Row is one transaction in a tool result.
type Row struct {
	EntryID  int64    `json:"entry_id"`
	Date     string   `json:"date"`
	What     string   `json:"what"`
	Amount   string   `json:"amount"`
	Kind     string   `json:"kind"`
	Category string   `json:"category,omitempty"`
	Account  string   `json:"account,omitempty"`
	Member   string   `json:"spent_by,omitempty"`
	Contexts []string `json:"contexts,omitempty"`
}

func rowOf(t Txn) Row {
	return Row{EntryID: t.EntryID, Date: t.Date.Format("2006-01-02"), What: t.Narration, Amount: Rupees(t.AmountPaise),
		Kind: t.Kind, Category: Short(t.Category), Account: Short(t.Account), Member: t.Member, Contexts: t.Contexts}
}

// Found is find_transactions' result.
type Found struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Count   int    `json:"count"`
	Total   string `json:"total"`
	Showing int    `json:"showing"`
	Rows    []Row  `json:"rows"`
}

// Find lists matching transactions, newest or largest first.
func Find(txns []Txn, f Filter, from, to time.Time, sortBy string, limit int) Found {
	sel := pick(txns, f, from, to, "any")
	if sortBy == "largest" {
		sort.SliceStable(sel, func(i, j int) bool { return sel[i].AmountPaise > sel[j].AmountPaise })
	} else {
		sort.SliceStable(sel, func(i, j int) bool {
			if !sel[i].Date.Equal(sel[j].Date) {
				return sel[i].Date.After(sel[j].Date)
			}
			return sel[i].EntryID > sel[j].EntryID
		})
	}
	var total int64
	for _, t := range sel {
		total += signed(t)
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	out := Found{From: from.Format("2006-01-02"), To: to.AddDate(0, 0, -1).Format("2006-01-02"), Count: len(sel), Total: Rupees(total), Rows: []Row{}}
	for i, t := range sel {
		if i == limit {
			break
		}
		out.Rows = append(out.Rows, rowOf(t))
	}
	out.Showing = len(out.Rows)
	return out
}

// signed: spending counts up, refunds and income count down, transfers count as moved.
func signed(t Txn) int64 {
	if t.Kind == "refund" {
		return -t.AmountPaise
	}
	return t.AmountPaise
}

// Group keys.
var groupBys = []string{"category", "merchant", "account", "member", "context", "month", "week", "day", "kind"}

func keyOf(t Txn, by string) []string {
	switch by {
	case "category":
		if t.Category == "" {
			return []string{"(transfer)"}
		}
		return []string{Short(t.Category)}
	case "merchant":
		return []string{Merchant(t.Narration)}
	case "account":
		return []string{Short(t.Account)}
	case "member":
		if t.Member == "" {
			return []string{"(not known)"}
		}
		return []string{t.Member}
	case "context":
		if len(t.Contexts) == 0 {
			return []string{"(none)"}
		}
		return t.Contexts
	case "month":
		return []string{t.Date.Format("2006-01")}
	case "week":
		d := t.Date.AddDate(0, 0, -((int(t.Date.Weekday()) + 6) % 7))
		return []string{"week of " + d.Format("2006-01-02")}
	case "day":
		return []string{t.Date.Format("2006-01-02")}
	case "kind":
		return []string{t.Kind}
	}
	return []string{"all"}
}

// Group is one line of a summary.
type Group struct {
	Key     string  `json:"key"`
	Total   string  `json:"total"`
	Count   int     `json:"count"`
	Share   string  `json:"share,omitempty"` // of the overall total
	EntryID []int64 `json:"sample_entry_ids,omitempty"`
	paise   int64
}

// Summary is summarize_spending's result.
type Summary struct {
	From    string  `json:"from"`
	To      string  `json:"to"`
	Kind    string  `json:"kind"`
	Total   string  `json:"total"`
	Count   int     `json:"count"`
	Days    int     `json:"days"`
	PerDay  string  `json:"average_per_day"`
	GroupBy string  `json:"group_by,omitempty"`
	Groups  []Group `json:"groups,omitempty"`
	Others  string  `json:"others_total,omitempty"`
}

// Summarize totals matching transactions, optionally grouped (largest first, top N).
func Summarize(txns []Txn, f Filter, from, to time.Time, by string, top int) Summary {
	kind := f.Kind
	if kind == "" {
		kind = "spend"
	}
	sel := pick(txns, f, from, to, "spend")
	if kind == "spend" && f.Kind == "" {
		// Refunds come off spending.
		g := f
		g.Kind = "refund"
		sel = append(sel, pick(txns, g, from, to, "refund")...)
	}
	days := int(to.Sub(from).Hours()/24 + 0.5)
	var total int64
	groups := map[string]*Group{}
	for _, t := range sel {
		v := signed(t)
		total += v
		if by == "" {
			continue
		}
		for _, k := range keyOf(t, by) {
			g := groups[k]
			if g == nil {
				g = &Group{Key: k}
				groups[k] = g
			}
			g.paise += v
			g.Count++
			if len(g.EntryID) < 3 {
				g.EntryID = append(g.EntryID, t.EntryID)
			}
		}
	}
	out := Summary{From: from.Format("2006-01-02"), To: to.AddDate(0, 0, -1).Format("2006-01-02"), Kind: kind,
		Total: Rupees(total), Count: len(sel), Days: days, GroupBy: by}
	if days > 0 {
		out.PerDay = Rupees(total / int64(days))
	}
	if by == "" {
		return out
	}
	list := make([]*Group, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool {
		if by == "month" || by == "week" || by == "day" {
			return list[i].Key < list[j].Key
		}
		if list[i].paise != list[j].paise {
			return list[i].paise > list[j].paise
		}
		return list[i].Key < list[j].Key
	})
	if top <= 0 || top > 40 {
		top = 15
	}
	var others int64
	for i, g := range list {
		if i >= top {
			others += g.paise
			continue
		}
		g.Total = Rupees(g.paise)
		if total > 0 && by != "context" {
			g.Share = fmt.Sprintf("%d%%", (g.paise*100+total/2)/total)
		}
		out.Groups = append(out.Groups, *g)
	}
	if others != 0 {
		out.Others = Rupees(others)
	}
	return out
}

// Change is one line of a comparison.
type Change struct {
	Key    string `json:"key"`
	A      string `json:"a"`
	B      string `json:"b"`
	Change string `json:"change"` // b minus a
	Pct    string `json:"pct_change,omitempty"`
	diff   int64
}

// Comparison is compare_periods' result: period A against period B.
type Comparison struct {
	A       string   `json:"period_a"`
	B       string   `json:"period_b"`
	TotalA  string   `json:"total_a"`
	TotalB  string   `json:"total_b"`
	Change  string   `json:"change"`
	Pct     string   `json:"pct_change,omitempty"`
	GroupBy string   `json:"group_by,omitempty"`
	Lines   []Change `json:"biggest_changes,omitempty"`
}

func pct(a, b int64) string {
	if a == 0 {
		return ""
	}
	d := (b - a) * 100
	if d >= 0 {
		return fmt.Sprintf("+%d%%", (d+a/2)/a)
	}
	return fmt.Sprintf("-%d%%", (-d+a/2)/a)
}

func change(d int64) string {
	if d > 0 {
		return "+" + Rupees(d)
	}
	return Rupees(d)
}

// Compare sums both periods with the same filter, and the groups that moved most.
func Compare(txns []Txn, f Filter, aFrom, aTo, bFrom, bTo time.Time, by string, top int) Comparison {
	sa := Summarize(txns, f, aFrom, aTo, by, 1000)
	sb := Summarize(txns, f, bFrom, bTo, by, 1000)
	ta, tb := sumGroups(txns, f, aFrom, aTo), sumGroups(txns, f, bFrom, bTo)
	out := Comparison{A: sa.From + " to " + sa.To, B: sb.From + " to " + sb.To, TotalA: sa.Total, TotalB: sb.Total,
		Change: change(tb - ta), Pct: pct(ta, tb), GroupBy: by}
	if by == "" {
		return out
	}
	ga, gb := map[string]int64{}, map[string]int64{}
	for _, g := range sa.Groups {
		ga[g.Key] = g.paise
	}
	for _, g := range sb.Groups {
		gb[g.Key] = g.paise
	}
	keys := map[string]bool{}
	for k := range ga {
		keys[k] = true
	}
	for k := range gb {
		keys[k] = true
	}
	var lines []Change
	for k := range keys {
		a, b := ga[k], gb[k]
		if a == b {
			continue
		}
		lines = append(lines, Change{Key: k, A: Rupees(a), B: Rupees(b), Change: change(b - a), Pct: pct(a, b), diff: b - a})
	}
	sort.Slice(lines, func(i, j int) bool {
		di, dj := abs(lines[i].diff), abs(lines[j].diff)
		if di != dj {
			return di > dj
		}
		return lines[i].Key < lines[j].Key
	})
	if top <= 0 || top > 30 {
		top = 10
	}
	if len(lines) > top {
		lines = lines[:top]
	}
	out.Lines = lines
	return out
}

func sumGroups(txns []Txn, f Filter, from, to time.Time) int64 {
	var total int64
	sel := pick(txns, f, from, to, "spend")
	if f.Kind == "" {
		g := f
		g.Kind = "refund"
		sel = append(sel, pick(txns, g, from, to, "refund")...)
	}
	for _, t := range sel {
		total += signed(t)
	}
	return total
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
