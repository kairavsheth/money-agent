package system1

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/cards"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Card order (Kairav 2026-12-11, point 5): below the pinned safety band, System 1 alone orders
// Home's cards. Each card is one score question ("how much does this need the member now"); the
// expected level is its score. It runs when the member's cards change (a payment arrives, a card is
// answered), never while Home loads, and the scores are stored.

// Hysteresis: a card's score only moves when the new score differs by at least this much, so a
// re-run with the same cards can't shuffle them.
const Hysteresis = 0.08

// MaxOrderCards is the most cards one run scores (Workers AI takes 64 questions a call).
const MaxOrderCards = router.MaxQuestions

var levels = []router.Option{
	{ID: "later", Desc: "Can wait days; nice to know"},
	{ID: "week", Desc: "Worth doing this week"},
	{ID: "today", Desc: "Worth a tap today: quick and useful"},
	{ID: "soon", Desc: "Needs the member soon: money or a date is involved"},
	{ID: "now", Desc: "Needs the member now: the most important thing on the screen"},
}

var levelWhy = map[string]string{
	"later": "Lower: this can wait",
	"week":  "Worth doing this week",
	"today": "Quick and useful today",
	"soon":  "Needs you soon",
	"now":   "Needs you now",
}

// Fingerprint names a set of cards: the ids of those System 1 orders (not the pinned ones).
func Fingerprint(list []home.Card) string {
	var ids []string
	for _, c := range list {
		if !c.Fixed {
			ids = append(ids, c.ID)
		}
	}
	sort.Strings(ids)
	h := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return hex.EncodeToString(h[:12])
}

// LoadOrder reads the member's stored order.
func LoadOrder(ctx context.Context, q db.Q, member int64) (cards.S1Order, string, error) {
	var fp string
	var raw []byte
	err := q.QueryRow(ctx, `SELECT fingerprint, scores FROM s1_order WHERE member_id = $1`, member).Scan(&fp, &raw)
	if err == pgx.ErrNoRows {
		return cards.S1Order{}, "", nil
	}
	if err != nil {
		return cards.S1Order{}, "", err
	}
	var stored map[string]struct {
		S   float64 `json:"s"`
		Why string  `json:"why"`
	}
	o := cards.S1Order{Scores: map[string]float64{}, Why: map[string]string{}}
	if json.Unmarshal(raw, &stored) == nil {
		for id, x := range stored {
			o.Scores[id], o.Why[id] = x.S, x.Why
		}
	}
	return o, fp, nil
}

// RefreshOrder scores the member's cards (ranked by the rules, as Home has them) when they changed
// since the last run. It answers whether it stored a new order. A failed model leaves the old order
// (and the rule ranker for cards it hasn't seen).
func (e *Engine) RefreshOrder(ctx context.Context, hh, member int64, list []home.Card) (bool, error) {
	if e.Models == nil {
		return false, ErrNoModel
	}
	prev, fp, err := LoadOrder(ctx, e.Sys, member)
	if err != nil {
		return false, err
	}
	now := Fingerprint(list)
	if fp == now {
		return false, nil
	}
	var todo []home.Card
	for _, c := range list {
		if !c.Fixed && len(todo) < MaxOrderCards {
			todo = append(todo, c)
		}
	}
	if len(todo) < 2 {
		return false, e.saveOrder(ctx, hh, member, now, prev, nil, "")
	}
	type cardState struct {
		Q       string `json:"q"`
		Kind    string `json:"kind"`
		Tag     string `json:"tag,omitempty"`
		Title   string `json:"title"`
		Amount  string `json:"amount,omitempty"`
		AgeDays int    `json:"age_days"`
		Due     string `json:"due,omitempty"`
		Note    string `json:"note,omitempty"`
		Sure    *int   `json:"answer_sure_pct,omitempty"`
	}
	var states []cardState
	var qs []router.Question
	ids := map[string]string{}
	t := e.now()
	for i, c := range todo {
		q := fmt.Sprintf("c%d", i)
		ids[q] = c.ID
		cs := cardState{Q: q, Kind: c.Kind, Tag: c.Tag, Title: c.Title, AgeDays: int(math.Max(0, t.Sub(c.At).Hours()/24))}
		if a := c.Amount(); a != 0 {
			cs.Amount = home.Rupees(a)
		}
		if d, ok := c.Due(); ok {
			cs.Due = d.Format("2006-01-02")
		}
		if p, ok := c.Sure(); ok {
			v := int(math.Round(p * 100))
			cs.Sure = &v
		}
		if b := strings.TrimSpace(c.Body); b != "" {
			if len(b) > 140 {
				b = b[:140]
			}
			cs.Note = b
		}
		states = append(states, cs)
		qs = append(qs, router.Question{Name: q, Type: router.QuestionScore, Options: levels,
			Instructions: "How much does card " + q + " need the member now, compared with the other cards on the screen?"})
	}
	state, _ := json.Marshal(map[string]any{"today": t.In(time.FixedZone("IST", 5*3600+1800)).Format("Mon 2 Jan 2006"), "cards": states})
	res, err := e.Models.Run(ctx, router.Call{HouseholdID: hh, Task: Task, Subject: fmt.Sprintf("s1:m%d:home", member),
		Input: string(state), Questions: qs})
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		e.log().Info("system1: no card order, the rules order Home", "member", member, "err", err)
		return false, nil
	}
	scores := map[string]scored{}
	for q, id := range ids {
		dist := res.Decision[q]
		if len(dist) == 0 {
			continue
		}
		exp, best, bestP := 0.0, "", -1.0
		for i, l := range levels {
			p := dist[l.ID]
			exp += p * float64(i) / float64(len(levels)-1)
			if p > bestP {
				best, bestP = l.ID, p
			}
		}
		scores[id] = scored{S: math.Round(exp*1000) / 1000, Why: levelWhy[best]}
	}
	return true, e.saveOrder(ctx, hh, member, now, prev, scores, res.Model)
}

type scored struct {
	S   float64 `json:"s"`
	Why string  `json:"why"`
}

// saveOrder keeps a card's old score unless the new one moved by Hysteresis or more, and drops
// cards that are gone.
func (e *Engine) saveOrder(ctx context.Context, hh, member int64, fp string, prev cards.S1Order, next map[string]scored, model string) error {
	out := map[string]scored{}
	for id, s := range next {
		if old, ok := prev.Scores[id]; ok && math.Abs(old-s.S) < Hysteresis {
			s = scored{S: old, Why: prev.Why[id]}
		}
		out[id] = s
	}
	var m *string
	if model != "" {
		m = &model
	}
	_, err := e.Sys.Exec(ctx, `INSERT INTO s1_order (member_id, household_id, fingerprint, scores, model, computed_at)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6)
		ON CONFLICT (member_id) DO UPDATE SET fingerprint = EXCLUDED.fingerprint, scores = EXCLUDED.scores,
		  model = EXCLUDED.model, computed_at = EXCLUDED.computed_at`, member, hh, fp, mustJSON(out), m, e.now())
	return err
}
