package cards

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
)

// The ranker orders home cards with fixed rules first (Kairav, 2026-12-10, "Widgets and UI rework"
// item 4 and 14): every term is scaled 0 to 1, money on a log scale.
//
//	score = 0.45 urgency + 0.25 money + 0.15 fresh + 0.15 base − fade + learned
//
// Safety and deadline cards (Fixed) never fade and can't be muted, only snoozed to a date. Only
// low-stakes kinds fade, when they were shown on several days and never acted on, or the member said
// "Not useful" about that kind. Learning only reorders: once a kind has LearnAfter events (the
// member's own, else the household's), how often it is acted on nudges it up or down by at most
// LearnWeight. Every card says why it sits where it does (Why).

// Class is how a card kind is treated by the ranker.
type Class string

const (
	// Safety: money at risk or a date that can't be missed. Never fades, never muted.
	Safety Class = "safety"
	// Payment: a payment waiting for an answer.
	Payment Class = "payment"
	// Normal: everything else that asks for something.
	Normal Class = "normal"
	// Low: nice to know. Fades when ignored, can be muted with "Not useful".
	Low Class = "low"
)

var safety = map[string]bool{
	"card_bill_due": true, "bill_due": true, "bill_missed": true, "deadline_due": true, "forecast_short": true,
	"sip_missed": true, "ipo_blocked": true, "refund_overdue": true, "advance_tax": true, "missing_transaction": true,
	"charge_duplicate": true, "charge_unknown": true, "charge_above_usual": true, "failed_payment": true,
	"money_request": true, "settle_up": true, "gmail_relink": true, "splitwise_relink": true, "books_mismatch": true,
	"return_window": true, "tax_rules": true,
}

var low = map[string]bool{
	"agent_insight": true, "goal_found": true, "goal_reached": true, "context_proposed": true, "subscription_alert": true,
	"bill_jump": true, "digest": true, "staff_found": true, "loan_reminder": true, "reward_points_expiring": true,
	"dividend_check": true, "dividend_missing": true, "money_request_answer": true, "shared_answer": true,
	"allowance_budget": true, "warranty_ending": true, "context_budget": true, "spend_kudos": true,
}

var payment = map[string]bool{"new_spend": true, "who_made": true, "shared_payment": true, "payment_group": true}

// ClassOf is the ranker's class for a card kind.
func ClassOf(kind string) Class {
	switch {
	case safety[kind] || strings.HasPrefix(kind, "charge_") || strings.HasSuffix(kind, "_overdue"):
		return Safety
	case payment[kind]:
		return Payment
	case low[kind]:
		return Low
	}
	return Normal
}

// Fixed: the card can't be muted or faded, only snoozed to a date.
func Fixed(kind string) bool { return ClassOf(kind) == Safety }

const (
	// LearnAfter: events of a kind before taps start to reorder it.
	LearnAfter = 10
	// LearnWeight: the most learning can move a card's score either way.
	LearnWeight = 0.1
	// FadeDays: days shown without an action before a low-stakes card starts to fade.
	FadeDays = 3
)

// Stats is what members did with cards: per card, and per kind for the member and the household.
type Stats struct {
	// ShownDays: days each card was shown; Acted: whether anything was done with it.
	ShownDays map[string]int
	Acted     map[string]bool
	// Mine / House: per kind, events counted (shown + acted) and acted.
	Mine  map[string]KindStat
	House map[string]KindStat
	// NotUseful: "Not useful" taps on each kind by the member.
	NotUseful map[string]int
}

type KindStat struct{ Shown, Acted int }

// Rate is how often the kind is acted on when shown, and whether there is enough to go on.
func (k KindStat) Rate() (float64, bool) {
	if k.Shown+k.Acted < LearnAfter || k.Shown == 0 {
		return 0, false
	}
	return math.Min(1, float64(k.Acted)/float64(k.Shown)), true
}

// LoadStats reads the member's card events (tx as the member) and the household's per kind (sys).
func LoadStats(ctx context.Context, tx pgx.Tx, sys db.Q, hh int64, since time.Time) (Stats, error) {
	st := Stats{ShownDays: map[string]int{}, Acted: map[string]bool{}, Mine: map[string]KindStat{}, House: map[string]KindStat{}, NotUseful: map[string]int{}}
	rows, err := tx.Query(ctx, `SELECT card_id, card_kind,
			count(DISTINCT (at AT TIME ZONE 'Asia/Kolkata')::date) FILTER (WHERE event = 'shown'),
			count(*) FILTER (WHERE event IN ('tap','chip','reply','dismiss')),
			count(*) FILTER (WHERE event = 'not_useful')
		FROM card_event WHERE at >= $1 GROUP BY card_id, card_kind`, since)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var id, kind string
		var days, acted, nu int
		if err := rows.Scan(&id, &kind, &days, &acted, &nu); err != nil {
			rows.Close()
			return st, err
		}
		st.ShownDays[id] = days
		st.Acted[id] = acted > 0
		k := st.Mine[kind]
		if days > 0 {
			k.Shown++
		}
		if acted > 0 {
			k.Acted++
		}
		st.Mine[kind] = k
		st.NotUseful[kind] += nu
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	// The household's prior: per kind, cards shown and cards acted on (counted per member and card).
	hrows, err := sys.Query(ctx, `SELECT card_kind, count(*) FILTER (WHERE shown), count(*) FILTER (WHERE acted) FROM (
			SELECT member_id, card_id, card_kind, bool_or(event = 'shown') AS shown, bool_or(event IN ('tap','chip','reply','dismiss')) AS acted
			FROM card_event WHERE household_id = $1 AND at >= $2 GROUP BY member_id, card_id, card_kind) t GROUP BY card_kind`, hh, since)
	if err != nil {
		return st, err
	}
	defer hrows.Close()
	for hrows.Next() {
		var kind string
		var k KindStat
		if err := hrows.Scan(&kind, &k.Shown, &k.Acted); err != nil {
			return st, err
		}
		st.House[kind] = k
	}
	return st, hrows.Err()
}

// Rank orders cards by score, highest first, and gives each its Why and whether it is Fixed. A
// low-stakes kind the member said "Not useful" to three times is left out (muted).
func Rank(list []home.Card, st Stats, now time.Time) []home.Card {
	type scored struct {
		c home.Card
		s float64
	}
	var out []scored
	for _, c := range list {
		class := ClassOf(c.Kind)
		if class == Low && st.NotUseful[c.Kind] >= 3 {
			continue
		}
		var why []string
		u, uwhy := urgency(c, class, now)
		why = append(why, uwhy...)
		m := moneyTerm(c.Amount())
		if c.Amount() >= 500000 {
			why = append(why, "A large amount ("+home.Rupees(c.Amount())+")")
		}
		age := now.Sub(c.At).Hours() / 24
		fresh := math.Exp(-math.Max(0, age) / 3)
		base := map[Class]float64{Safety: 1, Payment: 0.7, Normal: 0.5, Low: 0.2}[class]
		score := 0.45*u + 0.25*m + 0.15*fresh + 0.15*base
		switch class {
		case Safety:
			why = append(why, "This kind always shows until it's done; you can only snooze it to a date")
		case Low:
			fade := 0.0
			if d := st.ShownDays[c.ID]; d >= FadeDays && !st.Acted[c.ID] {
				fade += math.Min(0.3, 0.1*float64(d-FadeDays+1))
				why = append(why, fmt.Sprintf("Lower: shown on %d days with nothing done", d))
			}
			if n := st.NotUseful[c.Kind]; n > 0 {
				fade += 0.15 * float64(n)
				why = append(why, fmt.Sprintf("Lower: you said cards like this weren't useful (%d×)", n))
			}
			score -= fade
		}
		if class != Safety {
			if rate, ok := learned(st, c.Kind); ok {
				d := LearnWeight * (2*rate - 1)
				score += d
				if d > 0.02 {
					why = append(why, "Higher: you usually act on cards like this")
				} else if d < -0.02 {
					why = append(why, "Lower: cards like this are often left alone")
				}
			}
		}
		c.Fixed = class == Safety
		c.Why = strings.Join(why, ". ")
		out = append(out, scored{c, score})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if math.Abs(out[i].s-out[j].s) > 1e-9 {
			return out[i].s > out[j].s
		}
		return out[i].c.At.After(out[j].c.At)
	})
	res := make([]home.Card, len(out))
	for i, x := range out {
		res[i] = x.c
		res[i].Score = x.s
	}
	return res
}

// S1Order is System 1's stored order for a member: a 0..1 score per card id, worked out ahead of
// time (backend/system1).
type S1Order struct {
	Scores map[string]float64
	// Why: per card id, the line its ⋮ menu shows.
	Why map[string]string
}

// ApplyS1 orders ranked cards (Rank's output) with System 1 (Kairav 2026-12-11, point 5): safety and
// deadline cards stay pinned at the top in the rules' order; below them System 1's score alone sets
// the order. A card System 1 hasn't scored yet (it arrived after the last run) keeps its rule score
// until the next run, so nothing waits on a model. Without any stored scores the rules' order stands.
func ApplyS1(list []home.Card, o S1Order) []home.Card {
	if len(o.Scores) == 0 {
		return list
	}
	var pinned, rest []home.Card
	for _, c := range list {
		if c.Fixed {
			pinned = append(pinned, c)
			continue
		}
		if s, ok := o.Scores[c.ID]; ok {
			if w := o.Why[c.ID]; w != "" {
				c.Why = w
			}
			c.Score = s
		}
		rest = append(rest, c)
	}
	sort.SliceStable(rest, func(i, j int) bool { return rest[i].Score > rest[j].Score })
	return append(pinned, rest...)
}

// learned: the member's own act rate for the kind once there's enough, else the household's.
func learned(st Stats, kind string) (float64, bool) {
	if r, ok := st.Mine[kind].Rate(); ok {
		return r, true
	}
	return st.House[kind].Rate()
}

// moneyTerm: 0 for nothing, 1 at ₹1,00,000 and above, log in between.
func moneyTerm(paise int64) float64 {
	if paise <= 100 {
		return 0
	}
	return math.Min(1, math.Log10(float64(paise)/100)/5)
}

// urgency: how soon it matters (a due date on the card), else how unsure a payment's answer is,
// else the card's own priority.
func urgency(c home.Card, class Class, now time.Time) (float64, []string) {
	if due, ok := c.Due(); ok {
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		days := due.Sub(today).Hours() / 24
		switch {
		case days < 0:
			return 1, []string{"Overdue"}
		case days == 0:
			return 1, []string{"Due today"}
		case days <= 14:
			return 1 - days/15, []string{fmt.Sprintf("Due in %d day%s", int(days), map[bool]string{true: "", false: "s"}[int(days) == 1])}
		}
		return 0.1, []string{"Due " + due.Format("2 Jan")}
	}
	if class == Payment {
		if p, ok := c.Sure(); ok {
			if p < 0.8 {
				return 0.5 + 0.5*(1-p), []string{"A payment I'm not sure about"}
			}
			return 0.5 + 0.5*(1-p), []string{"A payment to confirm"}
		}
		return 0.75, []string{"A payment waiting for you"}
	}
	return math.Max(0, 1-float64(c.Priority())/5), nil
}
