package oblig

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Recurring-debit detection (DetectSubscriptions).
const (
	recurMin       = 3  // at least this many charges in a row
	recurAmountPct = 10 // each within this percentage of the latest
	subPricePct    = 25 // a later charge this far off still matches (and is reported as a price change)
)

// cadence: the gap between two charges, in days, for each recurrence.
var cadence = map[string][2]int{"monthly": {25, 35}, "yearly": {350, 380}}

// debit is a past charge on a household account.
type debit struct {
	Entry
	name string // counterparty as captured, else the narration
	key  string // merchant key, else the narration's words
}

// recurrenceOf finds a recurring run at the end of one merchant's charges (date order): the latest
// charges, at least recurMin of them, a month (or a year) apart, each amount within recurAmountPct of
// the latest. It returns the run and its recurrence.
func recurrenceOf(ds []debit) ([]debit, string) {
	n := len(ds)
	if n < recurMin {
		return nil, ""
	}
	last := ds[n-1]
	gap := func(a, b debit) int { return int(b.Date.Sub(a.Date).Hours() / 24) }
	for _, name := range []string{"monthly", "yearly"} {
		c := cadence[name]
		run := []debit{last}
		for i := n - 2; i >= 0; i-- {
			g := gap(ds[i], run[0])
			if g < c[0] {
				continue // a second charge inside the period (e.g. an add-on): not part of the run
			}
			if g > c[1] || abs(abs(ds[i].Paise)-abs(last.Paise))*100 > recurAmountPct*abs(last.Paise) {
				break
			}
			run = append([]debit{ds[i]}, run...)
		}
		if len(run) >= recurMin {
			return run, name
		}
	}
	return nil, ""
}

// DetectSubscriptions opens a subscription obligation for each merchant charged on a household
// account at least three times in a row, a month (or a year) apart, at a similar amount (±10%),
// whose next charge is still ahead (or only just due). The charges found are recorded against it, and
// the obligation expects the next one a period after the latest. Merchants are recognised by the
// capture merchant key, else by the narration's words. Idempotent: one obligation per account and
// merchant, and none for a merchant an open subscription already covers (e.g. from a mandate SMS).
func DetectSubscriptions(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	t := today(now)
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, p.amount_paise, r.id, e.narration,
		  COALESCE((SELECT tp.counterparty FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.counterparty IS NOT NULL
		    ORDER BY tp.id LIMIT 1), ''),
		  COALESCE((SELECT tp.merchant_key FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.merchant_key IS NOT NULL
		    ORDER BY tp.id LIMIT 1), '')
		FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE e.household_id = $1 AND r.household_id = $1 AND p.amount_paise < 0 AND e.entry_date >= $2
		  AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM obligation_match m WHERE m.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer x WHERE x.out_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		ORDER BY e.entry_date, e.id`, hh, t.AddDate(-3, 0, 0))
	if err != nil {
		return 0, err
	}
	groups := map[string][]debit{}
	var d debit
	var narration, cp string
	if _, err := pgx.ForEachRow(rows, []any{&d.ID, &d.Date, &d.Paise, &d.RegistryID, &narration, &cp, &d.MerchantKey}, func() error {
		x := d
		x.Text = strings.TrimSpace(narration + " " + cp)
		x.name = strings.TrimSpace(cp)
		if x.name == "" {
			x.name = strings.TrimSpace(narration)
		}
		x.key = x.MerchantKey
		if x.key == "" {
			w := Words(narration)
			if len(w) == 0 {
				return nil
			}
			x.key = "words:" + strings.Join(w, " ")
		}
		k := fmt.Sprintf("%d|%s", x.RegistryID, x.key)
		groups[k] = append(groups[k], x)
		return nil
	}); err != nil {
		return 0, err
	}
	open, err := loadOpen(ctx, q, hh, Subscription)
	if err != nil {
		return 0, err
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	opened := 0
	for _, k := range keys {
		run, rec := recurrenceOf(groups[k])
		if run == nil {
			continue
		}
		last := run[len(run)-1]
		if investmentRe.MatchString(last.name + " " + last.Text) {
			continue // a SIP or a broker pay-in is saving, not a subscription (prod 2026-12-16: NJ ₹5,000 a month)
		}
		next := nextPeriod(last.Date, rec)
		if t.After(next.AddDate(0, 0, missedAfterDays)) {
			continue // it stopped: the next charge is long overdue
		}
		if covered(open, last) {
			continue
		}
		reg := last.RegistryID
		m := Matcher{Direction: "debit", RegistryID: &reg, CounterpartyWords: Words(last.name),
			AmountTolerancePct: subPricePct, Recurrence: rec}
		if !strings.HasPrefix(last.key, "words:") {
			m.MerchantKey = last.key
		}
		if len(m.CounterpartyWords) == 0 && m.MerchantKey == "" {
			continue
		}
		amount := abs(last.Paise)
		member, err := managerOf(ctx, q, reg)
		if err != nil {
			return opened, err
		}
		per := "month"
		if rec == "yearly" {
			per = "year"
		}
		id, isNew, err := Open(ctx, q, Obligation{HouseholdID: hh, MemberID: &member, Kind: Subscription,
			Title:         fmt.Sprintf("Subscription: %s, %s a %s", last.name, splitwise.Rupees(amount), per),
			ExpectedPaise: &amount, DueBy: &next, Counterparty: last.name, Matcher: m.Map(), OpenedBy: "system",
			DedupeKey: fmt.Sprintf("subscription:%d:%s", reg, last.key)})
		if err != nil {
			return opened, err
		}
		if !isNew {
			continue
		}
		opened++
		one := 1.0
		for _, r := range run {
			if _, err := recordMatch(ctx, q, id, r.ID, &one, "auto"); err != nil {
				return opened, err
			}
		}
		open = append(open, row{id: id, kind: Subscription, expected: &amount, matcher: m, counterparty: last.name})
	}
	return opened, nil
}

// investmentRe: payees whose monthly debits are investments (SIPs, broker and fund pay-ins), never
// subscriptions to cancel.
var investmentRe = regexp.MustCompile(`(?i)\b(?:sip|mutual\s*funds?|nj\s*ind(?:ia|ta)|njindia|groww|zerodha|kuvera|upstox|angel\s*one|icici\s*direct|amc|invest(?:ment|ments)?|nps|ppf|recurring\s+deposit|fixed\s+deposit|insurance|lic)\b`)

// IsInvestment: the name is an investment payee (a SIP, a broker or fund pay-in, a premium).
func IsInvestment(name string) bool { return investmentRe.MatchString(name) }

// covered: an open subscription already expects this merchant's charges.
func covered(open []row, d debit) bool {
	for _, o := range open {
		m := o.matcher
		if m.RegistryID != nil && *m.RegistryID != d.RegistryID {
			continue
		}
		sameName := (m.MerchantKey != "" && m.MerchantKey == d.MerchantKey) ||
			match.TextScore(strings.Join(m.CounterpartyWords, " "), d.Text) >= 0.5
		near := o.expected == nil || abs(abs(d.Paise)-*o.expected)*100 <= subPricePct*(*o.expected)
		if sameName && near {
			return true
		}
	}
	return false
}
