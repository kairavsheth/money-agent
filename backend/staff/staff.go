// Package staff keeps the household's domestic staff (package F2): cook, driver, help and the rest.
// Their pay is mostly cash or UPI with nothing else to match against, so this package is the record:
// who works for the household, the salary and pay day, advances and what is still to be recovered,
// leave, and festival bonuses.
//
// Sources first: a person paid about the same amount every month by UPI is found from the payments
// (staff_found card), later payments to them are linked as salary on their own, and anything that
// isn't clearly the salary gets a one-tap "what was it?" card. Cash pay is said (dictation) or tapped
// on the pay-day card; either way it becomes an ordinary proposal from the payer's float or wallet,
// so it goes through the gate like any other spend. Nothing here posts to the ledger by itself.
//
// Everything runs on the owner role; the tables are visible to the whole household.
package staff

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound = errors.New("staff not found")
	ErrInvalid  = errors.New("invalid staff request")
)

// Category is where staff pay is booked.
const Category = "Expenses:Home:Staff"

var Roles = []string{"cook", "driver", "help", "cleaner", "nanny", "gardener", "guard", "other"}

// Staff is one person who works for the household, with this month's position.
type Staff struct {
	ID                int64    `json:"id"`
	Name              string   `json:"name"`
	Role              string   `json:"role"`
	EmployerMemberID  *int64   `json:"employer_member_id,omitempty"`
	SalaryPaise       *int64   `json:"salary_paise,omitempty"`
	PayDay            *int     `json:"pay_day,omitempty"`
	PayMode           string   `json:"pay_mode"`
	VPA               *string  `json:"vpa,omitempty"`
	PaidLeaveDays     float64  `json:"paid_leave_days"`
	DeductLeave       bool     `json:"deduct_leave"`
	RecoverPaiseMonth *int64   `json:"recover_paise_month,omitempty"`
	Status            string   `json:"status"`
	FoundFrom         string   `json:"found_from"`
	JoinedOn          *string  `json:"joined_on,omitempty"`
	LeftOn            *string  `json:"left_on,omitempty"`
	MerchantKeys      []string `json:"-"`

	AdvanceOutstandingPaise int64 `json:"advance_outstanding_paise"`
	Due                     *Due  `json:"due,omitempty"` // this month
}

// Due is what a month's pay comes to.
type Due struct {
	Period         string  `json:"period"` // YYYY-MM
	SalaryPaise    int64   `json:"salary_paise"`
	LeaveDays      float64 `json:"leave_days"`
	LeaveCutPaise  int64   `json:"leave_cut_paise"`
	RecoverPaise   int64   `json:"recover_paise"`
	BonusOwedPaise int64   `json:"bonus_owed_paise"`
	NetPaise       int64   `json:"net_paise"`
	PaidPaise      int64   `json:"paid_paise"` // salary already paid for the period
	Paid           bool    `json:"paid"`
	PayOn          string  `json:"pay_on,omitempty"`
}

// Event is one salary, advance, recovery, bonus, leave or other payment.
type Event struct {
	ID          int64    `json:"id"`
	StaffID     int64    `json:"staff_id"`
	Kind        string   `json:"kind"`
	AmountPaise *int64   `json:"amount_paise,omitempty"`
	Days        *float64 `json:"days,omitempty"`
	Period      *string  `json:"period,omitempty"`
	OnDate      string   `json:"on_date"`
	Status      string   `json:"status"`
	ProposalID  *int64   `json:"proposal_id,omitempty"`
	Source      string   `json:"source"`
	Note        *string  `json:"note,omitempty"`
}

const cols = `id, name, role, employer_member_id, salary_paise, pay_day, pay_mode, vpa, paid_leave_days::float8, deduct_leave,
	recover_paise_month, status, found_from, joined_on::text, left_on::text, merchant_keys`

func scan(row pgx.Row) (Staff, error) {
	var s Staff
	var pd *int16
	err := row.Scan(&s.ID, &s.Name, &s.Role, &s.EmployerMemberID, &s.SalaryPaise, &pd, &s.PayMode, &s.VPA, &s.PaidLeaveDays,
		&s.DeductLeave, &s.RecoverPaiseMonth, &s.Status, &s.FoundFrom, &s.JoinedOn, &s.LeftOn, &s.MerchantKeys)
	if pd != nil {
		d := int(*pd)
		s.PayDay = &d
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return s, err
}

// Get loads one staff member of the household with this month's position.
func Get(ctx context.Context, q db.Q, hh, id int64, now time.Time) (Staff, error) {
	s, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM staff WHERE id = $1 AND household_id = $2`, id, hh))
	if err != nil {
		return s, err
	}
	return s, fill(ctx, q, hh, &s, now)
}

// List: everyone who works (or worked) for the household, active first. Suggested and dismissed
// people are left out unless all.
func List(ctx context.Context, q db.Q, hh int64, all bool, now time.Time) ([]Staff, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM staff WHERE household_id = $1 AND ($2 OR status IN ('active','left'))
		ORDER BY status = 'active' DESC, name`, hh, all)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Staff, error) { return scan(r) })
	if err != nil {
		return nil, err
	}
	for i := range list {
		if err := fill(ctx, q, hh, &list[i], now); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func fill(ctx context.Context, q db.Q, hh int64, s *Staff, now time.Time) error {
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(CASE WHEN kind = 'advance' THEN amount_paise ELSE -amount_paise END), 0)
		FROM staff_event WHERE staff_id = $1 AND kind IN ('advance','recovery') AND status IN ('paid','none','awaiting')`, s.ID).
		Scan(&s.AdvanceOutstandingPaise); err != nil {
		return err
	}
	if s.AdvanceOutstandingPaise < 0 {
		s.AdvanceOutstandingPaise = 0
	}
	if s.Status == "active" && s.SalaryPaise != nil {
		d, err := DueFor(ctx, q, *s, MonthOf(now))
		if err != nil {
			return err
		}
		s.Due = &d
	}
	return nil
}

// MonthOf is the first day of t's month in India.
func MonthOf(t time.Time) time.Time {
	t = t.In(IST)
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// PayDate is the pay day in the period's month (the last day when the month is shorter).
func PayDate(s Staff, period time.Time) time.Time {
	day := 1
	if s.PayDay != nil {
		day = *s.PayDay
	}
	last := period.AddDate(0, 1, -1).Day()
	if day > last {
		day = last
	}
	return time.Date(period.Year(), period.Month(), day, 0, 0, 0, 0, time.UTC)
}

// DueFor works out a month's pay: salary, less leave beyond the paid days (when the household cuts
// for leave), less the advance recovered this month, plus bonuses owed.
func DueFor(ctx context.Context, q db.Q, s Staff, period time.Time) (Due, error) {
	d := Due{Period: period.Format("2006-01")}
	if s.SalaryPaise == nil {
		return d, nil
	}
	d.SalaryPaise = *s.SalaryPaise
	d.PayOn = PayDate(s, period).Format("2006-01-02")
	var recovered int64
	if err := q.QueryRow(ctx, `SELECT
		COALESCE(sum(days) FILTER (WHERE kind = 'leave'), 0)::float8,
		COALESCE(sum(amount_paise) FILTER (WHERE kind = 'salary'), 0),
		COALESCE(sum(amount_paise) FILTER (WHERE kind = 'recovery'), 0)
		FROM staff_event WHERE staff_id = $1 AND period = $2`, s.ID, period).Scan(&d.LeaveDays, &d.PaidPaise, &recovered); err != nil {
		return d, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount_paise), 0) FROM staff_event
		WHERE staff_id = $1 AND kind = 'bonus' AND status = 'owed'`, s.ID).Scan(&d.BonusOwedPaise); err != nil {
		return d, err
	}
	d.Paid = d.PaidPaise > 0
	if s.DeductLeave && d.LeaveDays > s.PaidLeaveDays {
		d.LeaveCutPaise = int64(math.Round((d.LeaveDays - s.PaidLeaveDays) * float64(d.SalaryPaise) / 30))
	}
	if d.Paid {
		d.RecoverPaise = recovered
	} else {
		var out int64
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(CASE WHEN kind = 'advance' THEN amount_paise ELSE -amount_paise END), 0)
			FROM staff_event WHERE staff_id = $1 AND kind IN ('advance','recovery') AND status IN ('paid','none','awaiting')`, s.ID).Scan(&out); err != nil {
			return d, err
		}
		if out > 0 {
			d.RecoverPaise = out
			if s.RecoverPaiseMonth != nil && *s.RecoverPaiseMonth < out {
				d.RecoverPaise = *s.RecoverPaiseMonth
			}
		}
	}
	room := d.SalaryPaise - d.LeaveCutPaise
	if d.RecoverPaise > room {
		d.RecoverPaise = max(room, 0)
	}
	d.NetPaise = max(room-d.RecoverPaise, 0) + d.BonusOwedPaise
	return d, nil
}

// Input adds or changes a staff member. Nil fields are left as they are.
type Input struct {
	Name              *string  `json:"name"`
	Role              *string  `json:"role"`
	EmployerMemberID  *int64   `json:"employer_member_id"`
	SalaryPaise       *int64   `json:"salary_paise"`
	PayDay            *int     `json:"pay_day"`
	PayMode           *string  `json:"pay_mode"`
	VPA               *string  `json:"vpa"`
	PaidLeaveDays     *float64 `json:"paid_leave_days"`
	DeductLeave       *bool    `json:"deduct_leave"`
	RecoverPaiseMonth *int64   `json:"recover_paise_month"` // 0 clears (all at the next salary)
	Status            *string  `json:"status"`              // active | left | dismissed
	JoinedOn          *string  `json:"joined_on"`
}

func validRole(r string) bool {
	for _, x := range Roles {
		if x == r {
			return true
		}
	}
	return false
}

func (in Input) check() error {
	switch {
	case in.Name != nil && (strings.TrimSpace(*in.Name) == "" || len(*in.Name) > 80):
		return fmt.Errorf("%w: a name of up to 80 characters", ErrInvalid)
	case in.Role != nil && !validRole(*in.Role):
		return fmt.Errorf("%w: role is one of %s", ErrInvalid, strings.Join(Roles, ", "))
	case in.SalaryPaise != nil && (*in.SalaryPaise <= 0 || *in.SalaryPaise > 100_000_000):
		return fmt.Errorf("%w: salary must be positive", ErrInvalid)
	case in.PayDay != nil && (*in.PayDay < 1 || *in.PayDay > 31):
		return fmt.Errorf("%w: pay day is 1 to 31", ErrInvalid)
	case in.PayMode != nil && *in.PayMode != "cash" && *in.PayMode != "upi" && *in.PayMode != "bank":
		return fmt.Errorf("%w: pay mode is cash, upi or bank", ErrInvalid)
	case in.VPA != nil && *in.VPA != "" && !strings.Contains(*in.VPA, "@"):
		return fmt.Errorf("%w: a UPI ID looks like name@bank", ErrInvalid)
	case in.PaidLeaveDays != nil && (*in.PaidLeaveDays < 0 || *in.PaidLeaveDays > 31):
		return fmt.Errorf("%w: paid leave is 0 to 31 days a month", ErrInvalid)
	case in.RecoverPaiseMonth != nil && *in.RecoverPaiseMonth < 0:
		return fmt.Errorf("%w: recovery can't be negative", ErrInvalid)
	case in.Status != nil && *in.Status != "active" && *in.Status != "left" && *in.Status != "dismissed":
		return fmt.Errorf("%w: status is active, left or dismissed", ErrInvalid)
	}
	if in.JoinedOn != nil && *in.JoinedOn != "" {
		if _, err := time.Parse("2006-01-02", *in.JoinedOn); err != nil {
			return fmt.Errorf("%w: joined_on is YYYY-MM-DD", ErrInvalid)
		}
	}
	return nil
}

func inHousehold(ctx context.Context, q db.Q, hh, member int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, member, hh).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, member)
	}
	return nil
}

// Create adds someone the member says works for the household. by pays them unless said otherwise.
func Create(ctx context.Context, q db.Q, hh, by int64, in Input, from string, now time.Time) (Staff, error) {
	if in.Name == nil {
		return Staff{}, fmt.Errorf("%w: name is required", ErrInvalid)
	}
	if err := in.check(); err != nil {
		return Staff{}, err
	}
	if from == "" {
		from = "member"
	}
	var id int64
	if err := q.QueryRow(ctx, `INSERT INTO staff (household_id, name, role, employer_member_id, found_from, joined_on)
		VALUES ($1, $2, 'help', $3, $4, $5) RETURNING id`, hh, strings.TrimSpace(*in.Name), by, from, now.In(IST).Format("2006-01-02")).Scan(&id); err != nil {
		return Staff{}, err
	}
	in.Name = nil
	return Update(ctx, q, hh, id, in, now)
}

// Update changes what is said; a UPI ID becomes a payment key, so its payments are linked.
func Update(ctx context.Context, q db.Q, hh, id int64, in Input, now time.Time) (Staff, error) {
	if err := in.check(); err != nil {
		return Staff{}, err
	}
	if in.EmployerMemberID != nil {
		if err := inHousehold(ctx, q, hh, *in.EmployerMemberID); err != nil {
			return Staff{}, err
		}
	}
	var name *string
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		name = &n
	}
	var vpa *string
	if in.VPA != nil {
		v := strings.ToLower(strings.TrimSpace(*in.VPA))
		vpa = &v
	}
	var recover *int64
	clearRecover := in.RecoverPaiseMonth != nil && *in.RecoverPaiseMonth == 0
	if in.RecoverPaiseMonth != nil && *in.RecoverPaiseMonth > 0 {
		recover = in.RecoverPaiseMonth
	}
	var payDay *int16
	if in.PayDay != nil {
		p := int16(*in.PayDay)
		payDay = &p
	}
	var joined *string
	if in.JoinedOn != nil && *in.JoinedOn != "" {
		joined = in.JoinedOn
	}
	tag, err := q.Exec(ctx, `UPDATE staff SET
		name = COALESCE($3, name), role = COALESCE($4, role), employer_member_id = COALESCE($5, employer_member_id),
		salary_paise = COALESCE($6, salary_paise), pay_day = COALESCE($7, pay_day), pay_mode = COALESCE($8, pay_mode),
		vpa = CASE WHEN $9::text IS NULL THEN vpa ELSE NULLIF($9, '') END,
		merchant_keys = CASE WHEN NULLIF($9::text, '') IS NULL OR ('vpa:' || $9) = ANY(merchant_keys) THEN merchant_keys
		                     ELSE array_append(merchant_keys, 'vpa:' || $9) END,
		paid_leave_days = COALESCE($10, paid_leave_days), deduct_leave = COALESCE($11, deduct_leave),
		recover_paise_month = CASE WHEN $13 THEN NULL ELSE COALESCE($12, recover_paise_month) END,
		status = COALESCE($14, status),
		left_on = CASE WHEN $14 = 'left' THEN COALESCE(left_on, $16::date) WHEN $14 = 'active' THEN NULL ELSE left_on END,
		joined_on = COALESCE($15::date, joined_on), updated_at = now()
		WHERE id = $1 AND household_id = $2`,
		id, hh, name, in.Role, in.EmployerMemberID, in.SalaryPaise, payDay, in.PayMode, vpa, in.PaidLeaveDays, in.DeductLeave,
		recover, clearRecover, in.Status, joined, now.In(IST).Format("2006-01-02"))
	if err != nil {
		return Staff{}, err
	}
	if tag.RowsAffected() == 0 {
		return Staff{}, ErrNotFound
	}
	if in.Status != nil && *in.Status != "active" {
		if err := closeCards(ctx, q, hh, id, ""); err != nil {
			return Staff{}, err
		}
	}
	return Get(ctx, q, hh, id, now)
}

// Find matches words ("cook", "Sunita", "driver bhaiya") to an active staff member: a name word
// first, then the role when only one person has it.
func Find(ctx context.Context, q db.Q, hh int64, words string) (*Staff, error) {
	words = strings.ToLower(words)
	if strings.TrimSpace(words) == "" {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM staff WHERE household_id = $1 AND status = 'active'`, hh)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Staff, error) { return scan(r) })
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(words)
	has := func(w string) bool {
		for _, f := range fields {
			if f == w {
				return true
			}
		}
		return false
	}
	for i, s := range list {
		for _, part := range strings.Fields(strings.ToLower(s.Name)) {
			if len(part) >= 3 && has(part) {
				return &list[i], nil
			}
		}
	}
	role := RoleOf(words)
	if role == "" {
		return nil, nil
	}
	var hit *Staff
	for i, s := range list {
		if s.Role == role {
			if hit != nil {
				return nil, nil // two cooks: don't guess
			}
			hit = &list[i]
		}
	}
	return hit, nil
}

var roleWords = map[string]string{
	"cook": "cook", "maharaj": "cook", "khana": "cook", "rasoiya": "cook",
	"driver": "driver", "chauffeur": "driver",
	"maid": "help", "bai": "help", "help": "help", "didi": "help", "kaamwali": "help", "kamwali": "help", "househelp": "help",
	"cleaner": "cleaner", "jhaadu": "cleaner", "sweeper": "cleaner",
	"nanny": "nanny", "aaya": "nanny", "ayah": "nanny",
	"gardener": "gardener", "mali": "gardener", "maali": "gardener",
	"watchman": "guard", "guard": "guard", "chowkidar": "guard",
}

// RoleOf names the role a word in the text speaks of ("" when none).
func RoleOf(text string) string {
	for _, f := range strings.Fields(strings.ToLower(text)) {
		f = strings.Trim(f, ".,!?'\"")
		if r, ok := roleWords[f]; ok {
			return r
		}
	}
	return ""
}

// HasRoleWord says whether the text names a staff role.
func HasRoleWord(text string) bool { return RoleOf(text) != "" }

// Record is a money event (or leave) for a staff member.
type Record struct {
	HouseholdID, StaffID, By int64
	Kind                     string // salary | advance | bonus | leave | other
	AmountPaise              int64
	Days                     float64
	How                      string // cash | upi | later (bonus added to the next salary) | "" (leave)
	ProposalID               *int64 // a payment already captured (dictation, SMS)
	DictationID              *int64
	Source                   string
	Note                     string
	Period                   *time.Time
	On                       time.Time
}

// Add records an event. Cash pay becomes a proposal from the payer's float or wallet (the gate
// decides whether it posts); UPI pay waits for the debit to show up; a bonus "later" is owed and
// added to the next salary. A salary takes this month's advance recovery with it.
func Add(ctx context.Context, q db.Q, r Record) ([]Event, error) {
	s, err := Get(ctx, q, r.HouseholdID, r.StaffID, r.On)
	if err != nil {
		return nil, err
	}
	if s.Status != "active" && s.Status != "suggested" {
		return nil, fmt.Errorf("%w: %s no longer works for the household", ErrInvalid, s.Name)
	}
	if r.Kind == "" {
		// Pay without a kind: the salary when it fits this month's, else asked on a card.
		r.Kind = "unsorted"
		if s.SalaryPaise != nil {
			p := MonthOf(r.On)
			if r.Period != nil {
				p = *r.Period
			}
			due, err := DueFor(ctx, q, s, p)
			if err != nil {
				return nil, err
			}
			if fits(r.AmountPaise, due) {
				r.Kind = "salary"
			}
		}
	}
	switch r.Kind {
	case "salary", "advance", "bonus", "other", "unsorted":
		if r.AmountPaise <= 0 && !(r.Kind == "salary" && s.SalaryPaise != nil) {
			return nil, fmt.Errorf("%w: how much?", ErrInvalid)
		}
	case "leave":
		if r.Days <= 0 {
			r.Days = 1
		}
		if r.Days > 31 {
			return nil, fmt.Errorf("%w: at most 31 days of leave", ErrInvalid)
		}
	default:
		return nil, fmt.Errorf("%w: kind is salary, advance, bonus, leave or other", ErrInvalid)
	}
	if r.Kind == "unsorted" && r.AmountPaise <= 0 {
		return nil, fmt.Errorf("%w: how much?", ErrInvalid)
	}
	if r.Source == "" {
		r.Source = "member"
	}
	period := MonthOf(r.On)
	if r.Period != nil {
		period = *r.Period
	}
	var due Due
	if r.Kind == "salary" {
		if due, err = DueFor(ctx, q, s, period); err != nil {
			return nil, err
		}
		if r.AmountPaise <= 0 {
			r.AmountPaise = due.NetPaise
		}
		if r.AmountPaise <= 0 {
			return nil, fmt.Errorf("%w: nothing to pay this month", ErrInvalid)
		}
	}
	status := "paid"
	switch {
	case r.Kind == "leave":
		status = "none"
	case r.ProposalID != nil:
	case r.How == "later" && r.Kind == "bonus":
		status = "owed"
	case r.How == "upi" || r.How == "bank":
		status = "awaiting"
	default:
		r.How = "cash"
	}
	var note *string
	if r.Note != "" {
		n := r.Note
		if len(n) > 300 {
			n = n[:300]
		}
		note = &n
	}
	var amount *int64
	var days *float64
	if r.Kind == "leave" {
		days = &r.Days
	} else {
		amount = &r.AmountPaise
	}
	var per *time.Time
	if r.Kind == "salary" || r.Kind == "leave" {
		per = &period
	}
	var e Event
	if err := scanEvent(q.QueryRow(ctx, `INSERT INTO staff_event (household_id, staff_id, kind, amount_paise, days, period, on_date, status,
		proposal_id, dictation_id, by_member_id, source, note) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING `+eventCols,
		r.HouseholdID, s.ID, r.Kind, amount, days, per, r.On.In(IST).Format("2006-01-02"), status, r.ProposalID, r.DictationID,
		r.By, r.Source, note), &e); err != nil {
		return nil, err
	}
	out := []Event{e}
	if status == "paid" && r.ProposalID == nil && r.Kind != "leave" {
		pid, err := proposeCash(ctx, q, r, s)
		if err != nil {
			return nil, err
		}
		if _, err := q.Exec(ctx, `UPDATE staff_event SET proposal_id = $2 WHERE id = $1`, e.ID, pid); err != nil {
			return nil, err
		}
		out[0].ProposalID = &pid
	} else if r.ProposalID != nil {
		if err := categorise(ctx, q, r.HouseholdID, *r.ProposalID, s, r.Kind); err != nil {
			return nil, err
		}
	}
	if r.Kind == "unsorted" {
		if err := openSortCard(ctx, q, r.HouseholdID, s, e.ID, r.AmountPaise, r.By, r.On); err != nil {
			return nil, err
		}
	}
	if r.Kind == "salary" && !due.Paid {
		extra, err := settleMonth(ctx, q, s, period, due, r)
		if err != nil {
			return nil, err
		}
		out = append(out, extra...)
		if err := closeCards(ctx, q, r.HouseholdID, s.ID, "staff_payday:"+fmt.Sprint(s.ID)+":"+period.Format("2006-01")); err != nil {
			return nil, err
		}
	}
	if r.Kind == "bonus" {
		if err := closeCards(ctx, q, r.HouseholdID, s.ID, fmt.Sprintf("staff_bonus:%d:%d", s.ID, r.On.In(IST).Year())); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// settleMonth: with the month's salary paid, the advance it recovered is booked and owed bonuses
// it carried are marked paid (when the amount paid covered them).
func settleMonth(ctx context.Context, q db.Q, s Staff, period time.Time, due Due, r Record) ([]Event, error) {
	var out []Event
	if due.RecoverPaise > 0 && r.AmountPaise <= due.NetPaise+due.NetPaise/20 && r.AmountPaise >= due.NetPaise-due.NetPaise/20 {
		var e Event
		if err := scanEvent(q.QueryRow(ctx, `INSERT INTO staff_event (household_id, staff_id, kind, amount_paise, period, on_date, status,
			by_member_id, source, note) VALUES ($1,$2,'recovery',$3,$4,$5,'none',$6,$7,'held back from the salary') RETURNING `+eventCols,
			r.HouseholdID, s.ID, due.RecoverPaise, period, r.On.In(IST).Format("2006-01-02"), r.By, r.Source), &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if due.BonusOwedPaise > 0 && r.AmountPaise >= due.NetPaise-due.NetPaise/20 {
		if _, err := q.Exec(ctx, `UPDATE staff_event SET status = 'paid', note = COALESCE(note, 'paid with the salary')
			WHERE staff_id = $1 AND kind = 'bonus' AND status = 'owed'`, s.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const eventCols = `id, staff_id, kind, amount_paise, days::float8, to_char(period, 'YYYY-MM'), on_date::text, status, proposal_id, source, note`

func scanEvent(row pgx.Row, e *Event) error {
	err := row.Scan(&e.ID, &e.StaffID, &e.Kind, &e.AmountPaise, &e.Days, &e.Period, &e.OnDate, &e.Status, &e.ProposalID, &e.Source, &e.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Events lists a staff member's events, newest first.
func Events(ctx context.Context, q db.Q, hh, staffID int64, limit int) ([]Event, error) {
	rows, err := q.Query(ctx, `SELECT `+eventCols+` FROM staff_event WHERE household_id = $1 AND ($2 = 0 OR staff_id = $2)
		ORDER BY on_date DESC, id DESC LIMIT $3`, hh, staffID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		return e, scanEvent(r, &e)
	})
}

// Sort names what an unsorted payment was (the staff_payment card's tap).
func Sort(ctx context.Context, q db.Q, hh, eventID int64, kind string, now time.Time) (Event, error) {
	var e Event
	if err := scanEvent(q.QueryRow(ctx, `SELECT `+eventCols+` FROM staff_event WHERE id = $1 AND household_id = $2`, eventID, hh), &e); err != nil {
		return e, err
	}
	if kind != "salary" && kind != "advance" && kind != "bonus" && kind != "other" {
		return e, fmt.Errorf("%w: kind is salary, advance, bonus or other", ErrInvalid)
	}
	if e.AmountPaise == nil || (e.Kind != "unsorted" && e.Kind != "salary" && e.Kind != "advance" && e.Kind != "bonus" && e.Kind != "other") {
		return e, fmt.Errorf("%w: only a payment can be sorted", ErrInvalid)
	}
	on, _ := time.Parse("2006-01-02", e.OnDate)
	var period *time.Time
	if kind == "salary" {
		p := MonthOf(on.Add(12 * time.Hour))
		period = &p
	}
	if _, err := q.Exec(ctx, `UPDATE staff_event SET kind = $2, period = $3 WHERE id = $1`, e.ID, kind, period); err != nil {
		return e, err
	}
	if kind == "salary" {
		if err := closeCards(ctx, q, hh, e.StaffID, "staff_payday:"+fmt.Sprint(e.StaffID)+":"+period.Format("2006-01")); err != nil {
			return e, err
		}
	}
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'staff_payment' AND status = 'open' AND payload->>'event_id' = $2`, hh, fmt.Sprint(e.ID)); err != nil {
		return e, err
	}
	if e.ProposalID != nil {
		var s Staff
		s, err := Get(ctx, q, hh, e.StaffID, now)
		if err != nil {
			return e, err
		}
		if err := categorise(ctx, q, hh, *e.ProposalID, s, kind); err != nil {
			return e, err
		}
	}
	err := scanEvent(q.QueryRow(ctx, `SELECT `+eventCols+` FROM staff_event WHERE id = $1`, e.ID), &e)
	return e, err
}

// closeCards resolves a staff member's open cards: one by dedupe key, or all of them ("").
func closeCards(ctx context.Context, q db.Q, hh, staffID int64, key string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND status = 'open' AND kind IN ('staff_found','staff_payday','staff_payment','staff_bonus')
		  AND payload->>'staff_id' = $2 AND ($3 = '' OR dedupe_key = $3)`, hh, fmt.Sprint(staffID), key)
	return err
}

func label(s Staff, kind string) string {
	what := map[string]string{"salary": "salary", "advance": "advance", "bonus": "bonus", "other": "", "unsorted": ""}[kind]
	return strings.TrimSpace(s.Name + " (" + s.Role + ") " + what)
}

// categorise books a staff payment to Expenses:Home:Staff (unless the member already chose) and
// notes who and what it was.
func categorise(ctx context.Context, q db.Q, hh, pid int64, s Staff, kind string) error {
	cat, err := ledger.EnsureAccount(ctx, q, hh, Category, "expense", nil)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = COALESCE(suggested_account_id, $2),
		note = COALESCE(note, $3) WHERE id = $1 AND household_id = $4`, pid, cat, label(s, kind), hh)
	return err
}

// proposeCash makes a cash payment the payer said they made into a proposal from their open float
// (cash someone gave them) or else their own wallet.
func proposeCash(ctx context.Context, q db.Q, r Record, s Staff) (int64, error) {
	var reg int64
	f, err := floats.OpenFor(ctx, q, r.HouseholdID, r.By)
	if err != nil {
		return 0, err
	}
	if f != nil {
		reg = f.RegistryID
	} else if reg, err = floats.Wallet(ctx, q, r.HouseholdID, r.By); err != nil {
		return 0, err
	}
	text := fmt.Sprintf("Paid %s %s in cash: %s", s.Name, splitwise.Rupees(r.AmountPaise), r.Kind)
	sum := sha256.Sum256([]byte(text))
	ref := fmt.Sprintf("staff:%d:%s:%d", s.ID, r.Kind, time.Now().UnixNano())
	var ev int64
	if err := q.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'manual', $3, $4, 'staff', $5, $6) RETURNING id`,
		r.HouseholdID, r.By, ref, r.On, text, hex.EncodeToString(sum[:])).Scan(&ev); err != nil {
		return 0, err
	}
	c := capture.Caller{HouseholdID: r.HouseholdID, MemberID: r.By}
	on := r.On
	src := capture.Source{RawEventID: ev, Sender: "staff", ReceivedAt: on, DocKind: "dictation", Channel: "dictation",
		RegistryID: &reg, SpentFor: "family"}
	pr, err := capture.Propose(ctx, q, c, src, capture.Parsed{AmountPaise: r.AmountPaise, Direction: "debit",
		Counterparty: s.Name, OccurredAt: &on}, 1, on)
	if err != nil {
		return 0, err
	}
	if pr.ProposalID == nil {
		return 0, fmt.Errorf("%w: couldn't record the payment: %s", ErrInvalid, pr.Message)
	}
	if pr.Status == "new" {
		if err := categorise(ctx, q, r.HouseholdID, *pr.ProposalID, s, r.Kind); err != nil {
			return 0, err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET spent_for = 'family', spent_for_member_id = NULL
			WHERE id = $1 AND status = 'pending' AND spent_by_member_id IS NOT NULL`, *pr.ProposalID); err != nil {
			return 0, err
		}
	}
	return *pr.ProposalID, nil
}

func rupees(p int64) string { return splitwise.Rupees(p) }

// fits: an amount reads as the month's pay when it isn't paid yet and is within 30% of it.
func fits(amount int64, due Due) bool {
	want := due.NetPaise
	if want <= 0 {
		want = due.SalaryPaise
	}
	return !due.Paid && want > 0 && amount*10 >= want*7 && amount*10 <= want*13
}

// openSortCard asks what a payment to a staff member was.
func openSortCard(ctx context.Context, q db.Q, hh int64, s Staff, eventID, amount, to int64, on time.Time) error {
	_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &to, Kind: "staff_payment",
		DedupeKey: fmt.Sprintf("staff_payment:%d", eventID),
		Title:     fmt.Sprintf("%s to %s on %s: what was it?", rupees(amount), s.Name, on.In(IST).Format("2 Jan")),
		Payload: map[string]any{"staff_id": s.ID, "event_id": eventID, "name": s.Name, "role": s.Role, "amount_paise": amount,
			"salary_paid": s.Due != nil && s.Due.Paid}})
	return err
}
