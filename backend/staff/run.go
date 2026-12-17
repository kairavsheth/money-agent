package staff

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// Result counts what one run did.
type Result struct {
	Linked    int `json:"linked"`
	Unsorted  int `json:"unsorted"`
	Found     int `json:"found"`
	Payday    int `json:"payday_cards"`
	Bonus     int `json:"bonus_cards"`
	CashDrawn int `json:"atm_to_wallet"`
	// CashIn: cash deposits suggested as money from the owner's wallet.
	CashIn int `json:"cash_deposit_from_wallet"`
}

// Run is the staff and cash job (the family job, every 15 minutes): link new payments to staff,
// find people paid like staff, pay-day and festival-bonus cards, and ATM withdrawals moved to the
// member's cash wallet. Idempotent.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var r Result
	var err error
	if r.Linked, r.Unsorted, err = linkPayments(ctx, q, hh, now); err != nil {
		return r, fmt.Errorf("staff payments: %w", err)
	}
	if r.Found, err = discover(ctx, q, hh, now); err != nil {
		return r, fmt.Errorf("staff found: %w", err)
	}
	if r.Payday, err = paydayCards(ctx, q, hh, now); err != nil {
		return r, fmt.Errorf("staff payday: %w", err)
	}
	if r.Bonus, err = bonusCards(ctx, q, hh, now); err != nil {
		return r, fmt.Errorf("staff bonus: %w", err)
	}
	if r.CashDrawn, err = atmToWallet(ctx, q, hh, now); err != nil {
		return r, fmt.Errorf("atm: %w", err)
	}
	if r.CashIn, err = depositFromWallet(ctx, q, hh, now); err != nil {
		return r, fmt.Errorf("cash deposit: %w", err)
	}
	return r, nil
}

func day(t time.Time) time.Time {
	t = t.In(IST)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

type payment struct {
	ID, Amount, Member int64
	On                 time.Time
	StaffID            int64
}

// linkPayments: a debit to a staff member's payment key is theirs. One waiting for a UPI payment the
// member said they made, or about this month's pay when it isn't paid yet, is linked on its own;
// anything else is asked about (staff_payment).
func linkPayments(ctx context.Context, q db.Q, hh int64, now time.Time) (int, int, error) {
	rows, err := q.Query(ctx, `SELECT p.id, p.amount_paise, p.member_id, p.occurred_on, s.id
		FROM txn_proposal p JOIN staff s ON s.household_id = p.household_id AND p.merchant_key = ANY(s.merchant_keys)
		WHERE p.household_id = $1 AND p.direction = 'debit' AND p.status <> 'rejected' AND s.status = 'active'
		  AND p.occurred_on >= $2::date - 60
		  AND NOT EXISTS (SELECT 1 FROM staff_event e WHERE e.proposal_id = p.id)
		ORDER BY p.occurred_on, p.id`, hh, day(now))
	if err != nil {
		return 0, 0, err
	}
	pays, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (payment, error) {
		var p payment
		return p, r.Scan(&p.ID, &p.Amount, &p.Member, &p.On, &p.StaffID)
	})
	if err != nil {
		return 0, 0, err
	}
	linked, unsorted := 0, 0
	for _, p := range pays {
		s, err := Get(ctx, q, hh, p.StaffID, now)
		if err != nil {
			return 0, 0, err
		}
		// A payment the member said they'd make by UPI.
		var ev *int64
		err = q.QueryRow(ctx, `SELECT id FROM staff_event WHERE staff_id = $1 AND status = 'awaiting' AND proposal_id IS NULL
			AND amount_paise BETWEEN $2 * 99 / 100 AND $2 * 101 / 100 AND on_date BETWEEN $3::date - 10 AND $3::date + 3
			ORDER BY abs(on_date - $3::date) LIMIT 1`, s.ID, p.Amount, p.On).Scan(&ev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, err
		}
		if ev != nil {
			if _, err := q.Exec(ctx, `UPDATE staff_event SET proposal_id = $2, status = 'paid' WHERE id = $1`, *ev, p.ID); err != nil {
				return 0, 0, err
			}
			var kind string
			if err := q.QueryRow(ctx, `SELECT kind FROM staff_event WHERE id = $1`, *ev).Scan(&kind); err != nil {
				return 0, 0, err
			}
			if err := categorise(ctx, q, hh, p.ID, s, kind); err != nil {
				return 0, 0, err
			}
			linked++
			continue
		}
		period := MonthOf(p.On.Add(12 * time.Hour))
		pid := p.ID
		evs, err := Add(ctx, q, Record{HouseholdID: hh, StaffID: s.ID, By: p.Member, AmountPaise: p.Amount,
			ProposalID: &pid, Source: "payment", Period: &period, On: p.On.Add(12 * time.Hour)})
		if err != nil {
			return 0, 0, err
		}
		if evs[0].Kind == "salary" {
			linked++
			continue
		}
		unsorted++
	}
	return linked, unsorted, nil
}

type candidate struct {
	key, name string
	member    int64
	amounts   []int64
	days      []time.Time
}

// discover finds people paid like staff: the same UPI payee, roughly the same amount (₹1,000 to
// ₹60,000), around the same day, in at least two of the last four months, not a known merchant and
// not something the household already filed elsewhere. Each becomes a 'suggested' staff member and
// one "does X work for you?" card.
func discover(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT p.merchant_key, COALESCE(p.counterparty, ''), p.member_id, p.amount_paise, p.occurred_on
		FROM txn_proposal p
		WHERE p.household_id = $1 AND p.direction = 'debit' AND p.status <> 'rejected' AND p.merchant_key LIKE 'vpa:%'
		  AND p.occurred_on >= $2::date - 125 AND p.amount_paise BETWEEN 100000 AND 6000000
		  AND NOT EXISTS (SELECT 1 FROM staff s WHERE s.household_id = $1 AND p.merchant_key = ANY(s.merchant_keys))
		  AND NOT EXISTS (SELECT 1 FROM mandate m WHERE m.household_id = $1 AND m.merchant_key = p.merchant_key)
		  AND NOT EXISTS (SELECT 1 FROM merchant_memory mm JOIN account a ON a.id = mm.account_id
		                  WHERE mm.household_id = $1 AND mm.merchant_key = p.merchant_key AND a.name <> $3
		                    AND a.name NOT LIKE '%Uncategori%')
		ORDER BY p.merchant_key, p.occurred_on`, hh, day(now), Category)
	if err != nil {
		return 0, err
	}
	byKey := map[string]*candidate{}
	var order []string
	for rows.Next() {
		var key, cp string
		var member, amt int64
		var on time.Time
		if err := rows.Scan(&key, &cp, &member, &amt, &on); err != nil {
			rows.Close()
			return 0, err
		}
		c := byKey[key]
		if c == nil {
			c = &candidate{key: key, name: cp, member: member}
			byKey[key] = c
			order = append(order, key)
		}
		c.amounts = append(c.amounts, amt)
		c.days = append(c.days, on)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	found := 0
	for _, key := range order {
		c := byKey[key]
		salary, payDay, ok := Monthly(c.amounts, c.days)
		if !ok || capture.GuessCategory(c.name, strings.TrimPrefix(key, "vpa:")) != "" || looksLikeBusiness(c.name, key) {
			continue
		}
		name := personName(c.name, key)
		var id int64
		if err := q.QueryRow(ctx, `INSERT INTO staff (household_id, name, role, employer_member_id, salary_paise, pay_day, pay_mode, vpa,
			merchant_keys, status, found_from, joined_on) VALUES ($1, $2, 'help', $3, $4, $5, 'upi', $6, ARRAY[$7], 'suggested', 'payments', $8)
			RETURNING id`, hh, name, c.member, salary, payDay, strings.TrimPrefix(key, "vpa:"), key, c.days[0]).Scan(&id); err != nil {
			return found, err
		}
		to := c.member
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &to, Kind: "staff_found",
			DedupeKey: fmt.Sprintf("staff_found:%d", id),
			Title:     fmt.Sprintf("You pay %s about %s every month. Do they work for you?", name, rupees(salary)),
			Payload:   map[string]any{"staff_id": id, "name": name, "salary_paise": salary, "pay_day": payDay, "months": len(c.days)}}); err != nil {
			return found, err
		}
		found++
	}
	return found, nil
}

var businessWords = regexp.MustCompile(`(?i)\b(pvt|ltd|llp|limited|store|stores|mart|enterprises?|traders?|services|solutions|technologies|hospital|clinic|school|society|bank|insurance|finance|payments?|merchant|shop|restaurant|cafe|hotel|medical|pharma|agency|industries|foundation|trust|paytm|razorpay|bharatpe|phonepe|gpay|bhim|cred|billdesk)\b`)

func looksLikeBusiness(name, key string) bool {
	if businessWords.MatchString(name) {
		return true
	}
	v := strings.TrimPrefix(key, "vpa:")
	// Merchant VPAs: "q123456@ybl", "paytmqr...@paytm", "bharatpe...", digits-only handles.
	local := v
	if i := strings.Index(v, "@"); i >= 0 {
		local = v[:i]
	}
	return strings.HasPrefix(local, "q") && len(local) > 8 && strings.Trim(local[1:], "0123456789") == "" ||
		strings.Contains(local, "paytmqr") || strings.Contains(local, "bharatpe") || businessWords.MatchString(strings.ReplaceAll(local, ".", " "))
}

func personName(cp, key string) string {
	n := strings.TrimSpace(cp)
	if n == "" || strings.Contains(n, "@") {
		n = strings.TrimPrefix(key, "vpa:")
		if i := strings.Index(n, "@"); i >= 0 {
			n = n[:i]
		}
		n = strings.Trim(strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
				return ' '
			}
			return r
		}, n), " ")
	}
	words := strings.Fields(strings.ToLower(n))
	if len(words) == 0 {
		return "Someone"
	}
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	out := strings.Join(words, " ")
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}

// Monthly says whether payments look like a monthly salary: the largest payment of each month, in
// at least two different months, each within 25% of the median and paid within 8 days of the same
// day of the month. It returns the median amount and the usual day.
func Monthly(amounts []int64, days []time.Time) (int64, int, bool) {
	perMonth := map[string]int{}
	for i, d := range days {
		k := d.Format("2006-01")
		if j, ok := perMonth[k]; !ok || amounts[i] > amounts[j] {
			perMonth[k] = i
		}
	}
	if len(perMonth) < 2 {
		return 0, 0, false
	}
	var amts []int64
	var dom []int
	for _, i := range perMonth {
		amts = append(amts, amounts[i])
		dom = append(dom, days[i].Day())
	}
	sort.Slice(amts, func(i, j int) bool { return amts[i] < amts[j] })
	sort.Ints(dom)
	med := amts[len(amts)/2]
	for _, a := range amts {
		if a*4 < med*3 || a*4 > med*5 {
			return 0, 0, false
		}
	}
	// Days wrap around the month end (30th, 1st, 2nd are close).
	spread := dom[len(dom)-1] - dom[0]
	if alt := dom[0] + 31 - dom[len(dom)-1]; len(dom) == 2 && alt < spread {
		spread = alt
	}
	if spread > 8 && !(len(dom) > 2 && wrapsClose(dom)) {
		return 0, 0, false
	}
	return med, dom[len(dom)/2], true
}

func wrapsClose(dom []int) bool {
	shift := make([]int, len(dom))
	for i, d := range dom {
		shift[i] = d
		if d < 15 {
			shift[i] = d + 31
		}
	}
	sort.Ints(shift)
	return shift[len(shift)-1]-shift[0] <= 8
}

// paydayCards: a cash salary is asked about on its pay day; a UPI one only when the payment hasn't
// shown up three days later.
func paydayCards(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	list, err := List(ctx, q, hh, false, now)
	if err != nil {
		return 0, err
	}
	today := day(now)
	n := 0
	for _, s := range list {
		if s.Status != "active" || s.SalaryPaise == nil || s.PayDay == nil || s.Due == nil || s.Due.Paid || s.Due.NetPaise <= 0 {
			continue
		}
		period := MonthOf(now)
		payOn := PayDate(s, period)
		wait := 0
		if s.PayMode != "cash" {
			wait = 3
		}
		if today.Before(payOn.AddDate(0, 0, wait)) {
			continue
		}
		if s.JoinedOn != nil && *s.JoinedOn > payOn.AddDate(0, -1, 0).Format("2006-01-02") && s.FoundFrom == "member" {
			continue // joined within the last month: the first pay is the member's to start
		}
		to := s.EmployerMemberID
		title := fmt.Sprintf("Pay %s (%s) for %s: %s", s.Name, s.Role, period.Format("January"), rupees(s.Due.NetPaise))
		if s.PayMode != "cash" {
			title = fmt.Sprintf("%s's %s pay hasn't shown up: %s", s.Name, period.Format("January"), rupees(s.Due.NetPaise))
		}
		vpa := ""
		if s.VPA != nil {
			vpa = *s.VPA
		}
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: to, Kind: "staff_payday",
			DedupeKey: fmt.Sprintf("staff_payday:%d:%s", s.ID, period.Format("2006-01")), Title: title,
			Payload: map[string]any{"staff_id": s.ID, "name": s.Name, "role": s.Role, "period": period.Format("2006-01"),
				"net_paise": s.Due.NetPaise, "salary_paise": s.Due.SalaryPaise, "leave_days": s.Due.LeaveDays,
				"leave_cut_paise": s.Due.LeaveCutPaise, "recover_paise": s.Due.RecoverPaise, "bonus_paise": s.Due.BonusOwedPaise,
				"pay_mode": s.PayMode, "vpa": vpa}})
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// Diwali (Lakshmi Puja) by year: the festival most households give a bonus for.
var diwali = map[int]string{2026: "2026-11-08", 2027: "2027-10-29", 2028: "2028-10-17", 2029: "2029-11-05", 2030: "2030-10-26"}

// NextDiwali is the coming Diwali on or after today (zero when the table has run out).
func NextDiwali(today time.Time) time.Time {
	for y := today.Year(); y <= today.Year()+1; y++ {
		if s, ok := diwali[y]; ok {
			d, _ := time.Parse("2006-01-02", s)
			if !d.Before(today) {
				return d
			}
		}
	}
	return time.Time{}
}

// bonusCards: three weeks before Diwali, one card per person who works for the household and has
// had no bonus around it yet, offering last year's bonus or else a month's salary.
func bonusCards(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	today := day(now)
	d := NextDiwali(today)
	if d.IsZero() || today.Before(d.AddDate(0, 0, -21)) {
		return 0, nil
	}
	list, err := List(ctx, q, hh, false, now)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range list {
		if s.Status != "active" || s.SalaryPaise == nil {
			continue
		}
		var had bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM staff_event WHERE staff_id = $1 AND kind = 'bonus'
			AND on_date BETWEEN $2::date - 45 AND $2::date + 15)`, s.ID, d).Scan(&had); err != nil {
			return n, err
		}
		if had {
			continue
		}
		var last *int64
		if err := q.QueryRow(ctx, `SELECT amount_paise FROM staff_event WHERE staff_id = $1 AND kind = 'bonus'
			AND on_date BETWEEN $2::date - 410 AND $2::date - 320 ORDER BY on_date DESC LIMIT 1`, s.ID, d).Scan(&last); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return n, err
		}
		amount, why := *s.SalaryPaise, "a month's salary"
		if last != nil {
			amount, why = *last, "what you gave last Diwali"
		}
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: s.EmployerMemberID, Kind: "staff_bonus",
			DedupeKey: fmt.Sprintf("staff_bonus:%d:%d", s.ID, d.Year()),
			Title:     fmt.Sprintf("Diwali is on %s: bonus for %s?", d.Format("2 Jan"), s.Name),
			Payload:   map[string]any{"staff_id": s.ID, "name": s.Name, "role": s.Role, "amount_paise": amount, "why": why, "diwali": d.Format("2006-01-02")}})
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// atmRe: the words banks use for a cash withdrawal.
var atmRe = regexp.MustCompile(`(?i)\b(atm|cash withdrawal|cash wdl|atm wdl|withdrawn at|nfs\s*wdl|atw|cwdr|cardless cash)\b`)

// IsCashWithdrawal says whether a bank message reads as an ATM withdrawal.
func IsCashWithdrawal(text string) bool { return atmRe.MatchString(text) }

// atmToWallet: an ATM withdrawal is cash moving to the account owner's wallet, not spending. It is
// suggested as such on the proposal (the member still confirms it, or the gate does); their cash
// spends then draw on the wallet.
func atmToWallet(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT p.id, COALESCE(g.legal_owner_member_id, p.member_id), r.body_redacted
		FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id JOIN account_registry g ON g.id = p.registry_id
		WHERE p.household_id = $1 AND p.direction = 'debit' AND p.status = 'pending' AND p.suggested_account_id IS NULL
		  AND r.source IN ('sms','notification','gmail','email') AND g.kind <> 'cash'
		  AND p.occurred_on >= $2::date - 20`, hh, day(now))
	if err != nil {
		return 0, err
	}
	type hit struct{ id, owner int64 }
	var hits []hit
	for rows.Next() {
		var h hit
		var body string
		if err := rows.Scan(&h.id, &h.owner, &body); err != nil {
			rows.Close()
			return 0, err
		}
		if IsCashWithdrawal(body) {
			hits = append(hits, h)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, h := range hits {
		reg, err := floats.Wallet(ctx, q, hh, h.owner)
		if err != nil {
			return 0, err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = (SELECT account_id FROM account_registry WHERE id = $2),
			counterparty = COALESCE(counterparty, 'ATM cash'), note = COALESCE(note, 'Cash withdrawal: to your cash wallet')
			WHERE id = $1`, h.id, reg); err != nil {
			return 0, err
		}
	}
	return len(hits), nil
}

// depositFromWallet: a cash deposit (counter or cash deposit machine) is cash moving from the
// account owner's wallet into the account, not income. Like an ATM withdrawal it is only
// suggested; the member confirms it (Kairav 2026-12-17).
func depositFromWallet(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT p.id, COALESCE(g.legal_owner_member_id, p.member_id), r.body_redacted
		FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id JOIN account_registry g ON g.id = p.registry_id
		WHERE p.household_id = $1 AND p.direction = 'credit' AND p.status = 'pending' AND p.suggested_account_id IS NULL
		  AND r.source IN ('sms','notification','gmail','email') AND g.kind = 'bank'
		  AND p.occurred_on >= $2::date - 20`, hh, day(now))
	if err != nil {
		return 0, err
	}
	type hit struct{ id, owner int64 }
	var hits []hit
	for rows.Next() {
		var h hit
		var body string
		if err := rows.Scan(&h.id, &h.owner, &body); err != nil {
			rows.Close()
			return 0, err
		}
		if capture.IsCashDeposit(body) {
			hits = append(hits, h)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, h := range hits {
		reg, err := floats.Wallet(ctx, q, hh, h.owner)
		if err != nil {
			return 0, err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = (SELECT account_id FROM account_registry WHERE id = $2),
			counterparty = COALESCE(counterparty, 'Cash deposit'), note = COALESCE(note, 'Cash deposit: from your cash wallet')
			WHERE id = $1`, h.id, reg); err != nil {
			return 0, err
		}
	}
	return len(hits), nil
}
