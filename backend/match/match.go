// Package match is the deterministic scorer that pairs an expected payment (a Splitwise expense or
// settle-up, later a refund or an obligation) with a ledger entry. It knows nothing about the
// database: callers gather candidates, score each one and let Pick decide whether one is clear
// enough to link without asking.
package match

import (
	"math"
	"regexp"
	"strings"
	"time"
)

const (
	// WindowDays is how far apart (in calendar days) the two dates may be.
	WindowDays = 3
	// AutoThreshold is the score at or above which a candidate may be linked automatically.
	AutoThreshold = 0.85
	// MinLead is how far the best candidate must lead the runner-up to be linked automatically.
	MinLead = 0.15

	wAmount = 0.6
	wDate   = 0.3
	wText   = 0.1
)

// Candidate is one pairing to score: what was expected against what the ledger holds.
type Candidate struct {
	WantPaise int64     // the expected amount (sign ignored)
	GotPaise  int64     // the ledger amount (sign ignored)
	WantDate  time.Time // calendar date of the expected item
	GotDate   time.Time // calendar date of the ledger entry
	WantText  string    // e.g. the Splitwise description
	GotText   string    // e.g. the entry's narration and counterparty
}

// Tolerance is the largest amount difference still scored, for bank fees and rounding:
// 2% of the amount, at least ₹5.
func Tolerance(paise int64) int64 {
	paise = abs(paise)
	t := paise * 2 / 100
	if t < 500 {
		t = 500
	}
	return t
}

// AmountScore is 1 for an exact amount, falling from 0.7 to 0.3 across the fee tolerance, and 0
// beyond it. A fee difference alone therefore never reaches AutoThreshold.
func AmountScore(want, got int64) float64 {
	want, got = abs(want), abs(got)
	d := abs(want - got)
	if d == 0 {
		return 1
	}
	tol := Tolerance(want)
	if d > tol {
		return 0
	}
	return 0.7 - 0.4*float64(d)/float64(tol)
}

// DayDistance is the number of calendar days between two dates, each read in its own location.
func DayDistance(a, b time.Time) int {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	d := int(math.Round(da.Sub(db).Hours() / 24))
	if d < 0 {
		d = -d
	}
	return d
}

var dateScores = [WindowDays + 1]float64{1, 0.85, 0.7, 0.5}

// DateScore is 1 on the same day, lower each day apart, and 0 outside the window.
func DateScore(want, got time.Time) float64 {
	d := DayDistance(want, got)
	if d > WindowDays {
		return 0
	}
	return dateScores[d]
}

var nonWord = regexp.MustCompile(`[^a-z0-9]+`)

// noise is words bank narrations and payment apps add that say nothing about the payee.
var noise = map[string]bool{
	"upi": true, "neft": true, "imps": true, "rtgs": true, "pos": true, "ach": true, "nach": true,
	"to": true, "from": true, "by": true, "for": true, "the": true, "and": true, "of": true, "at": true,
	"payment": true, "paid": true, "pay": true, "transfer": true, "trf": true, "txn": true, "ref": true,
	"dr": true, "cr": true, "debit": true, "credit": true, "sent": true, "received": true, "via": true,
	"captured": true, "transaction": true, "splitwise": true, "settle": true, "up": true,
}

// Tokens normalises text into its meaningful words: lowercase letters and digits, no reference
// numbers (pure digit runs), no one-letter words and none of the payment noise words.
func Tokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range nonWord.Split(strings.ToLower(s), -1) {
		if len(w) < 2 || noise[w] || strings.Trim(w, "0123456789") == "" {
			continue
		}
		out[w] = true
	}
	return out
}

// TextScore is the overlap of the two texts' words: shared words over the smaller set, 0..1.
func TextScore(a, b string) float64 {
	ta, tb := Tokens(a), Tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	shared := 0
	for w := range ta {
		if tb[w] {
			shared++
		}
	}
	n := len(ta)
	if len(tb) < n {
		n = len(tb)
	}
	return float64(shared) / float64(n)
}

// Score rates a candidate 0..1 (three decimals). An amount outside tolerance or a date outside the
// window scores 0: it is not a candidate at all.
func Score(c Candidate) float64 {
	a := AmountScore(c.WantPaise, c.GotPaise)
	d := DateScore(c.WantDate, c.GotDate)
	if a == 0 || d == 0 {
		return 0
	}
	s := wAmount*a + wDate*d + wText*TextScore(c.WantText, c.GotText)
	return math.Round(s*1000) / 1000
}

// Pick returns the index of the candidate to link automatically: the best score, if it reaches
// AutoThreshold and leads the runner-up by at least MinLead. Otherwise ok is false and nothing
// should be linked without a person.
func Pick(scores []float64) (idx int, ok bool) {
	idx = -1
	best, second := 0.0, 0.0
	for i, s := range scores {
		switch {
		case idx < 0 || s > best:
			if idx >= 0 {
				second = best
			}
			idx, best = i, s
		case s > second:
			second = s
		}
	}
	if idx < 0 || best < AutoThreshold || best-second < MinLead-1e-9 {
		return idx, false
	}
	return idx, true
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
