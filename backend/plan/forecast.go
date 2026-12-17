// Package plan looks ahead: a cash-flow forecast for each member's own accounts, sinking funds for
// the yearly costs the household already pays, and savings goals (shared ones show what each member
// put in). Everything comes from what the system already found in mail, SMS, statements and
// payments: bills, card dues, subscriptions, autopay mandates, deadlines, staff pay, pocket money
// and income that repeats. Arithmetic is code; nothing here posts to the ledger.
package plan

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/staff"
)

var IST = time.FixedZone("IST", 5*3600+1800)

// DefaultDays is how far the forecast looks unless asked; MaxDays caps it.
const (
	DefaultDays = 30
	MaxDays     = 90
)

func Rupees(p int64) string { return splitwise.Rupees(p) }

// Today is the calendar day in India, as a UTC midnight.
func Today(now time.Time) time.Time {
	n := now.In(IST)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

func ymd(t time.Time) string { return t.Format("2006-01-02") }

// Item is one money movement the forecast expects. AmountPaise is signed: in is positive.
type Item struct {
	Key         string `json:"key"`
	On          string `json:"on"`
	AmountPaise int64  `json:"amount_paise"`
	Label       string `json:"label"`
	Source      string `json:"source"` // bill, card_bill, subscription, deadline, staff, pocket_money, mandate, income, what_if
	// Sure: the amount was stated (a bill, a statement) or fixed (salary, pocket money); otherwise it
	// is the usual amount from past payments.
	Sure bool `json:"sure"`
	// Overdue: its date has passed without a payment; it is counted today.
	Overdue bool `json:"overdue,omitempty"`
}

type AccountBalance struct {
	AccountID    int64  `json:"account_id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	BalancePaise int64  `json:"balance_paise"`
	// AsOf is the date of the last balance a statement or alert stated, the books carried on from
	// there; empty: from the books alone.
	AsOf string `json:"as_of,omitempty"`
	// Unknown: no statement or alert ever stated this account's balance, so it is left out of the
	// start (books alone only hold what was read since history began, not the money already there).
	Unknown bool `json:"unknown,omitempty"`
	// Active: the account moved money in the last 60 days.
	Active bool `json:"-"`
}

// Point is the balance at the end of a day that has movements.
type Point struct {
	On           string `json:"on"`
	BalancePaise int64  `json:"balance_paise"`
}

type Forecast struct {
	From        string           `json:"from"`
	To          string           `json:"to"`
	Days        int              `json:"days"`
	Accounts    []AccountBalance `json:"accounts"`
	StartPaise  int64            `json:"start_paise"`
	InPaise     int64            `json:"in_paise"`
	OutPaise    int64            `json:"out_paise"`
	EndPaise    int64            `json:"end_paise"`
	LowestPaise int64            `json:"lowest_paise"`
	LowestOn    string           `json:"lowest_on"`
	// ShortPaise: how far below zero the lowest point goes (0 when it never does), and the first
	// day it does.
	ShortPaise int64   `json:"short_paise"`
	ShortOn    string  `json:"short_on,omitempty"`
	Items      []Item  `json:"items"`
	Points     []Point `json:"points"`
	// SetAsidePaise is what active goals and funds still want set aside this month; free to spend
	// is the lowest point less that.
	SetAsidePaise  int64    `json:"set_aside_paise"`
	FreePaise      int64    `json:"free_paise"`
	Notes          []string `json:"notes,omitempty"`
	WhatIfIncluded bool     `json:"what_if_included,omitempty"`
	// Unanchored: an account in use has no stated balance, so a shortfall can't be told apart from
	// money the books never saw arrive (no shortfall card then).
	Unanchored bool `json:"unanchored,omitempty"`
}

// WhatIf is a spend the member is thinking about ("can I afford a ₹40,000 phone on the 20th?").
type WhatIf struct {
	AmountPaise int64
	On          time.Time // zero: today
	Label       string
}

// Compute forecasts the member's own bank, wallet and cash accounts over days from today.
func Compute(ctx context.Context, q db.Q, hh, member int64, now time.Time, days int, what *WhatIf) (Forecast, error) {
	if days <= 0 {
		days = DefaultDays
	}
	if days > MaxDays {
		days = MaxDays
	}
	today := Today(now)
	to := today.AddDate(0, 0, days)
	f := Forecast{From: ymd(today), To: ymd(to), Days: days, Items: []Item{}, Points: []Point{}, Accounts: []AccountBalance{}}
	var err error
	if f.Accounts, err = balances(ctx, q, hh, member); err != nil {
		return f, err
	}
	for _, a := range f.Accounts {
		f.StartPaise += a.BalancePaise
		if a.Unknown && a.Active {
			f.Unanchored = true
		}
	}
	if f.Unanchored {
		f.Notes = append(f.Notes, "Some of your accounts have no balance from a statement or bank alert yet, so they start from zero.")
	}
	if len(f.Accounts) == 0 {
		f.Notes = append(f.Notes, "No bank account of yours is on file yet, so the forecast starts from zero.")
	}
	c := collector{ctx: ctx, q: q, hh: hh, member: member, today: today, to: to}
	for _, step := range []func() error{c.bills, c.cardBills, c.subscriptions, c.deadlines, c.staff, c.pocketMoney, c.mandates, c.income} {
		if err := step(); err != nil {
			return f, err
		}
	}
	if err := c.dropSkipped(); err != nil {
		return f, err
	}
	items := dedupeMandates(c.items)
	if what != nil && what.AmountPaise > 0 {
		on := what.On
		if on.IsZero() || on.Before(today) {
			on = today
		}
		if !on.After(to) {
			label := what.Label
			if label == "" {
				label = "The spend you asked about"
			}
			items = append(items, Item{Key: "what_if", On: ymd(on), AmountPaise: -what.AmountPaise, Label: label, Source: "what_if", Sure: true})
			f.WhatIfIncluded = true
		}
	}
	f.Items = items
	run(&f)
	set, err := SetAsideThisMonth(ctx, q, hh, member, now)
	if err != nil {
		return f, err
	}
	f.SetAsidePaise = set
	f.FreePaise = f.LowestPaise - set
	return f, nil
}

// run orders the items (by day; on the same day money out before money in, so a shortfall shows)
// and walks the balance.
func run(f *Forecast) {
	sort.SliceStable(f.Items, func(i, j int) bool {
		a, b := f.Items[i], f.Items[j]
		if a.On != b.On {
			return a.On < b.On
		}
		return a.AmountPaise < b.AmountPaise
	})
	bal := f.StartPaise
	f.LowestPaise, f.LowestOn = bal, f.From
	for i, it := range f.Items {
		bal += it.AmountPaise
		if it.AmountPaise > 0 {
			f.InPaise += it.AmountPaise
		} else {
			f.OutPaise -= it.AmountPaise
		}
		if bal < f.LowestPaise {
			f.LowestPaise, f.LowestOn = bal, it.On
		}
		if bal < 0 && f.ShortOn == "" {
			f.ShortOn = it.On
		}
		if i == len(f.Items)-1 || f.Items[i+1].On != it.On {
			f.Points = append(f.Points, Point{On: it.On, BalancePaise: bal})
		}
	}
	f.EndPaise = bal
	if f.LowestPaise < 0 {
		f.ShortPaise = -f.LowestPaise
	}
}

// balances: the member's own bank, wallet and cash accounts (not investment ones). Each starts at
// the last balance a statement or alert stated, plus the books since; with none, the books alone.
func balances(ctx context.Context, q db.Q, hh, member int64) ([]AccountBalance, error) {
	rows, err := q.Query(ctx, `SELECT a.id, COALESCE(NULLIF(r.nickname, ''), a.name), r.kind,
			b.balance_paise, to_char(b.as_of, 'YYYY-MM-DD'),
			COALESCE((SELECT SUM(p.amount_paise) FROM posting p JOIN journal_entry e ON e.id = p.entry_id
			  WHERE p.account_id = a.id AND (b.as_of IS NULL OR e.entry_date > b.as_of)), 0),
			EXISTS (SELECT 1 FROM posting p JOIN journal_entry e ON e.id = p.entry_id
			  WHERE p.account_id = a.id AND e.entry_date > now()::date - 60)
		FROM account_registry r JOIN account a ON a.id = r.account_id
		LEFT JOIN LATERAL (SELECT balance_paise, as_of FROM balance_assertion x WHERE x.account_id = a.id
		  ORDER BY as_of DESC, id DESC LIMIT 1) b ON true
		WHERE r.household_id = $1 AND r.legal_owner_member_id = $2 AND r.kind IN ('bank','wallet','cash')
		  AND r.purpose <> 'investment' AND r.archived_at IS NULL AND a.closed_on IS NULL
		ORDER BY r.id`, hh, member)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountBalance{}
	for rows.Next() {
		var a AccountBalance
		var stated *int64
		var asOf *string
		var since int64
		if err := rows.Scan(&a.AccountID, &a.Name, &a.Kind, &stated, &asOf, &since, &a.Active); err != nil {
			return nil, err
		}
		a.Name = short(a.Name)
		// History read from a date on holds no opening balance: books alone said -₹6,42,316 for a
		// bank account with lakhs in it (prod 2026-12-16). Without a stated balance, start from zero.
		if stated != nil {
			a.BalancePaise = *stated + since
			a.AsOf = *asOf
		} else {
			a.Unknown = true
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// short drops the ledger path from an account name: "Assets:Bank:HDFC 2210" -> "HDFC 2210".
func short(name string) string {
	if i := strings.LastIndex(name, ":"); i >= 0 {
		return name[i+1:]
	}
	return name
}

type collector struct {
	ctx       context.Context
	q         db.Q
	hh        int64
	member    int64
	today, to time.Time
	items     []Item
}

func (c *collector) add(it Item) { c.items = append(c.items, it) }

// place puts an occurrence on the forecast: past due (within grace days) counts today.
func (c *collector) place(d time.Time, grace int) (time.Time, bool, bool) {
	if d.After(c.to) {
		return d, false, false
	}
	if d.Before(c.today) {
		if c.today.Sub(d) > time.Duration(grace)*24*time.Hour {
			return d, false, false
		}
		return c.today, true, true
	}
	return d, false, true
}

func (c *collector) bills() error {
	rows, err := c.q.Query(c.ctx, `SELECT id, name, cadence, due_day, next_due_on, expected_paise, billed_paise,
			billed_due_on, last_paid_paise
		FROM household_bill WHERE household_id = $1 AND active AND payer_member_id = $2`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name, cadence string
		var dueDay int
		var next time.Time
		var expected, billed, lastPaid *int64
		var billedDue *time.Time
		if err := rows.Scan(&id, &name, &cadence, &dueDay, &next, &expected, &billed, &billedDue, &lastPaid); err != nil {
			return err
		}
		for d, n := next, 0; !d.After(c.to) && n < 12; d, n = bills.Next(d, cadence, dueDay), n+1 {
			on, overdue, ok := c.place(d, 20)
			if !ok {
				continue
			}
			amt, sure := int64(0), false
			switch {
			case billed != nil && billedDue != nil && billedDue.Equal(d):
				amt, sure = *billed, true
			case expected != nil:
				amt = *expected
			case lastPaid != nil:
				amt = *lastPaid
			}
			if amt <= 0 {
				continue
			}
			c.add(Item{Key: fmt.Sprintf("bill:%d@%s", id, ymd(d)), On: ymd(on), AmountPaise: -amt, Label: name,
				Source: "bill", Sure: sure, Overdue: overdue})
		}
	}
	return rows.Err()
}

// cardBills: open card bills (from statement SMS, email or PDF) the member is asked to pay, less
// what has already been paid towards them.
func (c *collector) cardBills() error {
	rows, err := c.q.Query(c.ctx, `SELECT o.id, COALESCE(o.counterparty, 'Card bill'), o.expected_paise, o.due_by,
			COALESCE((SELECT SUM(p.amount_paise) FROM obligation_match m JOIN posting p ON p.entry_id = m.entry_id
			  WHERE m.obligation_id = o.id AND p.amount_paise > 0), 0),
			(SELECT COALESCE(NULLIF(r.nickname, ''), r.institution || COALESCE(' ' || r.last4, '')) FROM account_registry r
			  WHERE r.id = (o.matcher->>'registry_id')::bigint)
		FROM obligation o WHERE o.household_id = $1 AND o.member_id = $2 AND o.kind = 'card_bill'
		  AND o.status IN ('open','escalated') AND o.expected_paise > 0 AND o.due_by IS NOT NULL`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, expected, paid int64
		var who string
		var due time.Time
		var card *string
		if err := rows.Scan(&id, &who, &expected, &due, &paid, &card); err != nil {
			return err
		}
		left := expected - paid
		on, overdue, ok := c.place(due, 30)
		if left <= 0 || !ok {
			continue
		}
		label := "Card bill"
		if card != nil && strings.TrimSpace(*card) != "" {
			label = strings.TrimSpace(*card) + " card bill"
		}
		c.add(Item{Key: fmt.Sprintf("card_bill:%d", id), On: ymd(on), AmountPaise: -left, Label: label, Source: "card_bill",
			Sure: true, Overdue: overdue})
	}
	return rows.Err()
}

// subscriptions charged to a bank account (ones on a card arrive with the card bill instead), not
// ones the member said they are cancelling.
func (c *collector) subscriptions() error {
	rows, err := c.q.Query(c.ctx, `SELECT o.id, COALESCE(o.counterparty, 'Subscription'), o.expected_paise, o.due_by,
			COALESCE(o.matcher->>'recurrence', 'monthly')
		FROM obligation o
		LEFT JOIN account_registry r ON r.id = (o.matcher->>'registry_id')::bigint
		LEFT JOIN subscription_info si ON si.obligation_id = o.id
		WHERE o.household_id = $1 AND o.member_id = $2 AND o.kind = 'subscription' AND o.status IN ('open','escalated')
		  AND o.expected_paise > 0 AND o.due_by IS NOT NULL AND COALESCE(r.kind, 'bank') <> 'card'
		  AND si.verdict IS DISTINCT FROM 'cancel'`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, amt int64
		var name, rec string
		var due time.Time
		if err := rows.Scan(&id, &name, &amt, &due, &rec); err != nil {
			return err
		}
		months := 1
		if rec == "yearly" {
			months = 12
		}
		for d, n := due, 0; !d.After(c.to) && n < 4; d, n = due.AddDate(0, months*(n+1), 0), n+1 {
			on, overdue, ok := c.place(d, 7)
			if !ok {
				continue
			}
			c.add(Item{Key: fmt.Sprintf("subscription:%d@%s", id, ymd(d)), On: ymd(on), AmountPaise: -amt, Label: name,
				Source: "subscription", Overdue: overdue})
		}
	}
	return rows.Err()
}

// deadlines with an amount: premiums, SIPs, property tax... An FD maturing is money coming in.
func (c *collector) deadlines() error {
	rows, err := c.q.Query(c.ctx, `SELECT id, kind, title, due_on, recurrence, amount_paise FROM family_deadline
		WHERE household_id = $1 AND responsible_member_id = $2 AND status = 'active' AND amount_paise > 0`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, amt int64
		var kind, title, rec string
		var due time.Time
		if err := rows.Scan(&id, &kind, &title, &due, &rec, &amt); err != nil {
			return err
		}
		sign := int64(-1)
		if kind == "fd_maturity" {
			sign = 1
		}
		for d, n := due, 0; !d.After(c.to) && n < 12; n++ {
			if on, overdue, ok := c.place(d, 7); ok && !(sign > 0 && overdue) {
				c.add(Item{Key: fmt.Sprintf("deadline:%d@%s", id, ymd(d)), On: ymd(on), AmountPaise: sign * amt, Label: title,
					Source: "deadline", Sure: true, Overdue: overdue})
			}
			if rec == "none" {
				break
			}
			d = deadlines.Next(d, rec, due.Day())
		}
	}
	return rows.Err()
}

// staff: each person's monthly salary on their pay day, unless this month's is already paid.
func (c *collector) staff() error {
	rows, err := c.q.Query(c.ctx, `SELECT s.id, s.name, s.salary_paise, s.pay_day,
			COALESCE((SELECT array_agg(DISTINCT to_char(e.period, 'YYYY-MM')) FROM staff_event e
			  WHERE e.staff_id = s.id AND e.kind = 'salary' AND e.status = 'paid' AND e.period IS NOT NULL), '{}')
		FROM staff s WHERE s.household_id = $1 AND s.employer_member_id = $2 AND s.status = 'active'
		  AND s.salary_paise > 0 AND s.pay_day IS NOT NULL`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var st staff.Staff
		var salary int64
		var payDay int
		var paid []string
		if err := rows.Scan(&st.ID, &st.Name, &salary, &payDay, &paid); err != nil {
			return err
		}
		done := map[string]bool{}
		for _, p := range paid {
			done[p] = true
		}
		for m := time.Date(c.today.Year(), c.today.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(c.to); m = m.AddDate(0, 1, 0) {
			if done[m.Format("2006-01")] {
				continue
			}
			d := dayIn(m, payDay)
			on, overdue, ok := c.place(d, 10)
			if !ok {
				continue
			}
			c.add(Item{Key: fmt.Sprintf("staff:%d@%s", st.ID, m.Format("2006-01")), On: ymd(on), AmountPaise: -salary,
				Label: st.Name + "'s salary", Source: "staff", Sure: true, Overdue: overdue})
		}
	}
	return rows.Err()
}

// dayIn is the day of month m, clamped to its length.
func dayIn(m time.Time, day int) time.Time {
	last := time.Date(m.Year(), m.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > last {
		day = last
	}
	return time.Date(m.Year(), m.Month(), day, 0, 0, 0, 0, time.UTC)
}

// pocketMoney the member pays others, from tomorrow (today's is handled by its own card).
func (c *collector) pocketMoney() error {
	rows, err := c.q.Query(c.ctx, `SELECT a.id, m.display_name, a.amount_paise, a.period, a.day FROM allowance a
		JOIN member m ON m.id = a.member_id
		WHERE a.household_id = $1 AND a.payer_member_id = $2 AND a.status = 'active'`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, amt int64
		var who, period string
		var day int
		if err := rows.Scan(&id, &who, &amt, &period, &day); err != nil {
			return err
		}
		for d := c.today.AddDate(0, 0, 1); !d.After(c.to); d = d.AddDate(0, 0, 1) {
			hit := (period == "monthly" && d.Day() == day) || (period == "weekly" && isoWeekday(d) == day)
			if hit {
				c.add(Item{Key: fmt.Sprintf("pocket_money:%d@%s", id, ymd(d)), On: ymd(d), AmountPaise: -amt,
					Label: who + "'s pocket money", Source: "pocket_money", Sure: true})
			}
		}
	}
	return rows.Err()
}

func isoWeekday(d time.Time) int {
	w := int(d.Weekday())
	if w == 0 {
		return 7
	}
	return w
}

// mandates: autopay on the member's bank accounts that no subscription already expects (SIPs,
// EMIs, insurance on auto-debit), a month or a year after the last charge.
func (c *collector) mandates() error {
	rows, err := c.q.Query(c.ctx, `SELECT m.id, m.payee, m.amount_paise, COALESCE(m.recurrence, 'monthly'),
			COALESCE(m.last_charged_on, m.first_seen_on)
		FROM mandate m LEFT JOIN account_registry r ON r.id = m.registry_id
		WHERE m.household_id = $1 AND m.member_id = $2 AND m.status = 'active' AND m.amount_paise > 0
		  AND m.obligation_id IS NULL AND COALESCE(r.kind, 'bank') <> 'card'`, c.hh, c.member)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, amt int64
		var payee, rec string
		var last time.Time
		if err := rows.Scan(&id, &payee, &amt, &rec, &last); err != nil {
			return err
		}
		months := 1
		if rec == "yearly" {
			months = 12
		}
		for n := 1; n <= 24; n++ {
			d := last.AddDate(0, months*n, 0)
			if d.After(c.to) {
				break
			}
			if d.Before(c.today) {
				continue
			}
			if payee == "" {
				payee = "Autopay"
			}
			c.add(Item{Key: fmt.Sprintf("mandate:%d@%s", id, ymd(d)), On: ymd(d), AmountPaise: -amt, Label: payee, Source: "mandate"})
		}
	}
	return rows.Err()
}

// income: credits to the member's own bank accounts from the same payer, about the same amount,
// around the same day, in at least two of the last four months and once in the last 45 days
// (salary, rent received, a pension). Transfers between household accounts never count.
func (c *collector) income() error {
	clearing, err := ledger.SystemAccount(c.ctx, c.q, c.hh, ledger.KeyTransfers)
	if err != nil {
		return err
	}
	rows, err := c.q.Query(c.ctx, `SELECT COALESCE(NULLIF(p.merchant_key, ''), 'name:' || lower(p.counterparty)),
			COALESCE(p.counterparty, ''), p.amount_paise, p.occurred_on
		FROM txn_proposal p JOIN account_registry r ON r.id = p.registry_id
		WHERE p.household_id = $1 AND r.legal_owner_member_id = $2 AND r.kind = 'bank' AND p.direction = 'credit'
		  AND p.status <> 'rejected' AND p.occurred_on >= $3::date - 125 AND p.amount_paise >= 200000
		  AND COALESCE(NULLIF(p.merchant_key, ''), p.counterparty) IS NOT NULL
		  AND p.category_account_id IS DISTINCT FROM $4
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE t.in_entry_id = p.entry_id)
		ORDER BY 1, p.occurred_on`, c.hh, c.member, c.today, clearing)
	if err != nil {
		return err
	}
	type payer struct {
		name    string
		amounts []int64
		days    []time.Time
	}
	by := map[string]*payer{}
	var order []string
	for rows.Next() {
		var key, name string
		var amt int64
		var on time.Time
		if err := rows.Scan(&key, &name, &amt, &on); err != nil {
			rows.Close()
			return err
		}
		p := by[key]
		if p == nil {
			p = &payer{name: name}
			by[key] = p
			order = append(order, key)
		}
		p.amounts = append(p.amounts, amt)
		p.days = append(p.days, on)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range order {
		p := by[key]
		amt, payDay, ok := staff.Monthly(p.amounts, p.days)
		if !ok || c.today.Sub(p.days[len(p.days)-1]) > 45*24*time.Hour {
			continue
		}
		name := strings.TrimSpace(p.name)
		if name == "" {
			name = strings.TrimPrefix(strings.TrimPrefix(key, "vpa:"), "name:")
		}
		for m := time.Date(c.today.Year(), c.today.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(c.to); m = m.AddDate(0, 1, 0) {
			d := dayIn(m, payDay)
			if receivedNear(p.days, d) {
				continue
			}
			if d.Before(c.today) {
				// Late this month: expect it in the next few days rather than not at all.
				if c.today.Sub(d) > 10*24*time.Hour {
					continue
				}
				d = c.today.AddDate(0, 0, 1)
			}
			if d.After(c.to) {
				continue
			}
			c.add(Item{Key: fmt.Sprintf("income:%s@%s", key, m.Format("2006-01")), On: ymd(d), AmountPaise: amt,
				Label: "From " + name, Source: "income"})
		}
	}
	return nil
}

// receivedNear: a credit already came within 10 days of d.
func receivedNear(days []time.Time, d time.Time) bool {
	for _, x := range days {
		if diff := x.Sub(d); diff > -10*24*time.Hour && diff < 10*24*time.Hour {
			return true
		}
	}
	return false
}

// dropSkipped removes items the member said are paid, not due or not regular.
func (c *collector) dropSkipped() error {
	rows, err := c.q.Query(c.ctx, `SELECT item_key FROM forecast_skip WHERE household_id = $1 AND member_id = $2
		AND (until IS NULL OR until >= $3)`, c.hh, c.member, c.today)
	if err != nil {
		return err
	}
	skip := map[string]bool{}
	var k string
	for rows.Next() {
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		skip[k] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	kept := c.items[:0]
	for _, it := range c.items {
		base, _, _ := strings.Cut(it.Key, "@")
		if skip[it.Key] || skip[base] {
			continue
		}
		kept = append(kept, it)
	}
	c.items = kept
	return nil
}

// dedupeMandates drops an autopay occurrence that another item already covers: the same amount
// (within 5%) going out within 5 days, such as a SIP that is also on the deadline calendar.
func dedupeMandates(items []Item) []Item {
	out := make([]Item, 0, len(items))
	for i, it := range items {
		if it.Source == "mandate" {
			dup := false
			for j, o := range items {
				if j == i || o.Source == "mandate" || o.AmountPaise >= 0 {
					continue
				}
				if closeAmount(it.AmountPaise, o.AmountPaise) && daysApart(it.On, o.On) <= 5 {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
		}
		out = append(out, it)
	}
	return out
}

func closeAmount(a, b int64) bool {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	d := a - b
	if d < 0 {
		d = -d
	}
	return d*20 <= b
}

func daysApart(a, b string) int {
	x, err1 := time.Parse("2006-01-02", a)
	y, err2 := time.Parse("2006-01-02", b)
	if err1 != nil || err2 != nil {
		return 1 << 20
	}
	d := int(x.Sub(y).Hours() / 24)
	if d < 0 {
		d = -d
	}
	return d
}

// Skip records what the member said about an item: until nil means it is never counted again.
func Skip(ctx context.Context, q db.Q, hh, member int64, key string, until *time.Time, reason string) error {
	if key == "" || len(key) > 200 {
		return ErrInvalid
	}
	_, err := q.Exec(ctx, `INSERT INTO forecast_skip (household_id, member_id, item_key, until, reason) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (member_id, item_key) DO UPDATE SET until = EXCLUDED.until, reason = EXCLUDED.reason, created_at = now()`,
		hh, member, key, until, reason)
	return err
}
