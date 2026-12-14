package home

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/people"
)

// A payment card asks for a few slots: what it was (category), who it was for, who it was split
// with (only when shared) and which plan it belongs to (only when one is likely). Its chips are
// likely whole answers, ranked from how this payee was filed before, so one tap can fill several
// slots ("Groceries · Household"). Whatever a tap leaves open is asked next on the same card, one
// question at a time, and a slot the history is sure about is filled without asking.
//
// Fills is slot → value: category → "Expenses:Food:Dining"; for → me | family | shared |
// member:<id>; split → split option keys joined by "|" ("group:12", "person:Rohan|person:Priya");
// context → a plan id, or "none".
type Fills map[string]string

const (
	SlotCategory = "category"
	SlotFor      = "for"
	SlotSplit    = "split"
	SlotContext  = "context"
)

// Chip is one tap: everything in Fills is answered at once.
type Chip struct {
	Label   string  `json:"label"`
	Fills   Fills   `json:"fills"`
	P       float64 `json:"p,omitempty"`
	Primary bool    `json:"primary,omitempty"`
	// People: a Splitwise group's other members, so the split can leave some out.
	People []string `json:"people,omitempty"`
}

// Step asks one slot. The phone shows the first step, in slot order, whose slot is still open and
// whose When matches the answers so far.
type Step struct {
	Slot     string `json:"slot"`
	Question string `json:"question"`
	// When: the answers so far must have these values (for example split only when for = shared).
	When  Fills  `json:"when,omitempty"`
	Chips []Chip `json:"chips"`
	// More: the rest of the choices, behind "Other…".
	More []Chip `json:"more,omitempty"`
	// Sure: the history is sure of Chips[0], so it is filled without asking (and shown, so it can be changed).
	Sure bool `json:"sure,omitempty"`
	// Multi: several chips can be picked (people to split with), then Done.
	Multi bool `json:"multi,omitempty"`
	// Search: the phone offers a search of every category under the chips.
	Search bool `json:"search,omitempty"`
}

// MarshalJSON always sends chips as a list: an app reading null where it expects a list crashed
// (app 0.21.1, a split step with no people to offer).
func (s Step) MarshalJSON() ([]byte, error) {
	type plain Step
	if s.Chips == nil {
		s.Chips = []Chip{}
	}
	return json.Marshal(plain(s))
}

// Ask is how a payment card asks: the whole-answer chips first, then the steps for anything open.
type Ask struct {
	Slots []string `json:"slots"`
	// Filled: what is already settled before any tap (a filed payment's current answer).
	Filled   Fills  `json:"filled"`
	Question string `json:"question"`
	// Chips: likely whole answers, most likely first, never padded. Empty: start with the steps.
	Chips []Chip `json:"chips"`
	Steps []Step `json:"steps"`
	// P1: how likely the top answer is (0 for a payee never filed), for ordering cards.
	P1 float64 `json:"p1"`
	// By: "system1" when System 1's probabilities chose the chips (else the counting rules).
	By string `json:"by,omitempty"`
	// Auto: the slots System 1 filled without asking (stage C), shown as changeable steps.
	Auto []string `json:"auto,omitempty"`
	// Note: a line about the person on the other side ("Ravi owes you ₹5,000", "Ravi gave you
	// ₹5,100 at the wedding, Feb 2025"), shown under the question.
	Note string `json:"note,omitempty"`
}

// Past is one earlier filed answer for the same payee (newest first).
type Past struct {
	Category  string
	For       string // me | family | shared | member:<id>; "" when never said
	Split     string // split option keys joined by "|"
	SplitName string // the group's name, or the people
	ContextID int64
	AgeDays   float64
}

// ForCount: how often a category was for whom, across the household.
type ForCount struct {
	For string
	N   int
}

// Plan is a running plan a payment can be put in.
type Plan struct {
	ID     int64
	Name   string
	Starts string // YYYY-MM-DD, "" open
	Ends   string
}

// Chip rule thresholds.
const (
	sureMin    = 3    // answers needed before one answer can be "sure"
	sureP      = 0.8  // the top answer's share
	sureRatio  = 3.0  // and how far ahead of the second
	coverP     = 0.85 // show answers until together they cover this much
	minP       = 0.10 // never show an answer less likely than this
	maxChips   = 3
	halfLife   = 60.0 // days
	planMaxDay = 45   // a plan whose dates are this short counts its dates as a signal
)

type cand struct {
	fills Fills
	w     float64
	n     int
}

func weight(age float64) float64 {
	if age < 0 {
		age = 0
	}
	return math.Pow(0.5, age/halfLife)
}

func (f Fills) key(slots ...string) string {
	if len(slots) == 0 {
		slots = []string{SlotCategory, SlotFor, SlotSplit, SlotContext}
	}
	var b strings.Builder
	for _, s := range slots {
		b.WriteString(s + "=" + f[s] + ";")
	}
	return b.String()
}

// rank groups weighted values by key, most likely first.
func rank(list []cand) ([]cand, float64) {
	idx := map[string]int{}
	var out []cand
	total := 0.0
	for _, c := range list {
		total += c.w
		k := c.fills.key()
		if i, ok := idx[k]; ok {
			out[i].w += c.w
			out[i].n += c.n
			continue
		}
		idx[k] = len(out)
		out = append(out, cand{fills: c.fills, w: c.w, n: c.n})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].w > out[j].w })
	return out, total
}

// pick applies the chip rule to ranked candidates: one when sure, else up to 3 covering 85%.
func pick(ranked []cand, total float64, n int) (chips []cand, sure bool) {
	if len(ranked) == 0 || total <= 0 {
		return nil, false
	}
	p1 := ranked[0].w / total
	p2 := 0.0
	if len(ranked) > 1 {
		p2 = ranked[1].w / total
	}
	if n >= sureMin && p1 >= sureP && p1 >= sureRatio*p2 {
		return ranked[:1], true
	}
	cum := 0.0
	for i, c := range ranked {
		p := c.w / total
		if i > 0 && (p < minP || cum >= coverP) || i == maxChips {
			break
		}
		chips = append(chips, c)
		cum += p
	}
	return chips, false
}

// buildAsk works out the card's chips and steps for payment t.
func buildAsk(p capture.Proposal, t *Txn, env Env) Ask {
	spend := p.Direction == "debit"
	a := Ask{Slots: []string{SlotCategory}, Filled: Fills{}, Chips: []Chip{}, Steps: []Step{}}
	if spend {
		a.Slots = append(a.Slots, SlotFor, SlotSplit)
	}
	hist := env.History[p.ID]
	plans := likelyPlans(p, hist, env)
	if spend && len(plans) > 0 {
		a.Slots = append(a.Slots, SlotContext)
	}
	// The whole answers this payee was filed with before.
	list := histCands(hist, spend, plans, env)
	ranked, total := rank(list)
	if total > 0 {
		a.P1 = ranked[0].w / total
	}
	names := splitNames(hist)

	filed := p.Category != nil && p.Status != "pending"
	if filed {
		// A filed payment: what it is now is settled; the chips offer to keep it or switch to another usual answer.
		cur := Fills{SlotCategory: t.Category}
		if spend {
			cur[SlotFor] = t.For
			if t.For == "shared" {
				var keys []string
				if t.SplitGroupID != 0 {
					keys = append(keys, fmt.Sprintf("group:%d", t.SplitGroupID))
					names[fmt.Sprintf("group:%d", t.SplitGroupID)] = t.SplitGroup
				}
				for _, n := range t.SplitWith {
					keys = append(keys, "person:"+n)
				}
				if len(keys) > 0 {
					cur[SlotSplit] = strings.Join(keys, "|")
				}
			}
			if t.ContextID != 0 {
				cur[SlotContext] = strconv.FormatInt(t.ContextID, 10)
			}
		}
		a.Question = "Looks right?"
		a.Chips = append(a.Chips, Chip{Label: "Looks right", Fills: cur, Primary: true})
		for _, c := range ranked {
			if len(a.Chips) == maxChips || total == 0 || c.w/total < minP {
				break
			}
			if c.fills.key() != cur.key() {
				a.Chips = append(a.Chips, Chip{Label: chipLabel(c.fills, env, names, true), Fills: c.fills, P: round(c.w / total)})
			}
		}
	} else if d, ok := env.S1[p.ID]; ok && s1Ask(&a, d, ranked, env, names) {
		// System 1 gave the probabilities; Go checked every answer against the candidates.
	} else {
		chips, sure := pick(ranked, total, len(hist))
		switch {
		case sure:
			a.Question = "Same as usual?"
		case len(chips) > 0:
			a.Question = "Which was it?"
		}
		for i, c := range chips {
			label := chipLabel(c.fills, env, names, true)
			if sure {
				label = "Yes, " + label
			}
			a.Chips = append(a.Chips, Chip{Label: label, Fills: c.fills, P: round(c.w / total), Primary: i == 0})
		}
	}

	h, person := env.People[p.ID]
	if person {
		a.Note = personNote(p, h)
		if !filed {
			mergePersonChips(&a, p, h, spend, ranked, total, len(hist))
		}
	}

	// Step 1: what it was.
	cat := Step{Slot: SlotCategory, Question: "What was it?", Search: true}
	if !spend {
		cat.Question = "What was this money?"
	}
	cats := t.CategoryOptions
	{
		// History first, then the guess, then the rest of the usual list.
		seen := map[string]bool{}
		var order []Option
		addCat := func(name string) {
			if name == "" || seen[name] || !categorize.Pickable(name) {
				return
			}
			seen[name] = true
			order = append(order, Option{Key: name, Label: categorize.Label(name)})
		}
		catRanked, _ := rankSlot(list, SlotCategory)
		for _, c := range catRanked {
			addCat(c.fills[SlotCategory])
		}
		if p.Suggested != nil {
			addCat(*p.Suggested)
		}
		for _, o := range cats {
			addCat(o.Key)
		}
		if d, ok := env.S1[p.ID]; ok && len(d.Categories) > 0 && !filed {
			// System 1's order for the categories it was asked about; the rest keep theirs after them.
			sort.SliceStable(order, func(i, j int) bool { return d.Categories[order[i].Key] > d.Categories[order[j].Key] })
		}
		if person {
			// Money with a person: the loan and gift answers, first for a payee never filed before,
			// else after this payee's usual categories.
			po := personOptions(p, h, spend)
			at := 0
			if len(hist) > 0 {
				at = len(catRanked)
				if at > len(order) {
					at = len(order)
				}
			}
			var keep []Option
			for _, o := range order {
				dup := false
				for _, x := range po {
					dup = dup || x.Key == o.Key
				}
				if !dup {
					keep = append(keep, o)
				}
			}
			order = append(append(append([]Option{}, keep[:min(at, len(keep))]...), po...), keep[min(at, len(keep)):]...)
		}
		for i, o := range order {
			c := Chip{Label: o.Label, Fills: Fills{SlotCategory: o.Key}, Primary: i == 0 && (len(hist) > 0 || p.Suggested != nil)}
			if i < maxChips {
				cat.Chips = append(cat.Chips, c)
			} else if i < 8 {
				cat.More = append(cat.More, c)
			}
		}
	}
	a.Steps = append(a.Steps, cat)

	if spend && person {
		// A loan is the member's own and never part of a plan or a split: nothing more to ask.
		for _, k := range []string{h.LentKey, h.BorrowKey} {
			a.Steps = append(a.Steps,
				Step{Slot: SlotFor, Question: "Who was it for?", When: Fills{SlotCategory: k}, Sure: true,
					Chips: []Chip{{Label: "Just me", Fills: Fills{SlotFor: "me"}, Primary: true}}},
				Step{Slot: SlotContext, Question: "Part of a plan?", When: Fills{SlotCategory: k}, Sure: true,
					Chips: []Chip{{Label: "Not part of a plan", Fills: Fills{SlotContext: "none"}, Primary: true}}})
		}
	}
	if spend {
		a.Steps = append(a.Steps, forSteps(p, hist, list, cat, env)...)
		// "Split with who?" for each category it may be, from who the member splits that with.
		for _, c := range append(append([]Chip{}, cat.Chips...), cat.More...) {
			name := c.Fills[SlotCategory]
			var mh []Past
			for _, h := range hist {
				if h.Category == name {
					mh = append(mh, h)
				}
			}
			prior := env.SplitPrior[name]
			if len(prior) == 0 && len(mh) == 0 {
				continue
			}
			for k, v := range splitNames(prior) {
				if names[k] == "" {
					names[k] = v
				}
			}
			a.Steps = append(a.Steps, splitStep(mh, prior, env, names, Fills{SlotFor: "shared", SlotCategory: name}))
		}
		a.Steps = append(a.Steps, splitStep(hist, nil, env, names, Fills{SlotFor: "shared"}))
		if len(plans) > 0 {
			a.Steps = append(a.Steps, planStep(plans, hist))
		}
	}
	if a.Question == "" {
		a.Question = cat.Question
	}
	if d, ok := env.S1[p.ID]; ok && a.By == "system1" && !filed {
		s1AutoFill(&a, d, env, names)
	}
	return a
}

func round(p float64) float64 { return math.Round(p*100) / 100 }

// rankSlot ranks the candidates by one slot's value only (blank values dropped).
func rankSlot(list []cand, slot string, when ...Fills) ([]cand, float64) {
	var sub []cand
	for _, c := range list {
		if c.fills[slot] == "" {
			continue
		}
		if len(when) > 0 && !matches(c.fills, when[0]) {
			continue
		}
		sub = append(sub, cand{fills: Fills{slot: c.fills[slot]}, w: c.w, n: 1})
	}
	return rank(sub)
}

func matches(f, when Fills) bool {
	for k, v := range when {
		if f[k] != v {
			return false
		}
	}
	return true
}

func forLabel(key string, env Env) string {
	switch key {
	case "me":
		return "Just me"
	case "family":
		return "Household"
	case "shared":
		return "Split"
	}
	if id, err := strconv.ParseInt(strings.TrimPrefix(key, "member:"), 10, 64); err == nil {
		for _, m := range env.Members {
			if m.ID == id {
				return "For " + m.Call()
			}
		}
	}
	return ""
}

// forSteps: "Who was it for?", answered from this payee's history for the category picked, else
// from how the household usually answers for that category, else asked with the three usual choices.
func forSteps(p capture.Proposal, hist []Past, list []cand, cat Step, env Env) []Step {
	all := []Chip{}
	known := map[string]bool{}
	for _, k := range []string{"me", "family", "shared"} {
		all = append(all, Chip{Label: forLabel(k, env), Fills: Fills{SlotFor: k}})
		known[k] = true
	}
	for _, m := range env.Members {
		if m.ID != env.Me {
			k := fmt.Sprintf("member:%d", m.ID)
			all = append(all, Chip{Label: "For " + m.Call(), Fills: Fills{SlotFor: k}})
			known[k] = true
		}
	}
	build := func(ranked []cand, total float64, n int, when Fills) (Step, bool) {
		s := Step{Slot: SlotFor, Question: "Who was it for?", When: when}
		var kept []cand
		for _, c := range ranked {
			if known[c.fills[SlotFor]] {
				kept = append(kept, c)
			}
		}
		chips, sure := pick(kept, total, n)
		if len(chips) == 0 {
			return s, false
		}
		s.Sure = sure
		in := map[string]bool{}
		for i, c := range chips {
			k := c.fills[SlotFor]
			in[k] = true
			s.Chips = append(s.Chips, Chip{Label: forLabel(k, env), Fills: Fills{SlotFor: k}, P: round(c.w / total), Primary: i == 0})
		}
		for _, c := range all {
			if !in[c.Fills[SlotFor]] {
				s.More = append(s.More, c)
			}
		}
		return s, true
	}
	var out []Step
	seen := map[string]bool{}
	cats := append(append([]Chip{}, cat.Chips...), cat.More...)
	for _, c := range cats {
		name := c.Fills[SlotCategory]
		if seen[name] {
			continue
		}
		seen[name] = true
		when := Fills{SlotCategory: name}
		// This payee, this category.
		if r, total := rankSlot(list, SlotFor, when); total > 0 {
			n := 0
			for _, x := range r {
				n += x.n
			}
			if s, ok := build(r, total, n, when); ok {
				out = append(out, s)
				continue
			}
		}
		// The household, this category.
		if counts := env.ForPrior[name]; len(counts) > 0 {
			var l []cand
			n := 0
			for _, fc := range counts {
				l = append(l, cand{fills: Fills{SlotFor: fc.For}, w: float64(fc.N), n: fc.N})
				n += fc.N
			}
			r, total := rank(l)
			if s, ok := build(r, total, n, when); ok {
				out = append(out, s)
			}
		}
	}
	// Anything else: the three usual answers, members behind Other….
	def := Step{Slot: SlotFor, Question: "Who was it for?", Chips: all[:3], More: all[3:]}
	def.Chips = append([]Chip{}, def.Chips...)
	def.Chips[0].Primary = true
	return append(out, def)
}

// splitStep: "Split with who?". This payee's usual splits come first (counted double), then who the
// member usually splits this category with, each ranked by recency; then the household's people.
func splitStep(merchant, prior []Past, env Env, names map[string]string, when Fills) Step {
	s := Step{Slot: SlotSplit, Question: "Split with who?", When: when, Multi: true}
	seen := map[string]bool{}
	var list []cand
	n := 0
	for _, h := range merchant {
		if h.For == "shared" && h.Split != "" {
			list = append(list, cand{fills: Fills{SlotSplit: h.Split}, w: 2 * weight(h.AgeDays), n: 1})
			n++
		}
	}
	for _, h := range prior {
		if h.Split != "" {
			list = append(list, cand{fills: Fills{SlotSplit: h.Split}, w: weight(h.AgeDays), n: 1})
			n++
		}
	}
	ranked, total := rank(list)
	chips, sure := pick(ranked, total, n)
	if sure {
		s.Sure = true
	}
	for i, c := range chips {
		k := c.fills[SlotSplit]
		seen[k] = true
		s.Chips = append(s.Chips, Chip{Label: splitLabel(k, names), Fills: Fills{SlotSplit: k}, P: round(c.w / total), Primary: i == 0,
			People: groupPeople(env, k)})
	}
	// Then the household's own people (picking members should be one tap each), then the most used
	// group; everything else, and a search of every contact on the phone, is behind Other….
	members := map[string]bool{}
	for _, m := range env.Members {
		if m.ID != env.Me {
			members["person:"+strings.TrimSpace(m.Name)] = true
		}
	}
	groupShown := false
	for _, o := range SplitOptions(env) {
		if seen[o.Key] {
			continue
		}
		label := o.Label
		isGroup := strings.HasPrefix(o.Key, "group:")
		if isGroup {
			label = "Group: " + o.Label
		}
		c := Chip{Label: label, Fills: Fills{SlotSplit: o.Key}, People: groupPeople(env, o.Key)}
		if !sure && (members[o.Key] || isGroup && !groupShown) {
			groupShown = groupShown || isGroup
			s.Chips = append(s.Chips, c)
		} else {
			s.More = append(s.More, c)
		}
	}
	return s
}

// splitNames: what each split key is called, from the history ("group:12" → "Flat").
func splitNames(hist []Past) map[string]string {
	out := map[string]string{}
	for _, h := range hist {
		if h.Split != "" && h.SplitName != "" {
			out[h.Split] = h.SplitName
		}
	}
	return out
}

func splitLabel(key string, names map[string]string) string {
	if n := names[key]; n != "" {
		if strings.HasPrefix(key, "group:") {
			return "in " + n
		}
		return "with " + n
	}
	var people []string
	for _, k := range strings.Split(key, "|") {
		if strings.HasPrefix(k, "person:") {
			people = append(people, strings.TrimPrefix(k, "person:"))
		}
	}
	if len(people) > 0 {
		return "with " + strings.Join(people, ", ")
	}
	return "in a group"
}

// likelyPlans: running plans this payment probably belongs to: this payee went to it before, or the
// payment falls inside a short plan's dates (a trip, an event). A long-running plan is never guessed
// from dates alone, so it doesn't ask on every payment.
func likelyPlans(p capture.Proposal, hist []Past, env Env) []Plan {
	if p.Direction != "debit" {
		return nil
	}
	before := map[int64]bool{}
	for _, h := range hist {
		if h.ContextID != 0 {
			before[h.ContextID] = true
		}
	}
	day := p.OccurredAt.Format("2006-01-02")
	var out []Plan
	for _, pl := range env.Plans {
		short := false
		if pl.Starts != "" && pl.Ends != "" && pl.Starts <= day && day <= pl.Ends {
			s, e1 := time.Parse("2006-01-02", pl.Starts)
			e, e2 := time.Parse("2006-01-02", pl.Ends)
			short = e1 == nil && e2 == nil && e.Sub(s) <= planMaxDay*24*time.Hour
		}
		if before[pl.ID] || short || (p.ContextID != nil && *p.ContextID == pl.ID) {
			out = append(out, pl)
		}
		if len(out) == 2 {
			break
		}
	}
	return out
}

func planStep(plans []Plan, hist []Past) Step {
	s := Step{Slot: SlotContext, Question: "Part of a plan?"}
	in := map[int64]bool{}
	for _, pl := range plans {
		in[pl.ID] = true
	}
	var list []cand
	for _, h := range hist {
		v := "none"
		if h.ContextID != 0 && in[h.ContextID] {
			v = strconv.FormatInt(h.ContextID, 10)
		}
		list = append(list, cand{fills: Fills{SlotContext: v}, w: weight(h.AgeDays), n: 1})
	}
	ranked, total := rank(list)
	if _, sure := pick(ranked, total, len(list)); sure {
		s.Sure = true
		v := ranked[0].fills[SlotContext]
		label := "Not part of a plan"
		for _, pl := range plans {
			if strconv.FormatInt(pl.ID, 10) == v {
				label = pl.Name
			}
		}
		s.Chips = []Chip{{Label: label, Fills: Fills{SlotContext: v}, Primary: true}}
		return s
	}
	for i, pl := range plans {
		s.Chips = append(s.Chips, Chip{Label: pl.Name, Fills: Fills{SlotContext: strconv.FormatInt(pl.ID, 10)}, Primary: i == 0})
	}
	s.Chips = append(s.Chips, Chip{Label: "Not part of a plan", Fills: Fills{SlotContext: "none"}})
	return s
}

// chipLabel names every slot a chip fills ("Groceries · Household · Goa trip"). "Just me" is left
// out only when the category is named and nothing else says otherwise.
func chipLabel(f Fills, env Env, names map[string]string, short bool) string {
	var parts []string
	if c := f[SlotCategory]; c != "" {
		l := categorize.Label(c)
		if short {
			if i := strings.LastIndex(l, " · "); i >= 0 {
				l = l[i+len(" · "):]
			}
		}
		parts = append(parts, l)
	}
	switch v := f[SlotFor]; {
	case v == "shared":
		s := "split"
		if k := f[SlotSplit]; k != "" {
			s += " " + splitLabel(k, names)
		}
		parts = append(parts, s)
	case v == "me":
		if f[SlotCategory] == "" {
			parts = append(parts, "Just me")
		}
	case v != "":
		parts = append(parts, forLabel(v, env))
	}
	if v := f[SlotContext]; v != "" && v != "none" {
		for _, pl := range env.Plans {
			if strconv.FormatInt(pl.ID, 10) == v {
				parts = append(parts, pl.Name)
			}
		}
	}
	return strings.Join(parts, " · ")
}

// Next is what the card asks after the answers in f: the first open step, with any step the history
// is sure about filled on the way. It returns the answers with those filled, and nil when nothing
// is left to ask.
func (a Ask) Next(f Fills) (Fills, *Step) {
	out := Fills{}
	for k, v := range f {
		out[k] = v
	}
	for _, slot := range a.Slots {
		if out[slot] != "" {
			continue
		}
		var step *Step
		for i := range a.Steps {
			s := &a.Steps[i]
			if s.Slot == slot && matches(out, s.When) {
				step = s
				break
			}
		}
		if step == nil {
			continue // not asked for these answers (split when it isn't shared)
		}
		if step.Sure && len(step.Chips) > 0 {
			for k, v := range step.Chips[0].Fills {
				out[k] = v
			}
			continue
		}
		return out, step
	}
	return out, nil
}

// FillsLabel is the toast for what was filed: "Groceries · Household".
func FillsLabel(f Fills, env Env, hist []Past) string {
	return chipLabel(f, env, splitNames(hist), false)
}

// groupPeople: the other members of the Splitwise group a split key names, if it names one.
func groupPeople(env Env, key string) []string {
	for _, k := range strings.Split(key, "|") {
		if !strings.HasPrefix(k, "group:") {
			continue
		}
		for _, c := range env.Splitwise {
			if c.Kind == "group" && fmt.Sprintf("group:%d", c.ID) == k {
				return c.People
			}
		}
	}
	return nil
}

// personOptions: the loan and gift answers for a payment with a person, most likely first.
func personOptions(p capture.Proposal, h people.Hint, spend bool) []Option {
	first := strings.Fields(h.Person + " ")[0]
	var out []Option
	if spend {
		if h.OwePaise > 0 && p.AmountPaise <= h.OwePaise {
			out = append(out, Option{Key: h.BorrowKey, Label: "Paid " + first + " back"})
		}
		out = append(out, Option{Key: h.LentKey, Label: "Lent to " + first}, Option{Key: people.GiftsExpense, Label: "Gift to " + first})
		if h.Signal == "gift" {
			out[len(out)-1], out[len(out)-2] = out[len(out)-2], out[len(out)-1]
		}
		return out
	}
	if h.LentPaise > 0 && p.AmountPaise <= h.LentPaise {
		out = append(out, Option{Key: h.LentKey, Label: first + " paid back"})
	}
	out = append(out, Option{Key: h.BorrowKey, Label: "Borrowed from " + first}, Option{Key: people.GiftsIncome, Label: "Gift from " + first})
	if h.Signal == "gift" {
		out[len(out)-1], out[len(out)-2] = out[len(out)-2], out[len(out)-1]
	}
	return out
}

// mergePersonChips puts the loan answer a payment almost certainly is in front of the payee's usual
// answers: paying back an open loan (the amount fits what is open), or loan or gift words in what
// the payment said. Nothing is added on a guess alone, so a shop paid by a person's UPI ID still
// gets its usual chips.
func mergePersonChips(a *Ask, p capture.Proposal, h people.Hint, spend bool, ranked []cand, total float64, n int) {
	first := strings.Fields(h.Person + " ")[0]
	var c *Chip
	sure := false
	switch {
	case spend && h.OwePaise > 0 && p.AmountPaise <= h.OwePaise && h.Signal != "gift":
		c = &Chip{Label: "Paid " + first + " back", Fills: Fills{SlotCategory: h.BorrowKey, SlotFor: "me"}}
		sure = h.SplitwisePaise == 0
		a.Question = "Paying " + first + " back?"
	case !spend && h.LentPaise > 0 && p.AmountPaise <= h.LentPaise && h.Signal != "gift":
		c = &Chip{Label: first + " paid back", Fills: Fills{SlotCategory: h.LentKey}}
		// With a Splitwise balance too, it may be a settle-up: not sure.
		sure = h.SplitwisePaise == 0
		a.Question = first + " paying you back?"
	case h.Signal == "loan" && spend:
		c = &Chip{Label: "Lent to " + first, Fills: Fills{SlotCategory: h.LentKey, SlotFor: "me"}}
	case h.Signal == "loan":
		c = &Chip{Label: "Borrowed from " + first, Fills: Fills{SlotCategory: h.BorrowKey}}
	case h.Signal == "gift" && spend:
		c = &Chip{Label: "Gift to " + first, Fills: Fills{SlotCategory: people.GiftsExpense}}
	case h.Signal == "gift":
		c = &Chip{Label: "Gift from " + first, Fills: Fills{SlotCategory: people.GiftsIncome}}
	}
	if c == nil {
		return
	}
	if spend && contains(a.Slots, SlotContext) && c.Fills[SlotFor] == "me" {
		c.Fills[SlotContext] = "none"
	}
	c.Primary = true
	// The history agrees (or there is none): one chip. Otherwise it leads the usual ones.
	histSure := total > 0 && n >= sureMin && ranked[0].w/total >= sureP
	agrees := total > 0 && ranked[0].fills[SlotCategory] == c.Fills[SlotCategory]
	if (sure || h.Signal != "") && (total == 0 || agrees) || histSure && agrees {
		c.Label = "Yes, " + c.Label
		a.Chips = []Chip{*c}
		if a.Question == "" || a.Question == "Which was it?" || a.Question == "Same as usual?" {
			a.Question = "Is it this?"
		}
		return
	}
	out := []Chip{*c}
	for _, x := range a.Chips {
		if x.Fills[SlotCategory] == c.Fills[SlotCategory] || len(out) == maxChips {
			continue
		}
		x.Primary = false
		x.Label = strings.TrimPrefix(x.Label, "Yes, ")
		out = append(out, x)
	}
	a.Chips = out
	if a.Question == "" || a.Question == "Same as usual?" {
		a.Question = "Which was it?"
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// personNote: what is open with the person, or what they gave last (so a gift back can match it).
func personNote(p capture.Proposal, h people.Hint) string {
	first := strings.Fields(h.Person + " ")[0]
	switch {
	case h.LentPaise > 0:
		return first + " owes you " + Rupees(h.LentPaise) + " from loans"
	case h.OwePaise > 0:
		return "You owe " + first + " " + Rupees(h.OwePaise) + " from loans"
	case p.Direction == "debit" && h.TheyGave != "":
		return first + " gave you " + h.TheyGave
	}
	return ""
}
