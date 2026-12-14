package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/features"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/ais"
	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/found"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invtrack"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/sources"
	"github.com/kairavsheth/money-agent/backend/staff"
	"github.com/kairavsheth/money-agent/backend/tax"
)

// Record tools: what the household owes and is owed, what's due, what it holds. Every one runs as
// the member under row-level security (sources reads the household only after the member is shown
// to see the entry), and every amount goes out already written as rupees so the grounding rule holds.

func noArgs() json.RawMessage {
	return json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {}}`)
}

var recordTools = []router.Tool{
	{Name: "list_dues", Description: "Money the system is tracking as owed to or by the member: refunds not back yet, " +
		"card bills (total and minimum due), settlements with people, reimbursements, subscriptions and their next " +
		"charge, return windows. Open ones by default, each with days left (negative: overdue), who it is with and what " +
		"was matched against it so far.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "kind": {"type": "string", "enum": ["refund", "card_bill", "settlement", "reimbursement", "subscription", "return_window", "any"]},
  "status": {"type": "string", "enum": ["open", "closed", "all"]}}}`)},
	{Name: "list_bills", Description: "The household's recurring bills (electricity, gas, broadband, maintenance, " +
		"rent, school fees, water, postpaid mobile...): who pays each, the expected amount, next due date and days left, " +
		"the latest bill the biller sent (billed amount and its due date) when found from email or SMS, the last payment, " +
		"the recent due dates paid or missed, and bills found in mail, SMS or payments still waiting for someone to say who pays.",
		Schema: noArgs()},
	{Name: "list_deadlines", Description: "The family deadline calendar: insurance renewals and premiums, FD " +
		"maturities, SIP dates, property tax, vehicle insurance and PUC, fee deadlines. Each with the member responsible, " +
		"the date, days left (negative: overdue), how it repeats, any amount, and whether it was found from a notice; plus " +
		"deadlines found in mail or SMS still waiting for someone to say who takes care of them.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "within_days": {"type": "integer", "minimum": 1, "maximum": 730, "description": "Only deadlines due within this many days (overdue ones always). Default 90."}}}`)},
	{Name: "account_balances", Description: "Each account the member can see with its balance in the books " +
		"(from the entries they can see) and the last balance a statement or bank alert stated, with its date. For " +
		"cards and loans the balance is what is owed.", Schema: noArgs()},
	{Name: "cash_floats", Description: "Cash handed from one member to another (\"gave Mom ₹5,000\") that the member " +
		"gave or holds: given so far, spent from it, spends waiting for an answer, what is left, and whether it is low.",
		Schema: noArgs()},
	{Name: "domestic_staff", Description: "People who work for the household (cook, driver, help...): role, who pays " +
		"them, monthly salary, pay day, cash or UPI, this month's pay (leave days, leave cut, advance held back, bonus " +
		"owed, net, paid or not), advance still to recover, and their recent salary, advance, bonus and leave records. " +
		"Also people found from payments who may be staff (status suggested).", Schema: noArgs()},
	{Name: "budget_status", Description: "Budgets of any kind (trips, events, projects, renovations): spent, budget, " +
		"left, percent spent, days gone and days left, spending per day so far and the total on course by the end " +
		"date. Active and proposed by default.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "name": {"type": "string", "description": "Part of a budget's name. Default: all."},
  "status": {"type": "string", "enum": ["active", "proposed", "closed", "all"]}}}`)},
	{Name: "holdings", Description: "The member's own investments (shares, ETFs, mutual funds): units, cost, the " +
		"latest price and its date, value and unrealised gain for each, the totals, and the cash balance at each " +
		"broker.", Schema: noArgs()},
	{Name: "tax_status", Description: "The member's capital gains for a financial year: each sale's proceeds, cost " +
		"and gain before tax rules, the totals, and the latest tax computations with their figures (or why tax figures " +
		"are not available yet).",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "fy": {"type": "string", "description": "Financial year like 2026-27. Default: the current one."}}}`)},
	{Name: "investment_income", Description: "The member's SIPs (scheme, amount, SIP date, active or stopped, last paid, " +
		"next due, instalments failed or missed in the last year), a financial year's dividends (company, record and payment " +
		"dates, gross, TDS, net, received / expected / missing), IPO bids of the last six months (amount blocked, shares " +
		"allotted, amount debited, whether money is still blocked), and the year's AIS check: each figure the tax department " +
		"has (dividends per company, interest per bank, sales of securities) against the books, which ones differ and which " +
		"the member settled, plus AIS lines not compared (salary, rent, purchases) and AIS TDS. All found from mail, SMS, " +
		"statements and the AIS itself.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "fy": {"type": "string", "description": "Financial year like 2025-26 for dividends and the AIS. Default: the current one."}}}`)},
	{Name: "card_statements", Description: "Each credit card the member can see: its latest statement (from the " +
		"bank's statement SMS or email, or an imported statement PDF) with the total due, minimum due, due date and days " +
		"left, what has been paid towards it and what is still due, a warning when only the minimum would leave interest " +
		"running, and its reward points (balance, points expiring and when). Also statements and points for cards not " +
		"on file yet.", Schema: noArgs()},
	{Name: "transaction_sources", Description: "Where each transaction came from and what it was matched with: " +
		"the SMS, notification, email, statement line, Splitwise expense or dictation behind it, the facts each " +
		"gave, the place, and links (the refund or bill it closed, the other side of a transfer).",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["entry_ids"], "properties": {
  "entry_ids": {"type": "array", "minItems": 1, "maxItems": 5, "items": {"type": "integer"}}}}`)},
}

// runRecord runs a record tool; ok is false when the name isn't one.
func (s *session) runRecord(ctx context.Context, c router.ToolCall) (out any, ok bool, err error) {
	ok = true
	switch c.Name {
	case "list_dues":
		var in struct{ Kind, Status string }
		if err = json.Unmarshal(c.Input, &in); err == nil {
			out, err = s.dues(ctx, in.Kind, in.Status)
		}
	case "list_bills":
		out, err = s.bills(ctx)
	case "list_deadlines":
		var in struct {
			WithinDays int `json:"within_days"`
		}
		if err = json.Unmarshal(c.Input, &in); err == nil {
			out, err = s.deadlines(ctx, in.WithinDays)
		}
	case "account_balances":
		out, err = s.balances(ctx)
	case "cash_floats":
		out, err = s.floats(ctx)
	case "domestic_staff":
		out, err = s.staff(ctx)
	case "budget_status":
		var in struct{ Name, Status string }
		if err = json.Unmarshal(c.Input, &in); err == nil {
			out, err = s.budgets(ctx, in.Name, in.Status)
		}
	case "holdings":
		out, err = s.holdings(ctx)
	case "tax_status":
		if !features.Tax() {
			return nil, true, errors.New("tax calculations are turned off in this household")
		}
		var in struct {
			FY string `json:"fy"`
		}
		if err = json.Unmarshal(c.Input, &in); err == nil {
			out, err = s.taxStatus(ctx, in.FY)
		}
	case "investment_income":
		var in struct {
			FY string `json:"fy"`
		}
		if err = json.Unmarshal(c.Input, &in); err == nil {
			out, err = s.investmentIncome(ctx, in.FY)
		}
	case "card_statements":
		out, err = s.cardStatements(ctx)
	case "list_subscriptions":
		out, err = s.subscriptions(ctx)
	case "list_purchases":
		out, err = s.purchases(ctx)
	case "medical_claims":
		out, err = s.medicalClaims(ctx)
	case "emergency_info":
		out, err = s.emergencyInfo(ctx)
	case "transaction_sources":
		var in struct {
			EntryIDs []int64 `json:"entry_ids"`
		}
		if err = json.Unmarshal(c.Input, &in); err == nil {
			out, err = s.sources(ctx, in.EntryIDs)
		}
	default:
		ok = false
	}
	return
}

// asMember runs f under the member's row-level security.
func (s *session) asMember(ctx context.Context, f func(tx pgx.Tx) error) error {
	return db.AsMember(ctx, s.app, s.hh, s.member, f)
}

func memberNames(ctx context.Context, tx pgx.Tx, hh int64) (map[int64]string, error) {
	rows, err := tx.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1`, hh)
	if err != nil {
		return nil, err
	}
	out := map[int64]string{}
	var id int64
	var name string
	_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error { out[id] = name; return nil })
	return out, err
}

// daysLeft counts calendar days from today to a YYYY-MM-DD date.
func (s *session) daysLeft(day string) (int, bool) {
	t, err := time.ParseInLocation("2006-01-02", day[:min(len(day), 10)], IST)
	if err != nil {
		return 0, false
	}
	return int(t.Sub(s.today()).Hours() / 24), true
}

func rupeesPtr(p *int64) any {
	if p == nil {
		return nil
	}
	return Rupees(*p)
}

func (s *session) dues(ctx context.Context, kind, status string) (any, error) {
	statuses := []string{"open", "escalated"}
	switch status {
	case "closed":
		statuses = []string{"closed", "cancelled"}
	case "all":
		statuses = []string{"open", "escalated", "closed", "cancelled"}
	}
	if kind == "any" {
		kind = ""
	}
	list := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		names, err := memberNames(ctx, tx, s.hh)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT o.id, o.kind, COALESCE(o.counterparty, ''), o.expected_paise,
				to_char(o.due_by, 'YYYY-MM-DD'), o.status, o.opened_by, o.member_id, o.matcher,
				to_char(o.created_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD'),
				to_char(o.closed_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD'),
				COALESCE((SELECT array_agg(m.entry_id ORDER BY m.id) FROM obligation_match m
				  WHERE m.obligation_id = o.id AND m.entry_id IS NOT NULL), '{}'),
				COALESCE((SELECT SUM(p.amount_paise) FROM obligation_match m JOIN posting p ON p.entry_id = m.entry_id
				  WHERE m.obligation_id = o.id AND p.amount_paise > 0), 0)
			FROM obligation o WHERE o.household_id = $1 AND o.status = ANY($2) AND ($3 = '' OR o.kind = $3)
			ORDER BY o.due_by NULLS LAST, o.id LIMIT 60`, s.hh, statuses, kind)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var k, who, st, by, opened string
			var amt *int64
			var due, closed *string
			var member *int64
			var matcher []byte
			var matched []int64
			var matchedTotal int64
			if err := rows.Scan(&id, &k, &who, &amt, &due, &st, &by, &member, &matcher, &opened, &closed, &matched, &matchedTotal); err != nil {
				return err
			}
			d := map[string]any{"id": id, "kind": k, "with": who, "status": st, "opened_on": opened, "opened_by": by}
			if amt != nil {
				d["amount"] = Rupees(*amt)
			}
			if due != nil {
				d["due_by"] = *due
				if n, ok := s.daysLeft(*due); ok && (st == "open" || st == "escalated") {
					d["days_left"] = n
				}
			}
			if closed != nil {
				d["closed_on"] = *closed
			}
			if member != nil {
				d["for"] = names[*member]
			}
			var m struct {
				MinimumPaise *int64 `json:"minimum_paise"`
				Recurrence   string `json:"recurrence"`
			}
			_ = json.Unmarshal(matcher, &m)
			if m.MinimumPaise != nil {
				d["minimum_due"] = Rupees(*m.MinimumPaise)
			}
			if m.Recurrence != "" {
				d["repeats"] = m.Recurrence
			}
			if len(matched) > 0 {
				d["matched_entry_ids"] = matched
				d["matched_total"] = Rupees(matchedTotal)
				if amt != nil && (st == "open" || st == "escalated") && *amt > matchedTotal {
					d["still_due"] = Rupees(*amt - matchedTotal)
				}
			}
			list = append(list, d)
		}
		return rows.Err()
	})
	return map[string]any{"today": s.today().Format("2006-01-02"), "dues": list}, err
}

// foundWaiting are bills or deadlines read from mail, SMS or payments that nobody has said who pays.
func foundWaiting(ctx context.Context, tx pgx.Tx, hh int64, what string) ([]map[string]any, error) {
	rows, err := found.Pending(ctx, tx, hh)
	out := []map[string]any{}
	for _, n := range rows {
		if n.What != what {
			continue
		}
		d := map[string]any{"label": n.Label, "kind": n.Kind}
		if n.AmountPaise != nil {
			d["amount"] = Rupees(*n.AmountPaise)
		}
		if n.DueOn != nil {
			d["due_on"] = *n.DueOn
		}
		out = append(out, d)
	}
	return out, err
}

func (s *session) bills(ctx context.Context) (any, error) {
	list := []map[string]any{}
	var waiting []map[string]any
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		names, err := memberNames(ctx, tx, s.hh)
		if err != nil {
			return err
		}
		bs, err := bills.List(ctx, tx)
		if err != nil {
			return err
		}
		for _, b := range bs {
			if !b.Active {
				continue
			}
			d := map[string]any{"id": b.ID, "name": b.Name, "kind": b.Kind, "payer": names[b.PayerMemberID],
				"repeats": b.Cadence, "next_due": b.NextDueOn}
			if n, ok := s.daysLeft(b.NextDueOn); ok {
				d["days_left"] = n
			}
			if b.ExpectedPaise != nil {
				d["expected"] = Rupees(*b.ExpectedPaise)
			}
			if b.LastPaidPaise != nil {
				d["last_paid"] = Rupees(*b.LastPaidPaise)
			}
			if b.LastPaidOn != nil {
				d["last_paid_on"] = *b.LastPaidOn
			}
			if b.BilledPaise != nil {
				d["billed"] = Rupees(*b.BilledPaise)
			}
			if b.BilledDueOn != nil {
				d["billed_due_on"] = *b.BilledDueOn
			}
			if b.Source == "found" {
				d["found_from_sources"] = true
			}
			rows, err := tx.Query(ctx, `SELECT to_char(due_on, 'YYYY-MM-DD'), status, amount_paise, entry_id FROM bill_cycle
				WHERE bill_id = $1 ORDER BY due_on DESC LIMIT 6`, b.ID)
			if err != nil {
				return err
			}
			cycles := []map[string]any{}
			var due, st string
			var amt, entry *int64
			if _, err := pgx.ForEachRow(rows, []any{&due, &st, &amt, &entry}, func() error {
				c := map[string]any{"due_on": due, "status": st}
				if amt != nil {
					c["amount"] = Rupees(*amt)
				}
				if entry != nil {
					c["entry_id"] = *entry
				}
				cycles = append(cycles, c)
				return nil
			}); err != nil {
				return err
			}
			d["recent"] = cycles
			list = append(list, d)
		}
		waiting, err = foundWaiting(ctx, tx, s.hh, "bill")
		return err
	})
	return map[string]any{"today": s.today().Format("2006-01-02"), "bills": list, "found_waiting": waiting}, err
}

func (s *session) deadlines(ctx context.Context, within int) (any, error) {
	if within <= 0 {
		within = 90
	}
	list := []map[string]any{}
	var waiting []map[string]any
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		names, err := memberNames(ctx, tx, s.hh)
		if err != nil {
			return err
		}
		ds, err := deadlines.List(ctx, tx)
		if err != nil {
			return err
		}
		for _, x := range ds {
			if x.Status != "active" {
				continue
			}
			n, ok := s.daysLeft(x.DueOn)
			if !ok || n > within {
				continue
			}
			d := map[string]any{"id": x.ID, "title": x.Title, "kind": x.Kind, "responsible": names[x.ResponsibleMemberID],
				"due_on": x.DueOn, "days_left": n, "repeats": x.Recurrence}
			if x.AmountPaise != nil {
				d["amount"] = Rupees(*x.AmountPaise)
			}
			if x.Notes != "" {
				d["notes"] = x.Notes
			}
			if x.Source == "found" {
				d["found_from_sources"] = true
			}
			list = append(list, d)
		}
		waiting, err = foundWaiting(ctx, tx, s.hh, "deadline")
		return err
	})
	sort.SliceStable(list, func(i, j int) bool { return list[i]["due_on"].(string) < list[j]["due_on"].(string) })
	return map[string]any{"today": s.today().Format("2006-01-02"), "within_days": within, "deadlines": list, "found_waiting": waiting}, err
}

func (s *session) balances(ctx context.Context) (any, error) {
	list := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT a.name, r.kind, COALESCE(r.last4, ''),
				(SELECT m.display_name FROM member m WHERE m.id = r.legal_owner_member_id),
				COALESCE((SELECT SUM(p.amount_paise) FROM posting p WHERE p.account_id = a.id), 0),
				(SELECT to_char(MAX(e.entry_date), 'YYYY-MM-DD') FROM posting p JOIN journal_entry e ON e.id = p.entry_id
				  WHERE p.account_id = a.id),
				b.balance_paise, to_char(b.as_of, 'YYYY-MM-DD'), b.source
			FROM account_registry r JOIN account a ON a.id = r.account_id
			LEFT JOIN LATERAL (SELECT balance_paise, as_of, source FROM balance_assertion x WHERE x.account_id = a.id
			  ORDER BY as_of DESC, id DESC LIMIT 1) b ON true
			WHERE r.household_id = $1 AND a.closed_on IS NULL ORDER BY r.id LIMIT 60`, s.hh)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name, kind, last4, owner string
			var books int64
			var lastEntry, asOf, src *string
			var stated *int64
			if err := rows.Scan(&name, &kind, &last4, &owner, &books, &lastEntry, &stated, &asOf, &src); err != nil {
				return err
			}
			owes := kind == "card" || kind == "loan"
			show := func(p int64) string {
				if owes {
					return Rupees(-p) // ledger sign: what is owed is negative
				}
				return Rupees(p)
			}
			d := map[string]any{"account": Short(name), "kind": kind, "owner": owner, "in_books": show(books)}
			if last4 != "" {
				d["last4"] = last4
			}
			if owes {
				d["balance_is"] = "owed"
			}
			if lastEntry != nil {
				d["books_last_entry_on"] = *lastEntry
			}
			if stated != nil {
				d["last_stated"] = show(*stated)
				d["last_stated_on"] = *asOf
				d["last_stated_by"] = *src
			}
			list = append(list, d)
		}
		return rows.Err()
	})
	return map[string]any{"accounts": list}, err
}

func (s *session) floats(ctx context.Context) (any, error) {
	list := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		names, err := memberNames(ctx, tx, s.hh)
		if err != nil {
			return err
		}
		fs, err := floats.List(ctx, tx, s.hh, s.member)
		if err != nil {
			return err
		}
		for _, f := range fs {
			if f.Status != "open" && len(list) >= 10 {
				continue
			}
			d := map[string]any{"id": f.ID, "holder": names[f.HolderMemberID], "given_by": names[f.GiverMemberID],
				"status": f.Status, "opened_on": f.OpenedOn, "given": Rupees(f.AmountPaise), "spent": Rupees(f.DrawnPaise),
				"waiting_for_an_answer": Rupees(f.PendingPaise), "left": Rupees(f.LeftPaise), "low": f.Low}
			if f.ClosedOn != nil {
				d["closed_on"] = *f.ClosedOn
			}
			if f.CloseAction != nil {
				d["closed_as"] = *f.CloseAction
			}
			list = append(list, d)
		}
		return nil
	})
	return map[string]any{"floats": list}, err
}

func (s *session) budgets(ctx context.Context, name, status string) (any, error) {
	sts := []string{"active", "proposed"}
	switch status {
	case "active", "proposed", "closed":
		sts = []string{status}
	case "all":
		sts = []string{"active", "proposed", "closed"}
	}
	list := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		for _, st := range sts {
			cs, err := contexts.List(ctx, tx, s.hh, s.member, st, s.today())
			if err != nil {
				return err
			}
			for _, c := range cs {
				if name != "" && !has(c.Name, name) {
					continue
				}
				list = append(list, s.budgetLine(c))
			}
		}
		return nil
	})
	return map[string]any{"today": s.today().Format("2006-01-02"), "budgets": list}, err
}

// budgetLine is one budget's burn: all arithmetic here, never in the model.
func (s *session) budgetLine(c contexts.Context) map[string]any {
	d := map[string]any{"name": c.Name, "kind": c.Kind, "status": c.Status, "spent": Rupees(c.SpentPaise)}
	if c.Summary != "" {
		d["summary"] = c.Summary
	}
	if c.BudgetPaise != nil {
		d["budget"] = Rupees(*c.BudgetPaise)
		d["left"] = Rupees(*c.BudgetPaise - c.SpentPaise)
		if *c.BudgetPaise > 0 {
			d["pct_spent"] = fmt.Sprintf("%d%%", c.SpentPaise*100 / *c.BudgetPaise)
		}
	}
	if c.StartsOn != nil {
		d["starts"] = *c.StartsOn
	}
	if c.EndsOn != nil {
		d["ends"] = *c.EndsOn
	}
	if c.StartsOn == nil {
		return d
	}
	start, ok := s.daysLeft(*c.StartsOn)
	if !ok || start > 0 {
		return d
	}
	gone := 1 - start // the start day counts
	total := 0
	if c.EndsOn != nil {
		if end, ok := s.daysLeft(*c.EndsOn); ok {
			total = end - start + 1
			if end >= 0 {
				d["days_left"] = end
			} else {
				gone = total
			}
		}
	}
	d["days_gone"] = gone
	if c.SpentPaise > 0 && gone > 0 {
		perDay := c.SpentPaise / int64(gone)
		d["per_day"] = Rupees(perDay)
		if total > gone {
			proj := c.SpentPaise + perDay*int64(total-gone)
			d["on_course_for"] = Rupees(proj)
			if c.BudgetPaise != nil && proj > *c.BudgetPaise {
				d["on_course_over_budget_by"] = Rupees(proj - *c.BudgetPaise)
			}
		}
	}
	return d
}

func (s *session) holdings(ctx context.Context) (any, error) {
	list := []map[string]any{}
	funds := []map[string]any{}
	var cost, value int64
	unpriced := 0
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT h.instrument_id, COALESCE(h.symbol, h.name), COALESCE(h.isin, ''), p.label,
				h.qty::text, h.cost_paise
			FROM v_holdings h JOIN holding_pool p ON p.id = h.pool_id
			WHERE h.household_id = $1 AND h.owner_member_id = $2 ORDER BY h.cost_paise DESC LIMIT 100`, s.hh, s.member)
		if err != nil {
			return err
		}
		type row struct {
			ID                    int64
			Name, ISIN, Pool, Qty string
			Cost                  int64
		}
		hs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return err
		}
		ids := make([]int64, len(hs))
		for i, h := range hs {
			ids[i] = h.ID
		}
		prices, err := tax.LoadPrices(ctx, tx, ids, s.today())
		if err != nil {
			return err
		}
		for _, h := range hs {
			q, err := invest.Qty(h.Qty)
			if err != nil {
				return err
			}
			d := map[string]any{"name": h.Name, "held_at": h.Pool, "units": invest.QtyText(q), "cost": Rupees(h.Cost)}
			if h.ISIN != "" {
				d["isin"] = h.ISIN
			}
			cost += h.Cost
			p, ok := prices[h.ID]
			pp, okp := new(big.Rat).SetString(p.PaisePerUnit)
			if !ok || !okp {
				d["price"] = "not known"
				unpriced++
				list = append(list, d)
				continue
			}
			v := roundRat(new(big.Rat).Mul(q, pp))
			value += v
			d["price"] = Rupees(roundRat(pp))
			d["price_on"] = p.AsOf.Format("2006-01-02")
			d["value"] = Rupees(v)
			d["unrealised_gain"] = Rupees(v - h.Cost)
			list = append(list, d)
		}
		rows, err = tx.Query(ctx, `SELECT f.broker, a.name,
				COALESCE((SELECT SUM(p.amount_paise) FROM posting p WHERE p.account_id = a.id), 0)
			FROM broker_funds f JOIN account_registry r ON r.id = f.registry_id JOIN account a ON a.id = r.account_id
			WHERE f.household_id = $1 AND f.owner_member_id = $2 ORDER BY f.broker`, s.hh, s.member)
		if err != nil {
			return err
		}
		var broker, acct string
		var bal int64
		_, err = pgx.ForEachRow(rows, []any{&broker, &acct, &bal}, func() error {
			funds = append(funds, map[string]any{"broker": broker, "account": Short(acct), "cash_with_broker": Rupees(bal)})
			return nil
		})
		return err
	})
	out := map[string]any{"holdings": list, "broker_cash": funds, "total_cost": Rupees(cost)}
	if len(list) > unpriced {
		out["total_value_of_priced"] = Rupees(value)
	}
	if unpriced > 0 {
		out["without_a_price"] = unpriced
	}
	return out, err
}

func roundRat(r *big.Rat) int64 {
	// Round half away from zero, exactly.
	n, d := new(big.Int).Abs(r.Num()), r.Denom()
	q, m := new(big.Int).QuoRem(n, d, new(big.Int))
	if m.Mul(m, big.NewInt(2)).Cmp(d) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if r.Sign() < 0 {
		q.Neg(q)
	}
	return q.Int64()
}

func (s *session) taxStatus(ctx context.Context, fy string) (any, error) {
	if fy == "" {
		fy = tax.FYLabel(s.today())
	}
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return nil, fmt.Errorf("fy must look like 2026-27")
	}
	sales := []map[string]any{}
	runs := []map[string]any{}
	var proceeds, costs, gain int64
	var approved int
	err = s.asMember(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT to_char(d.sold_on, 'YYYY-MM-DD'), COALESCE(i.symbol, i.name), d.qty::text,
				d.proceeds_paise, d.transfer_expenses_paise, ROUND(l.cost_paise * d.qty / l.qty_original)::bigint,
				to_char(l.acquired_on, 'YYYY-MM-DD'), d.entry_id
			FROM disposal d JOIN lot l ON l.id = d.lot_id JOIN instrument i ON i.id = l.instrument_id
			WHERE d.household_id = $1 AND l.owner_member_id = $2 AND d.sold_on >= $3 AND d.sold_on <= $4
			ORDER BY d.sold_on, d.id LIMIT 200`, s.hh, s.member, from, to)
		if err != nil {
			return err
		}
		var on, name, qty, bought string
		var p, x, c int64
		var entry *int64
		if _, err := pgx.ForEachRow(rows, []any{&on, &name, &qty, &p, &x, &c, &bought, &entry}, func() error {
			g := p - x - c
			proceeds, costs, gain = proceeds+p, costs+c+x, gain+g
			d := map[string]any{"sold_on": on, "name": name, "units": qty, "bought_on": bought, "proceeds": Rupees(p),
				"cost": Rupees(c), "gain": Rupees(g)}
			if x != 0 {
				d["sale_expenses"] = Rupees(x)
			}
			if entry != nil {
				d["entry_id"] = *entry
			}
			sales = append(sales, d)
			return nil
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT DISTINCT ON (kind) kind, to_char(ran_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD'), output
			FROM tax_run WHERE household_id = $1 AND member_id = $2 AND tax_year = $3 ORDER BY kind, ran_at DESC`, s.hh, s.member, fy)
		if err != nil {
			return err
		}
		var kind, ran string
		var output []byte
		if _, err := pgx.ForEachRow(rows, []any{&kind, &ran, &output}, func() error {
			var o any
			_ = json.Unmarshal(output, &o)
			runs = append(runs, map[string]any{"kind": kind, "ran_on": ran, "figures": rupeeize(o, 0)})
			return nil
		}); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM rule_version WHERE status = 'approved'`).Scan(&approved)
	})
	out := map[string]any{"fy": fy, "sales": sales, "sales_count": len(sales), "proceeds": Rupees(proceeds),
		"cost_and_expenses": Rupees(costs), "gain_before_tax_rules": Rupees(gain), "tax_computations": runs}
	if len(runs) == 0 {
		why := "no tax computation has been run for this year yet"
		if approved == 0 {
			why = "tax figures are blocked until the household owner approves the tax rules"
		}
		out["tax_figures"] = why
	}
	return out, err
}

// rupeeize rewrites a JSON value for the model: every number under a key ending in _paise becomes
// a rupee string under the key without it, so figures can be quoted exactly. Deep output is cut.
func rupeeize(v any, depth int) any {
	if depth > 6 {
		return "…"
	}
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if strings.HasSuffix(k, "_paise") {
				if n, ok := val.(float64); ok {
					out[strings.TrimSuffix(k, "_paise")] = Rupees(int64(n))
					continue
				}
				if str, ok := val.(string); ok {
					if r, ok := new(big.Rat).SetString(str); ok {
						out[strings.TrimSuffix(k, "_paise")] = Rupees(roundRat(r))
						continue
					}
				}
			}
			out[k] = rupeeize(val, depth+1)
		}
		return out
	case []any:
		if len(x) > 50 {
			x = x[:50]
		}
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = rupeeize(val, depth+1)
		}
		return out
	}
	return v
}

func (s *session) sources(ctx context.Context, ids []int64) (any, error) {
	var seen []int64
	if err := s.asMember(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM journal_entry WHERE id = ANY($1) ORDER BY id`, ids)
		if err != nil {
			return err
		}
		seen, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	}); err != nil {
		return nil, err
	}
	out := []any{}
	for _, id := range seen {
		d, err := sources.ForEntry(ctx, s.sys, s.hh, id)
		if err != nil {
			return nil, err
		}
		b, _ := json.Marshal(d)
		var m any
		_ = json.Unmarshal(b, &m)
		r := rupeeize(m, 0)
		out = append(out, r)
	}
	res := map[string]any{"transactions": out}
	if len(seen) < len(ids) {
		res["not_visible"] = len(ids) - len(seen)
	}
	return res, nil
}

func (s *session) staff(ctx context.Context) (any, error) {
	list := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		names, err := memberNames(ctx, tx, s.hh)
		if err != nil {
			return err
		}
		people, err := staff.List(ctx, tx, s.hh, true, s.now)
		if err != nil {
			return err
		}
		for _, p := range people {
			if p.Status == "dismissed" {
				continue
			}
			d := map[string]any{"id": p.ID, "name": p.Name, "role": p.Role, "status": p.Status, "paid_by": "cash",
				"advance_to_recover": Rupees(p.AdvanceOutstandingPaise), "paid_leave_days_a_month": p.PaidLeaveDays,
				"cuts_pay_for_extra_leave": p.DeductLeave}
			d["paid_by"] = p.PayMode
			if p.EmployerMemberID != nil {
				d["pays_them"] = names[*p.EmployerMemberID]
			}
			if p.SalaryPaise != nil {
				d["salary"] = Rupees(*p.SalaryPaise)
			}
			if p.PayDay != nil {
				d["pay_day"] = *p.PayDay
			}
			if p.Due != nil {
				d["this_month"] = map[string]any{"month": p.Due.Period, "leave_days": p.Due.LeaveDays, "leave_cut": Rupees(p.Due.LeaveCutPaise),
					"advance_held_back": Rupees(p.Due.RecoverPaise), "bonus_owed": Rupees(p.Due.BonusOwedPaise), "net_pay": Rupees(p.Due.NetPaise),
					"paid": p.Due.Paid, "paid_so_far": Rupees(p.Due.PaidPaise), "pay_on": p.Due.PayOn}
			}
			evs, err := staff.Events(ctx, tx, s.hh, p.ID, 12)
			if err != nil {
				return err
			}
			var recent []map[string]any
			for _, e := range evs {
				r := map[string]any{"kind": e.Kind, "on": e.OnDate, "status": e.Status}
				if e.AmountPaise != nil {
					r["amount"] = Rupees(*e.AmountPaise)
				}
				if e.Days != nil {
					r["days"] = *e.Days
				}
				if e.Period != nil {
					r["for_month"] = *e.Period
				}
				recent = append(recent, r)
			}
			d["recent"] = recent
			list = append(list, d)
		}
		return nil
	})
	return map[string]any{"staff": list}, err
}

// investmentIncome: SIPs, dividends, IPOs and the AIS check (N3), read under the member's role.
func (s *session) investmentIncome(ctx context.Context, fy string) (any, error) {
	if fy == "" {
		fy = tax.FYLabel(s.today())
	}
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return nil, fmt.Errorf("fy must look like 2025-26")
	}
	var o *invtrack.Overview
	var a *ais.Summary
	err = s.asMember(ctx, func(tx pgx.Tx) (err error) {
		if o, err = invtrack.Load(ctx, tx, s.hh, s.member, from, to, s.today()); err != nil {
			return err
		}
		a, err = ais.Load(ctx, tx, s.hh, s.member, fy)
		return err
	})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(map[string]any{"fy": fy, "sips": o.SIPs, "sip_monthly_paise": o.SIPMonthlyPaise, "dividends": o.Dividends,
		"dividend_gross_received_paise": o.DividendGrossPaise, "dividend_tds_paise": o.DividendTDSPaise, "ipos": o.IPOs, "ais": a})
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return rupeeize(v, 0), nil
}
