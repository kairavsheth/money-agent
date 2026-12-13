package home

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/categorize"
)

// System 1 (backend/system1, Kairav 2026-12-11) runs a decision model ahead of time on each new
// payment and stores what it thinks: how likely each whole answer is, how likely each category is,
// and whether the payment is like the member's other open payments at the same payee. Home turns
// that into chips here. The model only ever returns probabilities over the ids it was given: every
// answer is checked against the candidates the history offers now, unknown ones are dropped, and
// every label and figure is Go's.

// S1Payment is one payment's stored System 1 decision.
type S1Payment struct {
	Model string
	// Answers: whole answers with their probability, most likely first.
	Answers []S1Answer
	// Categories: category account name -> probability.
	Categories map[string]float64
	// Group names the look-alike set (the payee); Same is how likely this payment is like the others.
	Group string
	Same  float64
}

type S1Answer struct {
	Fills Fills   `json:"fills"`
	P     float64 `json:"p"`
}

// System 1 chip rule: one chip when the top answer is at least S1Sure, else up to three answers of
// at least minP that together cover coverP. Look-alikes group when every one of them is at least
// S1Same like the others and shares the same top answer with at least S1GroupP.
const (
	S1Sure   = 0.85
	S1Same   = 0.6
	S1GroupP = 0.5
)

// Candidates are the whole answers System 1 is asked to choose between for a payment, most likely
// first by the counting rules (n is how many filed answers each stands for), and the categories.
func Candidates(p capture.Proposal, env Env) (answers []S1Answer, counts []int, cats []Option) {
	spend := p.Direction == "debit"
	hist := env.History[p.ID]
	plans := likelyPlans(p, hist, env)
	list := histCands(hist, spend, plans, env)
	ranked, total := rank(list)
	for i, c := range ranked {
		if i == 8 {
			break
		}
		answers = append(answers, S1Answer{Fills: c.fills, P: round(c.w / total)})
		counts = append(counts, c.n)
	}
	seen := map[string]bool{}
	add := func(name string) {
		if name == "" || seen[name] || !categorize.Pickable(name) || len(cats) == 12 {
			return
		}
		seen[name] = true
		cats = append(cats, Option{Key: name, Label: categorize.Label(name)})
	}
	catRanked, _ := rankSlot(list, SlotCategory)
	for _, c := range catRanked {
		add(c.fills[SlotCategory])
	}
	if p.Suggested != nil {
		add(*p.Suggested)
	}
	for _, c := range env.Categories {
		add(c)
	}
	return answers, counts, cats
}

// histCands: the payee's earlier answers as whole answers, weighted by age.
func histCands(hist []Past, spend bool, plans []Plan, env Env) []cand {
	active := map[int64]bool{}
	for _, pl := range env.Plans {
		active[pl.ID] = true
	}
	var list []cand
	for _, h := range hist {
		f := Fills{SlotCategory: h.Category}
		if spend {
			if h.For != "" {
				f[SlotFor] = h.For
			}
			if h.For == "shared" && h.Split != "" {
				f[SlotSplit] = h.Split
			}
			if h.ContextID != 0 && active[h.ContextID] && len(plans) > 0 {
				f[SlotContext] = strconv.FormatInt(h.ContextID, 10)
			}
		}
		list = append(list, cand{fills: f, w: weight(h.AgeDays), n: 1})
	}
	return list
}

// s1Ask puts System 1's chips on a's question. It answers false (and leaves a alone) when none of
// the stored answers is still a candidate, so the rules decide.
func s1Ask(a *Ask, d S1Payment, ranked []cand, env Env, names map[string]string) bool {
	known := map[string]bool{}
	for _, c := range ranked {
		known[c.fills.key()] = true
	}
	var ok []S1Answer
	for _, x := range d.Answers {
		if validS1Fills(x.Fills, known) {
			ok = append(ok, x)
		}
	}
	if len(ok) == 0 {
		return false
	}
	sort.SliceStable(ok, func(i, j int) bool { return ok[i].P > ok[j].P })
	a.P1 = ok[0].P
	sure := ok[0].P >= S1Sure
	usual := known[ok[0].Fills.key()]
	switch {
	case sure && usual:
		a.Question = "Same as usual?"
	case sure:
		a.Question = "Was it this?"
	default:
		a.Question = "Which was it?"
	}
	cum := 0.0
	for i, x := range ok {
		if i == maxChips || (i > 0 && (sure || x.P < minP || cum >= coverP)) {
			break
		}
		label := chipLabel(x.Fills, env, names, true)
		if sure {
			label = "Yes, " + label
		}
		a.Chips = append(a.Chips, Chip{Label: label, Fills: x.Fills, P: round(x.P), Primary: i == 0})
		cum += x.P
	}
	a.By = "system1"
	return true
}

// validS1Fills: a whole answer the history offers now, or (for a payee with too little history) a
// category on its own that can be picked.
func validS1Fills(f Fills, known map[string]bool) bool {
	if len(f) == 0 {
		return false
	}
	if known[f.key()] {
		return true
	}
	cat := f[SlotCategory]
	if len(f) != 1 || cat == "" || !categorize.Pickable(cat) {
		return false
	}
	return true
}

// groupLookAlikes turns open payments at the same payee that System 1 says are alike into one card
// with one tap for all of them. Go checks the grouping: every payment in it must have a stored
// decision, be like the others (Same), and share the same top answer. A group the member split up
// stays as single cards.
func groupLookAlikes(cards []Card, props []capture.Proposal, env Env) []Card {
	if len(env.S1) == 0 {
		return cards
	}
	byID := map[int64]capture.Proposal{}
	for _, p := range props {
		byID[p.ID] = p
	}
	type member struct {
		idx int
		top S1Answer
	}
	groups := map[string][]member{}
	var order []string
	for i, c := range cards {
		if c.Kind != "new_spend" || c.Txn == nil || c.Txn.Ask == nil || !c.Txn.Editable || c.Txn.Ask.By != "system1" {
			continue
		}
		p, ok := byID[c.Txn.ProposalID]
		if !ok || p.Status != "pending" {
			continue
		}
		if _, person := env.People[p.ID]; person {
			continue
		}
		d, ok := env.S1[p.ID]
		if !ok || d.Group == "" || d.Same < S1Same || len(c.Txn.Ask.Chips) == 0 {
			continue
		}
		top := S1Answer{Fills: c.Txn.Ask.Chips[0].Fills, P: c.Txn.Ask.Chips[0].P}
		if top.P < S1GroupP {
			continue
		}
		k := p.Direction + "|" + d.Group
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], member{i, top})
	}
	drop := map[int]bool{}
	var add []Card
	for _, k := range order {
		ms := groups[k]
		if len(ms) < 2 {
			continue
		}
		same := true
		for _, m := range ms[1:] {
			same = same && m.top.Fills.key() == ms[0].top.Fills.key()
		}
		if !same {
			continue
		}
		var list []Card
		for _, m := range ms {
			list = append(list, cards[m.idx])
		}
		g := groupCard(list, ms[0].top.Fills, env)
		if env.NoGroup[g.ID] {
			continue
		}
		for _, m := range ms {
			drop[m.idx] = true
		}
		add = append(add, g)
	}
	if len(add) == 0 {
		return cards
	}
	out := make([]Card, 0, len(cards))
	placed := false
	for i, c := range cards {
		if drop[i] {
			if !placed {
				out = append(out, add...) // where the first of them was
				placed = true
			}
			continue
		}
		out = append(out, c)
	}
	return out
}

// GroupCardID names a look-alike group by its payments.
func GroupCardID(ids []int64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.FormatInt(id, 10)
	}
	return "g:" + strings.Join(s, "-")
}

func groupCard(list []Card, fills Fills, env Env) Card {
	sort.SliceStable(list, func(i, j int) bool { return list[i].At.After(list[j].At) })
	var ids []int64
	var total int64
	var items []BlockItem
	var at time.Time
	for _, c := range list {
		ids = append(ids, c.Txn.ProposalID)
		total += c.Txn.AmountPaise
		amt := c.Txn.AmountPaise
		items = append(items, BlockItem{Label: c.Txn.Merchant, Paise: &amt, Date: c.At.Format("2006-01-02"), ProposalID: c.Txn.ProposalID})
		if c.At.After(at) {
			at = c.At
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	label := chipLabel(fills, env, nil, true)
	merchant := list[0].Txn.Merchant
	id := GroupCardID(ids)
	c := Card{ID: id, Kind: "payment_group", Tag: list[0].Tag, At: at, rank: list[0].rank,
		Title: fmt.Sprintf("%d payments at %s", len(list), merchant)}
	if list[0].Txn.Direction == "credit" {
		c.Title = fmt.Sprintf("%d payments from %s", len(list), merchant)
	}
	c.Body = "They all look like " + label + "."
	c.Blocks = []Block{{Type: "amounts", Items: []BlockItem{Paise("Together", total)}}, {Type: "rows", Items: items}}
	c.Actions = []Action{
		{Label: "Yes, all " + label, Primary: true, Type: Call, Method: "POST", Path: "/proposals/group/file",
			Body: map[string]any{"ids": ids, "fills": fills}, Done: fmt.Sprintf("Filed %d payments as %s", len(ids), label), Clears: true},
		{Label: "One at a time", Type: Call, Method: "POST", Path: "/proposals/group/split",
			Body: map[string]any{"ids": ids}, Done: "Showing them one by one", Clears: true},
	}
	c.Reply = &Reply{Method: "POST", Path: "/proposals/group/reply?ids=" + strings.TrimPrefix(strings.ReplaceAll(id, "-", ","), "g:"),
		Placeholder: "Or say it for all of them"}
	c.urgency = float64(total) * 0.5
	return c
}

// S1Auto: how sure System 1 must be of one slot's answer to fill it without asking, in a slot
// whose sure answers have proved right (Env.S1Trust).
const S1Auto = 0.95

// SlotAnswer is the most likely value of one slot and how likely it is.
type SlotAnswer struct {
	Value string
	P     float64
}

// SlotMarginals adds up the whole answers' probabilities slot by slot: for each slot, its most
// likely value. A slot an answer leaves out counts as not known for that answer.
func SlotMarginals(d S1Payment) map[string]SlotAnswer {
	sum := map[string]map[string]float64{}
	for _, a := range d.Answers {
		for slot, v := range a.Fills {
			if sum[slot] == nil {
				sum[slot] = map[string]float64{}
			}
			sum[slot][v] += a.P
		}
	}
	for name, p := range d.Categories {
		if sum[SlotCategory] == nil {
			sum[SlotCategory] = map[string]float64{}
		}
		// The category question is asked on its own: take whichever says more.
		if p > sum[SlotCategory][name] {
			sum[SlotCategory][name] = p
		}
	}
	out := map[string]SlotAnswer{}
	for slot, vs := range sum {
		best := SlotAnswer{}
		for v, p := range vs {
			if p > best.P || p == best.P && v < best.Value {
				best = SlotAnswer{v, p}
			}
		}
		out[slot] = best
	}
	return out
}

// s1AutoFill fills the trusted slots System 1 is sure of: each becomes a sure step (filled without
// asking and shown, so it can be changed), and the whole-answer chips that disagree with it go.
// Filing still waits for the member's tap.
func s1AutoFill(a *Ask, d S1Payment, env Env, names map[string]string) {
	if len(env.S1Trust) == 0 {
		return
	}
	auto := Fills{}
	marg := SlotMarginals(d)
	for _, slot := range a.Slots {
		m, ok := marg[slot]
		if !ok || !env.S1Trust[slot] || m.P < S1Auto {
			continue
		}
		if slot == SlotCategory && !categorize.Pickable(m.Value) {
			continue
		}
		auto[slot] = m.Value
	}
	if len(auto) == 0 {
		return
	}
	var keep []Chip
	for _, c := range a.Chips {
		agree := true
		for slot, v := range auto {
			if have, ok := c.Fills[slot]; ok && have != v {
				agree = false
			}
		}
		if agree {
			keep = append(keep, c)
		}
	}
	if len(keep) > 0 {
		keep[0].Primary = true
	}
	a.Chips = append([]Chip{}, keep...)
	var steps []Step
	for _, slot := range a.Slots {
		v, ok := auto[slot]
		if !ok {
			continue
		}
		f := Fills{slot: v}
		steps = append(steps, Step{Slot: slot, Question: "Filled for you", Sure: true,
			Chips: []Chip{{Label: chipLabel(f, env, names, false), Fills: f, P: round(marg[slot].P), Primary: true}}})
	}
	a.Steps = append(steps, a.Steps...)
	for _, slot := range a.Slots {
		if _, ok := auto[slot]; ok {
			a.Auto = append(a.Auto, slot)
		}
	}
}
