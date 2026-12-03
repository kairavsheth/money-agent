package oblig

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/match"
)

// Matcher is the obligation.matcher JSON: which ledger entries can close (or, for a subscription,
// fulfil one charge of) an obligation. Every field is optional.
//
//	{
//	  "direction": "credit",               // credit: money arrived on a household account; debit: it left
//	  "registry_id": 12,                   // only entries on this registry account (else any account the
//	                                       // obligation's member owns, manages or uses; any household
//	                                       // account when the obligation has no member)
//	  "counterparty_words": ["acme"],      // text evidence: words looked for in the entry's narration,
//	                                       // counterparty and reference
//	  "merchant_key": "name:acme",         // text evidence: the capture merchant key (capture.MerchantKey)
//	  "reference": "UTR123456",            // text evidence: the payment's reference
//	  "amount_tolerance_pct": 25,          // a different amount within this percentage still matches when
//	                                       // the text agrees (subscriptions: price changes)
//	  "open_ended": true,                  // any date on or after the window's start is in the window
//	                                       // (refunds and reimbursements arrive late)
//	  "window_days": 3,                    // slack either side of the window (default match.WindowDays)
//	  "recurrence": "monthly",             // subscription: monthly | yearly; a match rolls due_by on
//	  "mode": "sum",                       // card_bill: payments into the card add up to the total due
//	  "minimum_paise": 50000               // card_bill: the minimum due
//	}
//
// The window is [due_from, due_by] (a subscription: due_by ± 2 days); without due_from it starts when
// the obligation was opened. Scoring is backend/match's: amount (exact, or the fee tolerance), date
// (the window, then match.DateScore outside it) and text. When the matcher carries any text evidence
// the entry must share some; with none, a registry_id is required, so a bare amount never closes an
// obligation by itself.
type Matcher struct {
	Direction          string   `json:"direction,omitempty"`
	RegistryID         *int64   `json:"registry_id,omitempty"`
	CounterpartyWords  []string `json:"counterparty_words,omitempty"`
	MerchantKey        string   `json:"merchant_key,omitempty"`
	Reference          string   `json:"reference,omitempty"`
	AmountTolerancePct float64  `json:"amount_tolerance_pct,omitempty"`
	OpenEnded          bool     `json:"open_ended,omitempty"`
	WindowDays         int      `json:"window_days,omitempty"`
	Recurrence         string   `json:"recurrence,omitempty"`
	Mode               string   `json:"mode,omitempty"`
	MinimumPaise       *int64   `json:"minimum_paise,omitempty"`
}

// Map is the matcher as Obligation.Matcher wants it.
func (m Matcher) Map() map[string]any {
	b, _ := json.Marshal(m)
	out := map[string]any{}
	json.Unmarshal(b, &out)
	return out
}

// ParseMatcher reads obligation.matcher; unknown fields are ignored.
func ParseMatcher(b []byte) Matcher {
	var m Matcher
	json.Unmarshal(b, &m)
	return m
}

// Words is a counterparty name's meaningful words (match.Tokens), sorted, for counterparty_words.
func Words(s string) []string {
	var out []string
	for w := range match.Tokens(s) {
		out = append(out, w)
	}
	sort.Strings(out)
	return out
}

// Expect is what the obligation expects, for scoring.
type Expect struct {
	Paise    *int64    // expected amount; nil: unknown
	From, By time.Time // the window; zero By: open
}

// Entry is a ledger entry as the matcher sees it: its posting on one registry account.
type Entry struct {
	ID          int64
	Date        time.Time
	Paise       int64 // the posting on the registry account: positive money arrived, negative it left
	RegistryID  int64
	Text        string // narration, counterparty, reference
	MerchantKey string
}

// priceChangePenalty: an amount outside the fee tolerance but inside amount_tolerance_pct scores as
// exact less this, so a clear same-day, same-merchant charge still links (and is then reported as a
// price change) while an exact one wins over it.
const priceChangePenalty = 0.1

// Score rates an entry for the obligation 0..1; 0 means it is not a candidate.
func (m Matcher) Score(x Expect, e Entry) float64 {
	switch m.Direction {
	case "credit":
		if e.Paise <= 0 {
			return 0
		}
	case "debit":
		if e.Paise >= 0 {
			return 0
		}
	}
	if m.RegistryID != nil && *m.RegistryID != e.RegistryID {
		return 0
	}
	text, hasText := m.textScore(e)
	if hasText && text == 0 {
		return 0
	}
	if !hasText && m.RegistryID == nil {
		return 0
	}
	got := abs(e.Paise)
	want := got
	penalty := 0.0
	if x.Paise != nil {
		want = *x.Paise
		if d := abs(want - got); d > match.Tolerance(want) {
			if m.AmountTolerancePct <= 0 || !hasText || text < 0.5 || float64(d)*100 > m.AmountTolerancePct*float64(want) {
				return 0
			}
			want, penalty = got, priceChangePenalty
		}
	} else if !hasText {
		return 0 // neither an amount nor a name: nothing to go on
	}
	slack := m.WindowDays
	if slack <= 0 {
		slack = match.WindowDays
	}
	wantDate := e.Date
	if !x.From.IsZero() && wantDate.Before(x.From) {
		wantDate = x.From
	}
	if !x.By.IsZero() && !m.OpenEnded && wantDate.After(x.By) {
		wantDate = x.By
	}
	d := match.DayDistance(wantDate, e.Date)
	if d > slack {
		return 0
	}
	// Inside the window the date is as good as exact; outside it, match's date score (by its own window).
	gotDate := e.Date
	if d > match.WindowDays {
		gotDate = wantDate.AddDate(0, 0, match.WindowDays)
	}
	s := match.Score(match.Candidate{WantPaise: want, GotPaise: got, WantDate: wantDate, GotDate: gotDate,
		WantText: m.wantText(), GotText: e.Text}) - penalty
	if hasText && text > 0 {
		// Merchant key or reference agreement counts as full text agreement.
		s += 0.1 * (text - match.TextScore(m.wantText(), e.Text))
	}
	if s < 0 {
		s = 0
	}
	return float64(int(s*1000+0.5)) / 1000
}

func (m Matcher) wantText() string { return strings.Join(m.CounterpartyWords, " ") }

// textScore is the text agreement 0..1 and whether the matcher has any text evidence at all.
func (m Matcher) textScore(e Entry) (float64, bool) {
	has := len(m.CounterpartyWords) > 0 || m.MerchantKey != "" || m.Reference != ""
	if !has {
		return 0, false
	}
	if m.MerchantKey != "" && strings.EqualFold(m.MerchantKey, e.MerchantKey) {
		return 1, true
	}
	if ref := normRef(m.Reference); ref != "" && strings.Contains(normRef(e.Text), ref) {
		return 1, true
	}
	return match.TextScore(m.wantText(), e.Text), true
}

func normRef(s string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(s) {
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		}
	}
	if b.Len() < 6 {
		return ""
	}
	return b.String()
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
