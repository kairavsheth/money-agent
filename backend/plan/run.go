package plan

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// Result is what one daily run did.
type Result struct {
	Linked   int `json:"transfers_linked"`
	Moved    int `json:"funds_moved_on"`
	Found    int `json:"goals_found"`
	Checkins int `json:"checkins"`
	Reached  int `json:"reached"`
	Short    int `json:"forecasts_short"`
}

// Rules for what is worth a fund or a card.
const (
	minFundPaise   = 200000 // ₹2,000: smaller yearly costs are just paid
	fundAheadDays  = 45     // a cost due sooner is a bill to pay, not one to save for
	fundMaxDays    = 400
	foundPerRun    = 2  // new "set aside for it?" cards per member per day
	checkinFromDay = 5  // a month's set-aside is asked about from the 5th
	shortWithin    = 21 // a shortfall further out than this waits
)

// Run is the daily planning pass for a household (the plan job): money moved into a goal's own
// account counts towards it, funds move on to the next due date once a cost is paid, yearly costs
// and future budgets are offered as funds and goals, set-asides are asked about once a month, and
// a member whose accounts may run short soon gets one card.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var r Result
	var err error
	if r.Linked, err = linkTransfers(ctx, q, hh); err != nil {
		return r, err
	}
	if r.Moved, err = moveOn(ctx, q, hh, now); err != nil {
		return r, err
	}
	if r.Found, err = discover(ctx, q, hh, now); err != nil {
		return r, err
	}
	if r.Reached, err = reached(ctx, q, hh, now); err != nil {
		return r, err
	}
	if r.Checkins, err = checkins(ctx, q, hh, now); err != nil {
		return r, err
	}
	r.Short, err = shortCards(ctx, q, hh, now)
	return r, err
}

// linkTransfers: money that came into a goal's own account from another household account (or
// anywhere) since the cycle began counts towards the goal, for whoever's account it came from.
func linkTransfers(ctx context.Context, q db.Q, hh int64) (int, error) {
	tag, err := q.Exec(ctx, `INSERT INTO goal_contribution (household_id, goal_id, member_id, amount_paise, on_date, how, entry_id)
		SELECT g.household_id, g.id,
			COALESCE((SELECT r.legal_owner_member_id FROM posting o JOIN account_registry r ON r.account_id = o.account_id
			  WHERE o.entry_id = e.id AND o.amount_paise < 0 AND r.household_id = g.household_id LIMIT 1), g.owner_member_id),
			p.amount_paise, e.entry_date, 'transfer', e.id
		FROM goal g JOIN posting p ON p.account_id = g.account_id JOIN journal_entry e ON e.id = p.entry_id
		WHERE g.household_id = $1 AND g.status = 'active' AND g.account_id IS NOT NULL AND p.amount_paise > 0
		  AND e.entry_date >= g.cycle_start AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
		ON CONFLICT DO NOTHING`, hh)
	return int(tag.RowsAffected()), err
}

// sourceNow is where a fund's cost stands today: its next due date and amount, or gone.
type sourceNow struct {
	due    *time.Time
	amount *int64
	gone   bool
}

func readSource(ctx context.Context, q db.Q, hh int64, kind string, id int64) (sourceNow, error) {
	var s sourceNow
	var active bool
	var err error
	switch kind {
	case "bill":
		err = q.QueryRow(ctx, `SELECT next_due_on, COALESCE(billed_paise, expected_paise, last_paid_paise), active
			FROM household_bill WHERE id = $1 AND household_id = $2`, id, hh).Scan(&s.due, &s.amount, &active)
	case "deadline":
		err = q.QueryRow(ctx, `SELECT due_on, amount_paise, status = 'active' FROM family_deadline WHERE id = $1 AND household_id = $2`,
			id, hh).Scan(&s.due, &s.amount, &active)
	case "subscription":
		err = q.QueryRow(ctx, `SELECT due_by, expected_paise, status IN ('open','escalated') FROM obligation
			WHERE id = $1 AND household_id = $2`, id, hh).Scan(&s.due, &s.amount, &active)
	default:
		return s, nil // card fees and budgets have no live source to follow
	}
	if err != nil {
		s.gone = true
		return s, nil
	}
	s.gone = !active
	return s, nil
}

// moveOn: a sinking fund whose cost was paid (its source moved to a later date) or whose date
// passed starts a new cycle for the next due date; one whose source is gone closes. Savings goals
// past their date stay as they are for the member to close or extend.
func moveOn(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	today := Today(now)
	rows, err := q.Query(ctx, `SELECT id, source, source_key, due_on, target_paise, recurrence FROM goal
		WHERE household_id = $1 AND kind = 'sinking' AND status IN ('active','reached') AND due_on IS NOT NULL`, hh)
	if err != nil {
		return 0, err
	}
	type row struct {
		id     int64
		source string
		key    *string
		due    time.Time
		target int64
		rec    string
	}
	var rs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.source, &r.key, &r.due, &r.target, &r.rec); err != nil {
			rows.Close()
			return 0, err
		}
		rs = append(rs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	moved := 0
	for _, r := range rs {
		var srcID int64
		if r.key != nil {
			fmt.Sscanf(afterColon(*r.key), "%d", &srcID)
		}
		s, err := readSource(ctx, q, hh, r.source, srcID)
		if err != nil {
			return moved, err
		}
		if s.gone {
			if _, err := q.Exec(ctx, `UPDATE goal SET status = 'closed', updated_at = now() WHERE id = $1`, r.id); err != nil {
				return moved, err
			}
			continue
		}
		next, target := r.due, r.target
		switch {
		case s.due != nil && s.due.After(r.due):
			next = *s.due // paid: the source moved on
		case today.After(r.due):
			next = stepRecurrence(r.due, r.rec)
		default:
			// Not due yet: follow a changed amount (a new premium notice).
			if s.amount != nil && *s.amount > 0 && *s.amount != r.target {
				if _, err := q.Exec(ctx, `UPDATE goal SET target_paise = $2, updated_at = now() WHERE id = $1`, r.id, *s.amount); err != nil {
					return moved, err
				}
			}
			continue
		}
		if !next.After(r.due) {
			continue
		}
		if s.amount != nil && *s.amount > 0 {
			target = *s.amount
		}
		if _, err := q.Exec(ctx, `UPDATE goal SET due_on = $2, target_paise = $3, cycle_start = $4, status = 'active', updated_at = now()
			WHERE id = $1`, r.id, next, target, r.due.AddDate(0, 0, 1)); err != nil {
			return moved, err
		}
		moved++
	}
	return moved, nil
}

func afterColon(s string) string {
	for i := range s {
		if s[i] == ':' {
			return s[i+1:]
		}
	}
	return s
}

func stepRecurrence(d time.Time, rec string) time.Time {
	switch rec {
	case "monthly":
		return d.AddDate(0, 1, 0)
	case "quarterly":
		return d.AddDate(0, 3, 0)
	case "half_yearly":
		return d.AddDate(0, 6, 0)
	case "none":
		return d
	}
	return d.AddDate(1, 0, 0)
}

// candidate is a yearly cost or a future budget worth saving for.
type candidate struct {
	member     int64
	source     string
	key        string
	name       string
	amount     int64
	due        time.Time
	recurrence string
	kind       string // sinking | savings
	shared     bool
	why        string
}

// discover finds yearly costs (yearly bills, yearly or half-yearly deadlines with an amount,
// yearly subscriptions, card annual fees) and budgets that start later, each 45 days to a year
// out, not yet a goal (or dismissed); each becomes a suggested goal and one card, at most two a
// day for a member.
func discover(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	today := Today(now)
	from, to := today.AddDate(0, 0, fundAheadDays), today.AddDate(0, 0, fundMaxDays)
	rows, err := q.Query(ctx, `
		SELECT b.payer_member_id, 'bill', 'bill:' || b.id, b.name, COALESCE(b.billed_paise, b.expected_paise, b.last_paid_paise),
		  b.next_due_on, 'yearly', 'sinking', false, 'a yearly bill'
		FROM household_bill b WHERE b.household_id = $1 AND b.active AND b.cadence = 'yearly'
		UNION ALL
		SELECT d.responsible_member_id, 'deadline', 'deadline:' || d.id, d.title, d.amount_paise, d.due_on, d.recurrence, 'sinking', false,
		  CASE d.recurrence WHEN 'yearly' THEN 'due every year' ELSE 'due every six months' END
		FROM family_deadline d WHERE d.household_id = $1 AND d.status = 'active' AND d.recurrence IN ('yearly','half_yearly')
		  AND d.kind NOT IN ('fd_maturity','sip')
		UNION ALL
		SELECT o.member_id, 'subscription', 'subscription:' || o.id, COALESCE(o.counterparty, 'Subscription'), o.expected_paise, o.due_by,
		  'yearly', 'sinking', false, 'a yearly subscription'
		FROM obligation o LEFT JOIN subscription_info si ON si.obligation_id = o.id
		WHERE o.household_id = $1 AND o.kind = 'subscription' AND o.status IN ('open','escalated') AND o.member_id IS NOT NULL
		  AND o.matcher->>'recurrence' = 'yearly' AND si.verdict IS DISTINCT FROM 'cancel'
		UNION ALL
		SELECT DISTINCT ON (r.id) r.legal_owner_member_id, 'card_fee', 'card_fee:' || r.id,
		  COALESCE(NULLIF(r.nickname, ''), r.institution || COALESCE(' ' || r.last4, '')) || ' annual fee', p.amount_paise,
		  (p.occurred_on + interval '1 year')::date, 'yearly', 'sinking', false, 'charged a year ago'
		FROM txn_proposal p JOIN account_registry r ON r.id = p.registry_id JOIN raw_event e ON e.id = p.raw_event_id
		WHERE p.household_id = $1 AND r.kind = 'card' AND p.direction = 'debit' AND p.status <> 'rejected'
		  AND p.occurred_on BETWEEN $2::date - 365 AND $2::date - 300
		  AND (COALESCE(p.counterparty, '') || ' ' || e.body_redacted) ~* '(annual|renewal|membership|joining)\s+(member(ship)?\s+)?fee'
		ORDER BY 3`, hh, today)
	if err != nil {
		return 0, err
	}
	var cs []candidate
	for rows.Next() {
		var c candidate
		var member, amt *int64
		var due *time.Time
		if err := rows.Scan(&member, &c.source, &c.key, &c.name, &amt, &due, &c.recurrence, &c.kind, &c.shared, &c.why); err != nil {
			rows.Close()
			return 0, err
		}
		if member == nil || amt == nil || due == nil || *amt < minFundPaise || due.Before(from) || due.After(to) {
			continue
		}
		c.member, c.amount, c.due = *member, *amt, *due
		cs = append(cs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// Budgets for trips, weddings and events that start a month or more from now.
	brows, err := q.Query(ctx, `SELECT c.created_by_member_id, c.id, c.name, c.budget_paise, c.starts_on,
			(SELECT count(*) FROM context_member cm WHERE cm.context_id = c.id AND cm.member_id IS NOT NULL) > 1
		FROM context c WHERE c.household_id = $1 AND c.status = 'active' AND c.budget_paise >= $2
		  AND c.starts_on >= $3::date + 30 AND c.starts_on <= $4 AND c.created_by_member_id IS NOT NULL`, hh, minFundPaise, today, to)
	if err != nil {
		return 0, err
	}
	for brows.Next() {
		var c candidate
		var id int64
		if err := brows.Scan(&c.member, &id, &c.name, &c.amount, &c.due, &c.shared); err != nil {
			brows.Close()
			return 0, err
		}
		c.source, c.key, c.recurrence, c.kind, c.why = "budget", fmt.Sprintf("context:%d", id), "none", "savings", "the budget for it"
		cs = append(cs, c)
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return 0, err
	}
	perMember := map[int64]int{}
	found := 0
	for _, c := range cs {
		if perMember[c.member] >= foundPerRun {
			continue
		}
		var id int64
		err := q.QueryRow(ctx, `INSERT INTO goal (household_id, kind, name, target_paise, due_on, owner_member_id, shared,
				recurrence, cycle_start, source, source_key, status, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'suggested', 'system')
			ON CONFLICT (household_id, source_key) WHERE source_key IS NOT NULL DO NOTHING RETURNING id`,
			hh, c.kind, trim80(c.name), c.amount, c.due, c.member, c.shared, c.recurrence, today, c.source, c.key).Scan(&id)
		if err != nil {
			if isNoRows(err) {
				continue
			}
			return found, err
		}
		p := Progress(c.amount, 0, 0, ymd(today), ptr(ymd(c.due)), today)
		title := fmt.Sprintf("%s: %s due %s. Set aside %s a month for it?", c.name, Rupees(c.amount), c.due.Format("2 Jan"), Rupees(p.Monthly))
		if c.kind == "savings" {
			title = fmt.Sprintf("Save up for %s? %s by %s is %s a month.", c.name, Rupees(c.amount), c.due.Format("2 Jan"), Rupees(p.Monthly))
		}
		to := c.member
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &to, Kind: "goal_found",
			DedupeKey: fmt.Sprintf("goal_found:%d", id), Title: title,
			Payload: map[string]any{"goal_id": id, "name": c.name, "kind": c.kind, "target_paise": c.amount, "due_on": ymd(c.due),
				"monthly_paise": p.Monthly, "months": p.MonthsLeft, "why": c.why}}); err != nil {
			return found, err
		}
		perMember[c.member]++
		found++
	}
	return found, nil
}

func trim80(s string) string {
	if len(s) > 80 {
		return s[:80]
	}
	return s
}

func ptr[T any](v T) *T { return &v }

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// reached: a savings goal that reached its target says so once.
func reached(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT g.id, g.name, g.target_paise, g.owner_member_id FROM goal g
		WHERE g.household_id = $1 AND g.kind = 'savings' AND g.status = 'active'
		  AND (SELECT COALESCE(SUM(c.amount_paise), 0) FROM goal_contribution c WHERE c.goal_id = g.id AND c.on_date >= g.cycle_start) >= g.target_paise`, hh)
	if err != nil {
		return 0, err
	}
	type row struct {
		id, target, owner int64
		name              string
	}
	var rs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.name, &r.target, &r.owner); err != nil {
			rows.Close()
			return 0, err
		}
		rs = append(rs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, r := range rs {
		if _, err := q.Exec(ctx, `UPDATE goal SET status = 'reached', updated_at = now() WHERE id = $1`, r.id); err != nil {
			return 0, err
		}
		to := r.owner
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &to, Kind: "goal_reached",
			DedupeKey: fmt.Sprintf("goal_reached:%d:%d", r.id, r.target),
			Title:     fmt.Sprintf("%s reached %s", r.name, Rupees(r.target)),
			Payload:   map[string]any{"goal_id": r.id, "name": r.name}}); err != nil {
			return 0, err
		}
	}
	return len(rs), nil
}

// checkins: from the 5th, an active goal or fund that still wants money this month gets one card
// for its owner (not in the first three days after it was started).
func checkins(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	today := Today(now)
	if today.Day() < checkinFromDay {
		return 0, nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT owner_member_id FROM goal WHERE household_id = $1 AND status = 'active'`, hh)
	if err != nil {
		return 0, err
	}
	var members []int64
	for rows.Next() {
		var m int64
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return 0, err
		}
		members = append(members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, m := range members {
		gs, err := List(ctx, q, Viewer{HouseholdID: hh, MemberID: m}, now, false)
		if err != nil {
			return n, err
		}
		for _, g := range gs {
			if g.Status != "active" || g.OwnerMemberID != m || g.DueThisMonthPaise <= 0 || g.CycleStart > ymd(today.AddDate(0, 0, -3)) {
				continue
			}
			to := m
			ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &to, Kind: "goal_checkin",
				DedupeKey: fmt.Sprintf("goal_checkin:%d:%s", g.ID, today.Format("2006-01")),
				Title:     fmt.Sprintf("Set aside %s for %s this month?", Rupees(g.DueThisMonthPaise), g.Name),
				Payload: map[string]any{"goal_id": g.ID, "name": g.Name, "amount_paise": g.DueThisMonthPaise,
					"saved_paise": g.SavedPaise, "target_paise": g.TargetPaise, "due_on": g.DueOn, "on_track": g.OnTrack,
					"shared": g.Shared, "account": g.Account}})
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
	}
	return n, nil
}

// shortCards: a member whose own accounts may go below zero within three weeks gets one card for
// that day; a card whose shortfall has gone away resolves.
func shortCards(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT r.legal_owner_member_id FROM account_registry r
		WHERE r.household_id = $1 AND r.kind = 'bank' AND r.archived_at IS NULL`, hh)
	if err != nil {
		return 0, err
	}
	var members []int64
	for rows.Next() {
		var m int64
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return 0, err
		}
		members = append(members, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	today := Today(now)
	n := 0
	for _, m := range members {
		f, err := Compute(ctx, q, hh, m, now, DefaultDays, nil)
		if err != nil {
			return n, err
		}
		short := f.ShortPaise > 0 && daysApart(f.ShortOn, ymd(today)) <= shortWithin && !f.Unanchored
		key := fmt.Sprintf("forecast_short:%d:%s", m, f.ShortOn)
		// Older shortfall cards that no longer hold (or moved to another day) resolve.
		if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND member_id = $2 AND kind = 'forecast_short' AND status = 'open' AND ($3 = '' OR dedupe_key <> $3)`,
			hh, m, map[bool]string{true: key, false: ""}[short]); err != nil {
			return n, err
		}
		if !short {
			continue
		}
		to := m
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &to, Kind: "forecast_short", DedupeKey: key,
			Title:   ShortTitle(f),
			Payload: ShortPayload(f)})
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// ShortTitle: "Your accounts may run ₹12,400 short around 15 Dec".
func ShortTitle(f Forecast) string {
	on := f.ShortOn
	if t, err := time.Parse("2006-01-02", on); err == nil {
		on = t.Format("2 Jan")
	}
	return fmt.Sprintf("Your accounts may run %s short around %s", Rupees(f.ShortPaise), on)
}

// ShortPayload carries what the card shows: the largest payments up to the low point, and the
// next money expected in.
func ShortPayload(f Forecast) map[string]any {
	var outs []map[string]any
	var next map[string]any
	for _, it := range f.Items {
		if it.On > f.LowestOn {
			if it.AmountPaise > 0 && next == nil {
				next = map[string]any{"label": it.Label, "amount_paise": it.AmountPaise, "on": it.On, "key": it.Key}
			}
			continue
		}
		if it.AmountPaise < 0 {
			outs = append(outs, map[string]any{"label": it.Label, "amount_paise": -it.AmountPaise, "on": it.On, "key": it.Key})
		}
	}
	// Largest first, three at most.
	for i := 0; i < len(outs); i++ {
		for j := i + 1; j < len(outs); j++ {
			if outs[j]["amount_paise"].(int64) > outs[i]["amount_paise"].(int64) {
				outs[i], outs[j] = outs[j], outs[i]
			}
		}
	}
	if len(outs) > 3 {
		outs = outs[:3]
	}
	p := map[string]any{"short_paise": f.ShortPaise, "short_on": f.ShortOn, "lowest_on": f.LowestOn, "start_paise": f.StartPaise, "due": outs}
	if next != nil {
		p["next_in"] = next
	}
	return p
}
