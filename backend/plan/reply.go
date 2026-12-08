package plan

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
)

// Answer is what a reply in words did: Done when something was filed, else Question asks back
// (one thing at a time).
type Answer struct {
	Done     string    `json:"done,omitempty"`
	Question string    `json:"question,omitempty"`
	Filed    bool      `json:"filed"`
	Goal     *Goal     `json:"goal,omitempty"`
	Forecast *Forecast `json:"forecast,omitempty"`
}

var (
	noRe      = regexp.MustCompile(`(?i)^\s*(no|nope|nah|not needed|don'?t|do not|never ?mind|nahi|na)\b|\b(not needed|no need|don'?t need|not saving)\b`)
	yesRe     = regexp.MustCompile(`(?i)^\s*(yes|yeah|yep|ok|okay|sure|fine|go ahead|haan|ha|theek hai|thik hai|start)\b`)
	skipRe    = regexp.MustCompile(`(?i)\b(skip|later|next month|not this month|can'?t this month)\b`)
	doneRe    = regexp.MustCompile(`(?i)\b(done|did it|set aside|moved|put|kept|transferred|added)\b`)
	targetRe  = regexp.MustCompile(`(?i)\b(target|total|costs?|goal is|need|it'?s|is)\b`)
	takeOutRe = regexp.MustCompile(`(?i)\b(took|take|taken|withdr[ae]w|used)\b.*\bout\b|\bwithdr[ae]w\b|\bused\b`)
)

// ReplyGoal answers a goal card in words: "yes", "not needed", "set aside 5,000", "skip this
// month", "the premium is 21,000", "took out 2000". Amounts are read by code, never a model.
func ReplyGoal(ctx context.Context, q db.Q, v Viewer, id int64, text string, now time.Time) (Answer, error) {
	g, err := Get(ctx, q, v, id, now)
	if err != nil {
		return Answer{}, err
	}
	t := strings.TrimSpace(text)
	amt := dictation.AmountIn(t)
	switch {
	case noRe.MatchString(t) && amt == 0:
		g, err := SetStatus(ctx, q, v, id, "dismissed", now)
		return Answer{Done: "Okay, no fund for " + g.Name, Filed: true, Goal: &g}, err
	case skipRe.MatchString(t) && amt == 0:
		_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'dismissed', resolved_at = now()
			WHERE household_id = $1 AND status = 'open' AND kind = 'goal_checkin' AND (payload->>'goal_id')::bigint = $2`, v.HouseholdID, id)
		return Answer{Done: "Skipped this month for " + g.Name, Filed: true, Goal: &g}, err
	case amt > 0 && takeOutRe.MatchString(t):
		g, err := Contribute(ctx, q, v, id, -amt, nil, t, now)
		return Answer{Done: fmt.Sprintf("%s taken out of %s; %s saved", Rupees(amt), g.Name, Rupees(g.SavedPaise)), Filed: true, Goal: &g}, err
	case amt > 0 && targetRe.MatchString(t) && !doneRe.MatchString(t):
		in := Input{TargetPaise: &amt}
		if g.Status == "suggested" {
			if _, err := SetStatus(ctx, q, v, id, "active", now); err != nil {
				return Answer{}, err
			}
		}
		g, err := Update(ctx, q, v, id, in, now)
		return Answer{Done: fmt.Sprintf("%s target is now %s: %s a month", g.Name, Rupees(g.TargetPaise), Rupees(g.MonthlyPaise)),
			Filed: true, Goal: &g}, err
	case amt > 0:
		g, err := Contribute(ctx, q, v, id, amt, nil, t, now)
		return Answer{Done: fmt.Sprintf("%s set aside for %s; %s of %s", Rupees(amt), g.Name, Rupees(g.SavedPaise), Rupees(g.TargetPaise)),
			Filed: true, Goal: &g}, err
	case yesRe.MatchString(t) || doneRe.MatchString(t):
		if g.Status == "suggested" || g.Status == "dismissed" {
			g, err := SetStatus(ctx, q, v, id, "active", now)
			if err == nil {
				_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
					WHERE household_id = $1 AND status = 'open' AND kind = 'goal_found' AND (payload->>'goal_id')::bigint = $2`, v.HouseholdID, id)
			}
			return Answer{Done: fmt.Sprintf("Saving for %s: %s a month", g.Name, Rupees(g.MonthlyPaise)), Filed: true, Goal: &g}, err
		}
		if doneRe.MatchString(t) && g.DueThisMonthPaise > 0 {
			due := g.DueThisMonthPaise
			g, err := Contribute(ctx, q, v, id, due, nil, t, now)
			return Answer{Done: fmt.Sprintf("%s set aside for %s", Rupees(due), g.Name), Filed: true, Goal: &g}, err
		}
		return Answer{Question: "How much did you set aside? Say an amount, like “5,000”."}, nil
	}
	return Answer{Question: "Say an amount to set aside (“5,000”), “skip this month”, or “not needed”."}, nil
}

var (
	paidRe    = regexp.MustCompile(`(?i)\b(paid|already|done|cleared|settled|not due|cancel+ed|won'?t|skip|not coming|stopped|no longer)\b`)
	neverRe   = regexp.MustCompile(`(?i)\b(not (my |a )?(salary|regular|monthly|income)|stopped|no longer|one[- ]?(time|off)|quit|left (that|the) job)\b`)
	stopWords = map[string]bool{"the": true, "is": true, "was": true, "already": true, "paid": true, "bill": true, "my": true,
		"a": true, "an": true, "it": true, "that": true, "this": true, "not": true, "due": true, "from": true, "for": true,
		"and": true, "of": true, "to": true, "card": true, "done": true}
)

// ReplyForecast takes what the member says about their forecast: "rent is already paid", "the
// HDFC card is cleared", "that's not my salary". The item is found by its words; with several
// candidates it asks which one.
func ReplyForecast(ctx context.Context, q db.Q, hh, member int64, text string, now time.Time) (Answer, error) {
	f, err := Compute(ctx, q, hh, member, now, DefaultDays, nil)
	if err != nil {
		return Answer{}, err
	}
	t := strings.TrimSpace(text)
	if !paidRe.MatchString(t) {
		return Answer{Question: "Tell me what's off, like “rent is already paid” or “that's not my salary”."}, nil
	}
	matches := MatchItems(f.Items, t)
	if len(matches) == 0 {
		var labels []string
		for _, it := range f.Items {
			if it.On <= f.LowestOn && it.AmountPaise < 0 && len(labels) < 3 {
				labels = append(labels, it.Label)
			}
		}
		if len(labels) == 0 {
			return Answer{Question: "Which payment do you mean?"}, nil
		}
		return Answer{Question: "Which one: " + orList(labels) + "?"}, nil
	}
	if len(matches) > 1 && !sameBase(matches) {
		var labels []string
		for _, m := range matches {
			labels = append(labels, fmt.Sprintf("%s (%s)", m.Label, Rupees(abs(m.AmountPaise))))
		}
		return Answer{Question: "Which one: " + orList(labels) + "?"}, nil
	}
	it := matches[0]
	base, _, _ := strings.Cut(it.Key, "@")
	if neverRe.MatchString(t) {
		if err := Skip(ctx, q, hh, member, base, nil, t); err != nil {
			return Answer{}, err
		}
	} else {
		until, _ := time.Parse("2006-01-02", it.On)
		if it.Overdue {
			until = Today(now)
		}
		if err := Skip(ctx, q, hh, member, it.Key, ptr(until.AddDate(0, 0, 3)), t); err != nil {
			return Answer{}, err
		}
	}
	nf, err := Compute(ctx, q, hh, member, now, DefaultDays, nil)
	if err != nil {
		return Answer{}, err
	}
	done := fmt.Sprintf("Left %s out of the forecast", it.Label)
	if nf.ShortPaise > 0 {
		done += fmt.Sprintf(". It may still run %s short around %s", Rupees(nf.ShortPaise), nf.ShortOn)
	} else {
		done += ". No shortfall in the next 30 days now"
		_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND member_id = $2 AND kind = 'forecast_short' AND status = 'open'`, hh, member)
	}
	return Answer{Done: done, Filed: true, Forecast: &nf}, err
}

// MatchItems are the forecast items whose label shares a meaningful word with the text.
func MatchItems(items []Item, text string) []Item {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), notWordRune) {
		if len(w) >= 3 && !stopWords[w] {
			words[w] = true
		}
	}
	if words["salary"] || words["income"] {
		var out []Item
		for _, it := range items {
			if it.Source == "income" {
				out = append(out, it)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	var out []Item
	seen := map[string]bool{}
	for _, it := range items {
		for _, w := range strings.FieldsFunc(strings.ToLower(it.Label), notWordRune) {
			if words[w] && !stopWords[w] && len(w) >= 3 {
				if !seen[it.Key] {
					seen[it.Key] = true
					out = append(out, it)
				}
				break
			}
		}
	}
	return out
}

func notWordRune(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
}

// sameBase: every match is an occurrence of one item (a bill twice in the window): the first one.
func sameBase(ms []Item) bool {
	b0, _, _ := strings.Cut(ms[0].Key, "@")
	for _, m := range ms[1:] {
		if b, _, _ := strings.Cut(m.Key, "@"); b != b0 {
			return false
		}
	}
	return true
}

func orList(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " or " + xs[len(xs)-1]
}

func abs(p int64) int64 {
	if p < 0 {
		return -p
	}
	return p
}
