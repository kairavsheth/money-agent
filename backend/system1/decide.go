package system1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Task is the router task every System 1 decision runs as.
const Task = "s1_decide"

// Models runs router calls (*router.Router).
type Models interface {
	Run(ctx context.Context, c router.Call) (*router.Result, error)
}

// Engine runs System 1. Sys is the owner pool: assoc, s1_decision and s1_order are not visible to
// member connections.
type Engine struct {
	Sys    *pgxpool.Pool
	Models Models // nil: nothing is decided and the rules run everywhere
	Log    *slog.Logger
	Now    func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) log() *slog.Logger {
	if e.Log != nil {
		return e.Log
	}
	return slog.Default()
}

// PaymentIn is one pending payment to decide, with the candidates Go offers (home.Candidates).
type PaymentIn struct {
	HouseholdID, MemberID, ProposalID int64
	Answers                           []home.S1Answer // the counting rules' whole answers, most likely first
	Counts                            []int           // how many filed answers each stands for
	Categories                        []home.Option
	// Label names a whole answer the way the card would ("Dining · split with Rohan").
	Label func(home.Fills) string
	// Names: labels for graph ids that aren't categories: "for:member:3" → "Dad", "plan:12" →
	// "Goa trip", "group:5" → "Flat".
	Names map[string]string
	Plans []home.Plan
	// External: a payment from before an external backfill run; the backfill processor decides it
	// (package external) instead of a model, and it waits until it has.
	External bool
}

type payment struct {
	merchant, name, direction string
	amount                    int64
	at                        time.Time
	place, account            *int64
	member                    int64
}

// lookAlike is another open payment of the same member at the same payee.
type lookAlike struct {
	ID     int64
	Amount int64
	At     time.Time
}

// candidates is what each question's option ids stand for, stored with the decision.
type candidates struct {
	Answers    map[string]home.Fills `json:"answers"`
	Categories map[string]string     `json:"categories,omitempty"`
	Group      string                `json:"group,omitempty"`
	LookAlikes []int64               `json:"look_alikes,omitempty"`
}

// ErrNoModel: System 1 has no model configured; the rules decide.
var ErrNoModel = errors.New("system1: no model configured")

// DecidePayment builds the payment's state from the graph, asks the decision model and logs the
// decision. When every model fails it logs a decision with no model, and the rules decide.
func (e *Engine) DecidePayment(ctx context.Context, in PaymentIn) error {
	if e.Models == nil {
		return ErrNoModel
	}
	now := e.now()
	var p payment
	err := e.Sys.QueryRow(ctx, `SELECT COALESCE(merchant_key, ''), COALESCE(counterparty, ''), direction, amount_paise,
			COALESCE(occurred_at, occurred_on::timestamptz), place_id, registry_id, COALESCE(member_id, 0)
		FROM txn_proposal WHERE household_id = $1 AND id = $2`, in.HouseholdID, in.ProposalID).
		Scan(&p.merchant, &p.name, &p.direction, &p.amount, &p.at, &p.place, &p.account, &p.member)
	if err != nil {
		return err
	}
	var alikes []lookAlike
	if p.merchant != "" {
		rows, err := e.Sys.Query(ctx, `SELECT id, amount_paise, COALESCE(occurred_at, occurred_on::timestamptz) FROM txn_proposal
			WHERE household_id = $1 AND member_id = $2 AND merchant_key = $3 AND direction = $4 AND status = 'pending' AND id <> $5
			  AND created_at > $6::timestamptz - interval '30 days'
			ORDER BY id DESC LIMIT 10`, in.HouseholdID, in.MemberID, p.merchant, p.direction, in.ProposalID, now)
		if err != nil {
			return err
		}
		alikes, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (lookAlike, error) {
			var l lookAlike
			err := r.Scan(&l.ID, &l.Amount, &l.At)
			return l, err
		})
		if err != nil {
			return err
		}
	}

	nodes := []Node{}
	if p.merchant != "" {
		nodes = append(nodes, Node{"merchant", p.merchant})
	}
	if p.place != nil {
		nodes = append(nodes, Node{"place", strconv.FormatInt(*p.place, 10)})
	}
	edges, err := Edges(ctx, e.Sys, in.HouseholdID, nodes, now)
	if err != nil {
		return err
	}
	var sims []Similar
	if p.merchant != "" && !Filed(edges, p.merchant) {
		sims = e.similar(ctx, in.HouseholdID, in.MemberID, p.merchant, p.name)
		var more []Node
		for _, s := range sims {
			more = append(more, Node{"merchant", s.MerchantKey})
		}
		se, err := Edges(ctx, e.Sys, in.HouseholdID, more, now)
		if err != nil {
			return err
		}
		edges = append(edges, se...)
	}
	// People on the candidate splits: which groups they're usually split in.
	var people []Node
	for _, a := range in.Answers {
		for _, k := range strings.Split(a.Fills[home.SlotSplit], "|") {
			if n, ok := strings.CutPrefix(k, "person:"); ok {
				people = append(people, Node{"person", n})
			}
		}
	}
	pe, err := Edges(ctx, e.Sys, in.HouseholdID, people, now)
	if err != nil {
		return err
	}
	edges = append(edges, pe...)
	merchantNames, err := e.merchantNames(ctx, in.HouseholdID, edges)
	if err != nil {
		return err
	}
	catNames, err := e.categoryNames(ctx, edges)
	if err != nil {
		return err
	}

	// The candidates: the history's whole answers, or for a payee with none, its likely categories.
	answers := in.Answers
	if len(answers) == 0 {
		for i, c := range in.Categories {
			if i == 6 {
				break
			}
			answers = append(answers, home.S1Answer{Fills: home.Fills{home.SlotCategory: c.Key}})
		}
		for _, s := range sims {
			for _, ed := range edges {
				if ed.SrcID == s.MerchantKey && ed.DstType == "category" {
					if name := catNames[ed.DstID]; name != "" && categorize.Pickable(name) && !hasCategory(answers, name) {
						answers = append(answers, home.S1Answer{Fills: home.Fills{home.SlotCategory: name}})
					}
				}
			}
		}
	}
	// Stage D: a category the agent noted for this payee is one of the answers too.
	for _, ed := range edges {
		if ed.SrcType == "merchant" && ed.SrcID == p.merchant && ed.Rel == "note" && ed.DstType == "category" {
			if name := catNames[ed.DstID]; name != "" && categorize.Pickable(name) && !hasCategory(answers, name) && !hasWhole(answers, name) {
				answers = append(answers, home.S1Answer{Fills: home.Fills{home.SlotCategory: name}})
			}
		}
	}
	if len(answers) == 0 {
		return nil // nothing to choose between: the card asks with its steps
	}
	cand := candidates{Answers: map[string]home.Fills{}, Categories: map[string]string{}}
	label := in.Label
	if label == nil {
		label = func(f home.Fills) string { return categorize.Label(f[home.SlotCategory]) }
	}
	ansOpts := []router.Option{}
	for i, a := range answers {
		id := fmt.Sprintf("a%d", i)
		cand.Answers[id] = a.Fills
		desc := label(a.Fills)
		if i < len(in.Counts) && in.Counts[i] > 0 {
			desc += fmt.Sprintf(" (this payee was filed this way %d times)", in.Counts[i])
		}
		ansOpts = append(ansOpts, router.Option{ID: id, Desc: desc})
	}
	ansOpts = append(ansOpts, router.Option{ID: "other", Desc: "Something not listed: a different category, person, split or plan this time"})
	qs := []router.Question{{Name: "answer", Type: router.QuestionChoice, Options: ansOpts,
		Instructions: "Which of these is how the member will file this payment? Use the payee's history, similar payees, the place, the time and running plans in the state."}}
	if len(in.Categories) >= 2 {
		var opts []router.Option
		for i, c := range in.Categories {
			id := fmt.Sprintf("k%d", i)
			cand.Categories[id] = c.Key
			opts = append(opts, router.Option{ID: id, Desc: c.Label})
		}
		qs = append(qs, router.Question{Name: "category", Type: router.QuestionChoice, Options: opts,
			Instructions: "What was this payment for?"})
	}
	if len(alikes) > 0 {
		cand.Group = p.merchant
		for _, l := range alikes {
			cand.LookAlikes = append(cand.LookAlikes, l.ID)
		}
		qs = append(qs, router.Question{Name: "same", Type: router.QuestionNoul,
			Instructions: "This payment is the same kind of purchase, for the same people and plan, as the other open payments at this payee listed under look_alikes, so one answer files them all."})
	}
	st := paymentState(p, in, edges, sims, alikes, merchantNames, catNames)
	state, _ := json.Marshal(st)

	model, callID := "", int64(0)
	var result map[string]map[string]float64
	var res *router.Result
	if in.External {
		d, err := e.externalDecision(ctx, in, state, qs, now)
		if err != nil {
			return err // external.ErrPending: no decision yet, the rules show the card meanwhile
		}
		res = &router.Result{Model: ExternalModel, Decision: d}
	} else {
		res, err = e.Models.Run(ctx, router.Call{HouseholdID: in.HouseholdID, Task: Task,
			Subject: fmt.Sprintf("s1:m%d:proposal:%d", in.MemberID, in.ProposalID), Input: string(state), Questions: qs})
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.log().Info("system1: no decision, the rules decide", "proposal", in.ProposalID, "err", err)
	} else {
		model, callID, result = res.Model, res.CallID, res.Decision
	}
	shown := map[string]any{}
	if result != nil {
		d := toPayment(cand, result)
		var top []string
		for i, a := range d.Answers {
			if i == 3 {
				break
			}
			top = append(top, fmt.Sprintf("%s=%.2f", label(a.Fills), a.P))
		}
		shown["top"] = top
		shown["one_chip"] = len(d.Answers) > 0 && d.Answers[0].P >= home.S1Sure
		if cand.Group != "" {
			shown["same"] = d.Same
		}
	}
	var modelArg *string
	var callArg *int64
	if model != "" {
		modelArg = &model
	}
	if callID != 0 {
		callArg = &callID
	}
	_, err = e.Sys.Exec(ctx, `INSERT INTO s1_decision (household_id, member_id, subject, model, model_call_id, state, candidates, result, shown, created_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8::jsonb, $9::jsonb, $10)`,
		in.HouseholdID, in.MemberID, fmt.Sprintf("proposal:%d", in.ProposalID), modelArg, callArg, string(state),
		mustJSON(cand), mustJSON(orEmpty(result)), mustJSON(shown), now)
	return err
}

func orEmpty(m map[string]map[string]float64) map[string]map[string]float64 {
	if m == nil {
		return map[string]map[string]float64{}
	}
	return m
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// hasWhole: a whole answer with this category is already offered.
func hasWhole(list []home.S1Answer, name string) bool {
	for _, a := range list {
		if a.Fills[home.SlotCategory] == name {
			return true
		}
	}
	return false
}

func hasCategory(list []home.S1Answer, name string) bool {
	for _, a := range list {
		if a.Fills[home.SlotCategory] == name && len(a.Fills) == 1 {
			return true
		}
	}
	return false
}

// categoryNames: the account name of every category the edges point at, by id.
func (e *Engine) categoryNames(ctx context.Context, edges []Edge) (map[string]string, error) {
	var ids []int64
	for _, ed := range edges {
		if ed.DstType == "category" {
			if id, err := strconv.ParseInt(ed.DstID, 10, 64); err == nil {
				ids = append(ids, id)
			}
		}
	}
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := e.Sys.Query(ctx, `SELECT id::text, name FROM account WHERE id = ANY($1) AND closed_on IS NULL`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// merchantNames: a readable name for every merchant the edges mention.
func (e *Engine) merchantNames(ctx context.Context, hh int64, edges []Edge) (map[string]string, error) {
	var keys []string
	for _, ed := range edges {
		if ed.SrcType == "merchant" {
			keys = append(keys, ed.SrcID)
		}
		if ed.DstType == "merchant" {
			keys = append(keys, ed.DstID)
		}
	}
	out := map[string]string{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := e.Sys.Query(ctx, `SELECT DISTINCT ON (merchant_key) merchant_key, clean_name(counterparty) FROM txn_proposal
		WHERE household_id = $1 AND merchant_key = ANY($2) AND counterparty IS NOT NULL ORDER BY merchant_key, id DESC`, hh, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// paymentState is the compact state the model reads: facts worked out in Go, no puzzles.
func paymentState(p payment, in PaymentIn, edges []Edge, sims []Similar, alikes []lookAlike, names, catNames map[string]string) map[string]any {
	ist := time.FixedZone("IST", 5*3600+1800)
	at := p.at.In(ist)
	dir := "money out"
	if p.direction == "credit" {
		dir = "money in"
	}
	st := map[string]any{
		"payment": map[string]any{
			"payee": cleanName(p.name), "direction": dir, "amount": home.Rupees(p.amount),
			"when": at.Format("Mon 2 Jan 2006, 15:04"), "part_of_day": partOfDay(at.Hour()),
		},
	}
	label := func(ed Edge) string {
		switch ed.DstType {
		case "category":
			if n := catNames[ed.DstID]; n != "" {
				return categorize.Label(n)
			}
			return ""
		case "merchant":
			if n := names[ed.DstID]; n != "" {
				return n
			}
			return ed.DstID
		case "person":
			return ed.DstID
		}
		if n := in.Names[ed.DstType+":"+ed.DstID]; n != "" {
			return n
		}
		return ""
	}
	group := func(src Node, rel string) map[string]any {
		out := map[string]any{}
		for _, ed := range edges {
			if ed.SrcType != src.Type || ed.SrcID != src.ID || ed.Rel != rel {
				continue
			}
			l := label(ed)
			if l == "" {
				continue
			}
			list, _ := out[ed.DstType].([]map[string]any)
			if len(list) < 5 {
				out[ed.DstType] = append(list, map[string]any{"is": l, "times": ed.N, "weight": math.Round(ed.W*10) / 10})
			}
		}
		return out
	}
	if p.merchant != "" {
		if h := group(Node{"merchant", p.merchant}, "filed"); len(h) > 0 {
			st["this_payee"] = h
		} else {
			st["this_payee"] = "never filed before"
		}
		if n := group(Node{"merchant", p.merchant}, "note"); len(n) > 0 {
			st["household_notes_on_this_payee"] = n
		}
		if d := group(Node{"merchant", p.merchant}, "same_day"); len(d) > 0 {
			st["often_paid_same_day_as"] = d["merchant"]
		}
	}
	var similar []map[string]any
	for _, s := range sims {
		similar = append(similar, map[string]any{"payee": cleanName(s.Name), "likeness": math.Round(s.Sim*100) / 100,
			"filed_as": group(Node{"merchant", s.MerchantKey}, "filed")})
	}
	if len(similar) > 0 {
		st["similar_payees"] = similar
	}
	if p.place != nil {
		pl := Node{"place", strconv.FormatInt(*p.place, 10)}
		h := group(pl, "paid_at")
		for k, v := range group(pl, "filed") {
			h[k] = v
		}
		if len(h) > 0 {
			st["this_place"] = h
		}
	}
	peopleGroups := map[string]any{}
	for _, ed := range edges {
		if ed.SrcType == "person" && ed.Rel == "splits_in" {
			if l := label(ed); l != "" {
				peopleGroups[ed.SrcID] = l
			}
		}
	}
	if len(peopleGroups) > 0 {
		st["usually_split_in"] = peopleGroups
	}
	var plans []map[string]any
	for _, pl := range in.Plans {
		plans = append(plans, map[string]any{"plan": pl.Name, "from": pl.Starts, "to": pl.Ends})
	}
	if len(plans) > 0 {
		st["running_plans"] = plans
	}
	if len(alikes) > 0 {
		var l []map[string]any
		for _, a := range alikes {
			l = append(l, map[string]any{"amount": home.Rupees(a.Amount), "when": a.At.In(ist).Format("Mon 2 Jan, 15:04")})
		}
		st["look_alikes"] = l
	}
	return st
}

func partOfDay(h int) string {
	switch {
	case h < 5:
		return "night"
	case h < 12:
		return "morning"
	case h < 17:
		return "afternoon"
	case h < 21:
		return "evening"
	}
	return "night"
}

func cleanName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// toPayment turns a stored decision into what Home uses. Only option ids the decision listed are
// read; "other" stays out of the chips (it only takes probability away from them).
func toPayment(c candidates, r map[string]map[string]float64) home.S1Payment {
	d := home.S1Payment{Categories: map[string]float64{}, Group: c.Group}
	for id, p := range r["answer"] {
		if f, ok := c.Answers[id]; ok {
			d.Answers = append(d.Answers, home.S1Answer{Fills: f, P: p})
		}
	}
	sort.SliceStable(d.Answers, func(i, j int) bool {
		if d.Answers[i].P != d.Answers[j].P {
			return d.Answers[i].P > d.Answers[j].P
		}
		return fmt.Sprint(d.Answers[i].Fills) < fmt.Sprint(d.Answers[j].Fills)
	})
	for id, p := range r["category"] {
		if name, ok := c.Categories[id]; ok {
			d.Categories[name] = p
		}
	}
	d.Same = r["same"]["yes"]
	return d
}

// LoadPayments reads the latest decision for each payment that a model answered.
func LoadPayments(ctx context.Context, q db.Q, hh int64, ids []int64) (map[int64]home.S1Payment, error) {
	out := map[int64]home.S1Payment{}
	if len(ids) == 0 {
		return out, nil
	}
	subjects := make([]string, len(ids))
	for i, id := range ids {
		subjects[i] = fmt.Sprintf("proposal:%d", id)
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (subject) subject, model, candidates, result FROM s1_decision
		WHERE household_id = $1 AND subject = ANY($2) ORDER BY subject, id DESC`, hh, subjects)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var subject string
		var model *string
		var cb, rb []byte
		if err := rows.Scan(&subject, &model, &cb, &rb); err != nil {
			return nil, err
		}
		if model == nil {
			continue // the rules decide
		}
		var c candidates
		var r map[string]map[string]float64
		if json.Unmarshal(cb, &c) != nil || json.Unmarshal(rb, &r) != nil {
			continue
		}
		id, _ := strconv.ParseInt(strings.TrimPrefix(subject, "proposal:"), 10, 64)
		d := toPayment(c, r)
		d.Model = *model
		out[id] = d
	}
	return out, rows.Err()
}
