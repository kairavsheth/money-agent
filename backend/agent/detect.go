package agent

import (
	"fmt"
	"sort"
	"time"
)

// Finding is something unusual a detector found. The figures are worked out here; the model only
// decides whether it is worth a card and how to say it.
type Finding struct {
	Kind     string  `json:"kind"` // possible_duplicate | unusual_amount | price_change | new_merchant_large | category_pace
	Key      string  `json:"key"`  // stable: use it as the card's dedupe key
	Summary  string  `json:"summary"`
	EntryIDs []int64 `json:"entry_ids,omitempty"`
	// Card is what became of the card this finding put on the member's screen, when it did
	// ("open", "answered: Charged twice", "dismissed").
	Card string `json:"card,omitempty"`

	merchant string // the payee word
	expect   int64  // paise to expect back if the member says it is wrong
}

// Detect looks at spending dated in [since, today] against everything before it in txns (load
// about six months). Results are sorted by kind, then key.
func Detect(txns []Txn, since, today time.Time) []Finding {
	var recent, past []Txn
	end := today.AddDate(0, 0, 1)
	for _, t := range txns {
		if t.Kind != "spend" || !t.Date.Before(end) {
			continue
		}
		if t.Date.Before(since) {
			past = append(past, t)
		} else {
			recent = append(recent, t)
		}
	}
	byMerchant := map[string][]Txn{}
	for _, t := range past {
		m := Merchant(t.Narration)
		byMerchant[m] = append(byMerchant[m], t)
	}
	var out []Finding
	out = append(out, duplicates(recent, txns)...)
	for _, t := range recent {
		m := Merchant(t.Narration)
		hist := byMerchant[m]
		if f, ok := unusual(t, m, hist); ok {
			out = append(out, f)
		}
		if f, ok := priceChange(t, m, hist); ok {
			out = append(out, f)
		}
		if len(hist) == 0 && t.AmountPaise >= 5000_00 {
			out = append(out, Finding{Kind: "new_merchant_large", Key: fmt.Sprintf("new:%d", t.EntryID), EntryIDs: []int64{t.EntryID},
				merchant: m, expect: t.AmountPaise,
				Summary: fmt.Sprintf("%s on %s at %s, a payee with no earlier payments in the records", Rupees(t.AmountPaise),
					t.Date.Format("2 Jan"), t.Narration)})
		}
	}
	out = append(out, pace(txns, today)...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// duplicates: the same amount to the same payee within two days, at least one of them recent.
func duplicates(recent, all []Txn) []Finding {
	seen := map[[2]int64]bool{}
	var out []Finding
	for _, a := range recent {
		for _, b := range all {
			if b.Kind != "spend" || b.EntryID == a.EntryID || b.AmountPaise != a.AmountPaise || b.AmountPaise < 100_00 {
				continue
			}
			d := a.Date.Sub(b.Date)
			if d < 0 {
				d = -d
			}
			if d > 48*time.Hour || Merchant(a.Narration) != Merchant(b.Narration) {
				continue
			}
			lo, hi := min(a.EntryID, b.EntryID), max(a.EntryID, b.EntryID)
			if seen[[2]int64{lo, hi}] {
				continue
			}
			seen[[2]int64{lo, hi}] = true
			out = append(out, Finding{Kind: "possible_duplicate", Key: fmt.Sprintf("dup:%d:%d", lo, hi), EntryIDs: []int64{lo, hi},
				merchant: Merchant(a.Narration), expect: a.AmountPaise,
				Summary: fmt.Sprintf("%s to %s twice: %s and %s", Rupees(a.AmountPaise), Merchant(a.Narration),
					b.Date.Format("2 Jan"), a.Date.Format("2 Jan"))})
		}
	}
	return out
}

func median(v []int64) int64 {
	s := append([]int64{}, v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// unusual: at least 2.5 times the payee's usual amount (3+ earlier payments) and ₹500 more.
func unusual(t Txn, m string, hist []Txn) (Finding, bool) {
	if len(hist) < 3 {
		return Finding{}, false
	}
	var amts []int64
	for _, h := range hist {
		amts = append(amts, h.AmountPaise)
	}
	med := median(amts)
	if t.AmountPaise*2 < med*5 || t.AmountPaise-med < 500_00 {
		return Finding{}, false
	}
	return Finding{Kind: "unusual_amount", Key: fmt.Sprintf("big:%d", t.EntryID), EntryIDs: []int64{t.EntryID},
		merchant: m, expect: t.AmountPaise - med,
		Summary: fmt.Sprintf("%s to %s on %s; usually %s (%d earlier payments)", Rupees(t.AmountPaise), m,
			t.Date.Format("2 Jan"), Rupees(med), len(hist))}, true
}

// priceChange: a payee charged the same amount about monthly (2+ times) now charges another amount.
func priceChange(t Txn, m string, hist []Txn) (Finding, bool) {
	if len(hist) < 2 {
		return Finding{}, false
	}
	h := append([]Txn{}, hist...)
	sort.Slice(h, func(i, j int) bool { return h[i].Date.Before(h[j].Date) })
	last, prev := h[len(h)-1], h[len(h)-2]
	if last.AmountPaise != prev.AmountPaise || last.AmountPaise == t.AmountPaise {
		return Finding{}, false
	}
	gap := func(a, b time.Time) float64 { return b.Sub(a).Hours() / 24 }
	if g := gap(prev.Date, last.Date); g < 25 || g > 35 {
		return Finding{}, false
	}
	if g := gap(last.Date, t.Date); g < 20 || g > 40 {
		return Finding{}, false
	}
	word := "went up"
	if t.AmountPaise < last.AmountPaise {
		word = "went down"
	}
	return Finding{Kind: "price_change", Key: fmt.Sprintf("price:%d", t.EntryID), EntryIDs: []int64{last.EntryID, t.EntryID},
		Summary: fmt.Sprintf("%s's monthly charge %s from %s to %s on %s", m, word, Rupees(last.AmountPaise),
			Rupees(t.AmountPaise), t.Date.Format("2 Jan"))}, true
}

// pace: a category on course to end this month at least 30% (and ₹2,000) above its average over
// the three months before. Not before the 8th: early-month pace says little.
func pace(txns []Txn, today time.Time) []Finding {
	if today.Day() < 8 {
		return nil
	}
	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, today.Location())
	daysIn := first.AddDate(0, 1, -1).Day()
	start := first.AddDate(0, -3, 0)
	now, before := map[string]int64{}, map[string]int64{}
	for _, t := range txns {
		if t.Category == "" || (t.Kind != "spend" && t.Kind != "refund") || t.Date.Before(start) || t.Date.After(today) {
			continue
		}
		c := Short(t.Category)
		if t.Date.Before(first) {
			before[c] += signed(t)
		} else {
			now[c] += signed(t)
		}
	}
	var out []Finding
	for c, spent := range now {
		avg := before[c] / 3
		if avg <= 0 {
			continue
		}
		proj := spent * int64(daysIn) / int64(today.Day())
		if proj*10 < avg*13 || proj-avg < 2000_00 {
			continue
		}
		out = append(out, Finding{Kind: "category_pace", Key: fmt.Sprintf("pace:%s:%s", first.Format("2006-01"), c),
			Summary: fmt.Sprintf("%s: %s so far this month, on course for %s against a usual %s a month", c,
				Rupees(spent), Rupees(proj), Rupees(avg))})
	}
	return out
}
