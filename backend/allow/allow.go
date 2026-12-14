// Package allow keeps allowances (pocket money) and money requests (spec, feature catalogue F1).
//
//   - An allowance is a standing amount one member pays another every week or month, with an
//     optional budget for the member's own spending in each period. Each period's instalment is a
//     money_request of kind 'allowance', approved from the start, and the payer gets a card that
//     opens their UPI app with the amount filled in.
//   - A request is a member asking for money ("₹2,000 for books"). Its approver (a named member, or
//     any admin) gets a card: approve and pay through a prefilled UPI link, or decline with a note.
//
// Nothing here moves money. A request is closed by the payment itself, read from the sources: the
// payer's debit naming the requester, or the requester's credit of the same amount soon after.
// "Paid in cash" closes one by hand. Writes run on the owner role after the checks here.
package allow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/settle"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/upi"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound  = errors.New("not found")
	ErrInvalid   = errors.New("invalid request")
	ErrForbidden = errors.New("not allowed")
	ErrDecided   = errors.New("already decided")
)

const (
	// MaxPaise caps one request or allowance (₹10 lakh): a typo guard, not a policy.
	MaxPaise = 100_000_000
	// payWindow: how long after approval (or the period start) a payment is looked for.
	payWindow = 14
)

// Rupees writes paise as ₹1,23,456 (₹1,234.50 with paise).
func Rupees(p int64) string { return splitwise.Rupees(p) }

// Member is who is asking: their id and whether they are an admin.
type Member struct {
	HouseholdID, ID int64
	Admin           bool
}

// Who looks up a member's role.
func Who(ctx context.Context, q db.Q, hh, member int64) (Member, error) {
	var role string
	err := q.QueryRow(ctx, `SELECT role FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	return Member{HouseholdID: hh, ID: member, Admin: role == "admin"}, err
}

func names(ctx context.Context, q db.Q, hh int64) (map[int64]string, error) {
	rows, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1`, hh)
	if err != nil {
		return nil, err
	}
	out := map[int64]string{}
	var id int64
	var n string
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error { out[id] = n; return nil })
	return out, err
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

// PeriodStart is the first day of the period holding d: the latest weekday `day` (1 Monday .. 7
// Sunday) or day of the month `day` (1..28) on or before d.
func PeriodStart(period string, day int, d time.Time) time.Time {
	d = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	if period == "weekly" {
		wd := int(d.Weekday())
		if wd == 0 {
			wd = 7
		}
		back := (wd - day + 7) % 7
		return d.AddDate(0, 0, -back)
	}
	s := time.Date(d.Year(), d.Month(), day, 0, 0, 0, 0, time.UTC)
	if s.After(d) {
		s = s.AddDate(0, -1, 0)
	}
	return s
}

// NextStart is the first day of the period after the one starting on start.
func NextStart(period string, start time.Time) time.Time {
	if period == "weekly" {
		return start.AddDate(0, 0, 7)
	}
	return start.AddDate(0, 1, 0)
}

func day(t time.Time) string { return t.Format("2006-01-02") }

func today(now time.Time) time.Time {
	n := now.In(IST)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
}

// ---------------------------------------------------------------------------------------------
// Allowances

type Allowance struct {
	ID            int64   `json:"id"`
	MemberID      int64   `json:"member_id"`
	Member        string  `json:"member"`
	PayerMemberID int64   `json:"payer_member_id"`
	Payer         string  `json:"payer"`
	AmountPaise   int64   `json:"amount_paise"`
	Period        string  `json:"period"`
	Day           int     `json:"day"`
	BudgetPaise   *int64  `json:"budget_paise,omitempty"`
	Note          *string `json:"note,omitempty"`
	StartsOn      string  `json:"starts_on"`
	Status        string  `json:"status"`
	// This period: when it started and ends, the instalment's state, and spending against the budget.
	PeriodStart string `json:"period_start"`
	PeriodEnd   string `json:"period_end"`
	Instalment  string `json:"instalment"` // not_due, approved (to pay), paid, cancelled (skipped)
	SpentPaise  int64  `json:"spent_paise"`
}

type AllowanceInput struct {
	MemberID      int64   `json:"member_id"`
	PayerMemberID *int64  `json:"payer_member_id"`
	AmountPaise   int64   `json:"amount_paise"`
	Period        string  `json:"period"`
	Day           *int    `json:"day"`
	BudgetPaise   *int64  `json:"budget_paise"`
	Note          *string `json:"note"`
	StartsOn      string  `json:"starts_on"`
}

func checkAmount(p int64, what string) error {
	if p <= 0 || p > MaxPaise {
		return fmt.Errorf("%w: %s must be between ₹0.01 and %s", ErrInvalid, what, Rupees(MaxPaise))
	}
	return nil
}

// CreateAllowance starts an allowance. An admin may set one up for anyone; any member for one they
// pay themselves.
func CreateAllowance(ctx context.Context, q db.Q, by Member, in AllowanceInput, now time.Time) (Allowance, error) {
	hh := by.HouseholdID
	payer := by.ID
	if in.PayerMemberID != nil {
		payer = *in.PayerMemberID
	}
	if payer != by.ID && !by.Admin {
		return Allowance{}, fmt.Errorf("%w: only an admin can set up an allowance someone else pays", ErrForbidden)
	}
	if err := inHousehold(ctx, q, hh, in.MemberID); err != nil {
		return Allowance{}, err
	}
	if err := inHousehold(ctx, q, hh, payer); err != nil {
		return Allowance{}, err
	}
	if in.MemberID == payer {
		return Allowance{}, fmt.Errorf("%w: the payer and the member must differ", ErrInvalid)
	}
	if err := checkAmount(in.AmountPaise, "amount_paise"); err != nil {
		return Allowance{}, err
	}
	if in.Period == "" {
		in.Period = "monthly"
	}
	if in.Period != "weekly" && in.Period != "monthly" {
		return Allowance{}, fmt.Errorf("%w: period must be weekly or monthly", ErrInvalid)
	}
	starts := today(now)
	if in.StartsOn != "" {
		t, err := time.Parse("2006-01-02", in.StartsOn)
		if err != nil {
			return Allowance{}, fmt.Errorf("%w: starts_on must be YYYY-MM-DD", ErrInvalid)
		}
		starts = t
	}
	d := 1
	if in.Day != nil {
		d = *in.Day
	} else if in.Period == "weekly" {
		d = int(starts.Weekday())
		if d == 0 {
			d = 7
		}
	} else if starts.Day() <= 28 {
		d = starts.Day()
	}
	if (in.Period == "weekly" && (d < 1 || d > 7)) || (in.Period == "monthly" && (d < 1 || d > 28)) {
		return Allowance{}, fmt.Errorf("%w: day must be 1-7 (Monday-Sunday) for weekly or 1-28 for monthly", ErrInvalid)
	}
	if in.BudgetPaise != nil {
		if err := checkAmount(*in.BudgetPaise, "budget_paise"); err != nil {
			return Allowance{}, err
		}
	}
	note := trimNote(in.Note, 100)
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO allowance (household_id, member_id, payer_member_id, amount_paise, period, day,
		  budget_paise, note, starts_on, created_by_member_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id`,
		hh, in.MemberID, payer, in.AmountPaise, in.Period, d, in.BudgetPaise, note, starts, by.ID).Scan(&id)
	if err != nil {
		return Allowance{}, err
	}
	return GetAllowance(ctx, q, by, id, now)
}

func trimNote(n *string, max int) *string {
	if n == nil {
		return nil
	}
	s := strings.TrimSpace(*n)
	if s == "" {
		return nil
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return &s
}

// AllowancePatch changes an allowance; nil fields are kept. ClearBudget drops the budget.
type AllowancePatch struct {
	AmountPaise *int64  `json:"amount_paise"`
	BudgetPaise *int64  `json:"budget_paise"`
	ClearBudget bool    `json:"clear_budget"`
	Status      *string `json:"status"` // active, paused, ended
	Note        *string `json:"note"`
}

// UpdateAllowance: the payer or an admin changes the amount or budget, pauses, resumes or ends it.
func UpdateAllowance(ctx context.Context, q db.Q, by Member, id int64, p AllowancePatch, now time.Time) (Allowance, error) {
	a, err := GetAllowance(ctx, q, by, id, now)
	if err != nil {
		return a, err
	}
	if a.PayerMemberID != by.ID && !by.Admin {
		return a, fmt.Errorf("%w: only the payer or an admin changes an allowance", ErrForbidden)
	}
	if a.Status == "ended" {
		return a, fmt.Errorf("%w: the allowance has ended", ErrDecided)
	}
	if p.AmountPaise != nil {
		if err := checkAmount(*p.AmountPaise, "amount_paise"); err != nil {
			return a, err
		}
	}
	if p.BudgetPaise != nil {
		if err := checkAmount(*p.BudgetPaise, "budget_paise"); err != nil {
			return a, err
		}
	}
	if p.Status != nil && *p.Status != "active" && *p.Status != "paused" && *p.Status != "ended" {
		return a, fmt.Errorf("%w: status must be active, paused or ended", ErrInvalid)
	}
	_, err = q.Exec(ctx, `UPDATE allowance SET amount_paise = COALESCE($2, amount_paise),
		  budget_paise = CASE WHEN $3 THEN NULL ELSE COALESCE($4, budget_paise) END,
		  status = COALESCE($5, status), note = CASE WHEN $6::text IS NULL THEN note ELSE NULLIF($6, '') END, updated_at = now()
		WHERE id = $1`, id, p.AmountPaise, p.ClearBudget, p.BudgetPaise, p.Status, trimNote(p.Note, 100))
	if err != nil {
		return a, err
	}
	if p.Status != nil && *p.Status != "active" {
		// Pausing or ending skips an instalment nobody paid yet.
		if err := closeOpen(ctx, q, `allowance_id = $1 AND status IN ('pending','approved')`, id); err != nil {
			return a, err
		}
	}
	return GetAllowance(ctx, q, by, id, now)
}

// closeOpen cancels the open requests chosen by where (one $1) and clears their cards.
func closeOpen(ctx context.Context, q db.Q, where string, arg any) error {
	rows, err := q.Query(ctx, `UPDATE money_request SET status = 'cancelled', decided_at = COALESCE(decided_at, now())
		WHERE `+where+` RETURNING id`, arg)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := resolveCards(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

const allowanceCols = `a.id, a.member_id, a.payer_member_id, a.amount_paise, a.period, a.day, a.budget_paise, a.note,
	to_char(a.starts_on, 'YYYY-MM-DD'), a.status`

// visibleAllowance: the member, the payer and admins see an allowance.
const visibleAllowance = `(a.member_id = $2 OR a.payer_member_id = $2 OR $3)`

func GetAllowance(ctx context.Context, q db.Q, by Member, id int64, now time.Time) (Allowance, error) {
	list, err := listAllowances(ctx, q, by, "a.id = $4", id, now)
	if err != nil {
		return Allowance{}, err
	}
	if len(list) == 0 {
		return Allowance{}, ErrNotFound
	}
	return list[0], nil
}

// ListAllowances: every allowance the member gets, pays, or (an admin) can see, ended ones last.
func ListAllowances(ctx context.Context, q db.Q, by Member, now time.Time) ([]Allowance, error) {
	return listAllowances(ctx, q, by, "$4::bigint IS NULL", nil, now)
}

func listAllowances(ctx context.Context, q db.Q, by Member, where string, arg any, now time.Time) ([]Allowance, error) {
	nm, err := names(ctx, q, by.HouseholdID)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT `+allowanceCols+` FROM allowance a
		WHERE a.household_id = $1 AND `+visibleAllowance+` AND `+where+`
		ORDER BY a.status = 'ended', a.id`, by.HouseholdID, by.ID, by.Admin, arg)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Allowance, error) {
		var a Allowance
		err := r.Scan(&a.ID, &a.MemberID, &a.PayerMemberID, &a.AmountPaise, &a.Period, &a.Day, &a.BudgetPaise, &a.Note, &a.StartsOn, &a.Status)
		return a, err
	})
	if err != nil {
		return nil, err
	}
	t := today(now)
	for i := range out {
		a := &out[i]
		a.Member, a.Payer = nm[a.MemberID], nm[a.PayerMemberID]
		s := PeriodStart(a.Period, a.Day, t)
		a.PeriodStart, a.PeriodEnd = day(s), day(NextStart(a.Period, s).AddDate(0, 0, -1))
		a.Instalment = "not_due"
		var st string
		err := q.QueryRow(ctx, `SELECT status FROM money_request WHERE allowance_id = $1 AND period_start = $2`, a.ID, s).Scan(&st)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			a.Instalment = st
		}
		if a.SpentPaise, err = Spent(ctx, q, by.HouseholdID, a.MemberID, s, t); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Spent is what the member spent on themselves from from to to (inclusive): expense postings of
// entries they spent, for themselves (or not said), refunds taken off.
func Spent(ctx context.Context, q db.Q, hh, member int64, from, to time.Time) (int64, error) {
	var n int64
	// The payment's lines as they stand now: one re-filed to a loan or a transfer no longer counts.
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0)::bigint
		FROM txn_attribution t JOIN journal_entry e ON e.id = t.entry_id
		CROSS JOIN LATERAL entry_lines(e.id) p JOIN account a ON a.id = p.account_id AND a.kind = 'expense'
		WHERE t.household_id = $1 AND t.spent_by_member_id = $2
		  AND (t.spent_for IS NULL OR (t.spent_for = 'member' AND t.spent_for_member_id = $2))
		  AND e.entry_date BETWEEN $3 AND $4`, hh, member, from, to).Scan(&n)
	return n, err
}

// ---------------------------------------------------------------------------------------------
// Requests

type Request struct {
	ID          int64   `json:"id"`
	Kind        string  `json:"kind"` // request, allowance
	RequesterID int64   `json:"requester_member_id"`
	Requester   string  `json:"requester"`
	ApproverID  *int64  `json:"approver_member_id,omitempty"`
	Approver    string  `json:"approver"` // a name, or "an admin"
	AmountPaise int64   `json:"amount_paise"`
	Purpose     string  `json:"purpose"`
	AllowanceID *int64  `json:"allowance_id,omitempty"`
	PeriodStart *string `json:"period_start,omitempty"`
	Status      string  `json:"status"`
	DecidedBy   string  `json:"decided_by,omitempty"`
	DecidedAt   *string `json:"decided_at,omitempty"`
	AnswerNote  *string `json:"answer_note,omitempty"`
	PaidHow     *string `json:"paid_how,omitempty"`
	PaidAt      *string `json:"paid_at,omitempty"`
	PaidEntryID *int64  `json:"paid_entry_id,omitempty"`
	CreatedAt   string  `json:"created_at"`
	// VPA is the requester's UPI ID to pay (shown to whoever can approve or pay it).
	VPA string `json:"vpa,omitempty"`
	// UPILink is the prefilled payment link for an approved, unpaid request.
	UPILink string `json:"upi_link,omitempty"`
}

type RequestInput struct {
	AmountPaise      int64  `json:"amount_paise"`
	Purpose          string `json:"purpose"`
	ApproverMemberID *int64 `json:"approver_member_id"`
}

// CreateRequest: the member asks for money. The approver is the member they name, else any admin
// (another admin, when the asker is the only one... then they name someone).
func CreateRequest(ctx context.Context, q db.Q, by Member, in RequestInput, now time.Time) (Request, error) {
	if err := checkAmount(in.AmountPaise, "amount_paise"); err != nil {
		return Request{}, err
	}
	purpose := strings.TrimSpace(in.Purpose)
	if purpose == "" {
		return Request{}, fmt.Errorf("%w: say what it's for", ErrInvalid)
	}
	if r := []rune(purpose); len(r) > 100 {
		purpose = string(r[:100])
	}
	if in.ApproverMemberID != nil {
		if *in.ApproverMemberID == by.ID {
			return Request{}, fmt.Errorf("%w: ask someone else", ErrInvalid)
		}
		if err := inHousehold(ctx, q, by.HouseholdID, *in.ApproverMemberID); err != nil {
			return Request{}, err
		}
	} else {
		var others int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM member WHERE household_id = $1 AND role = 'admin' AND id <> $2`,
			by.HouseholdID, by.ID).Scan(&others); err != nil {
			return Request{}, err
		}
		if others == 0 {
			return Request{}, fmt.Errorf("%w: name who to ask (approver_member_id)", ErrInvalid)
		}
	}
	// The same ask twice (a double tap) is one request.
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM money_request WHERE household_id = $1 AND requester_member_id = $2 AND kind = 'request'
		AND status = 'pending' AND amount_paise = $3 AND lower(purpose) = lower($4) AND approver_member_id IS NOT DISTINCT FROM $5`,
		by.HouseholdID, by.ID, in.AmountPaise, purpose, in.ApproverMemberID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `INSERT INTO money_request (household_id, kind, requester_member_id, approver_member_id, amount_paise, purpose)
			VALUES ($1, 'request', $2, $3, $4, $5) RETURNING id`, by.HouseholdID, by.ID, in.ApproverMemberID, in.AmountPaise, purpose).Scan(&id)
		if err != nil {
			return Request{}, err
		}
		if err := openCard(ctx, q, by.HouseholdID, id); err != nil {
			return Request{}, err
		}
	} else if err != nil {
		return Request{}, err
	}
	return GetRequest(ctx, q, by, id)
}

const requestCols = `r.id, r.kind, r.requester_member_id, r.approver_member_id, r.amount_paise, r.purpose, r.allowance_id,
	to_char(r.period_start, 'YYYY-MM-DD'), r.status, r.decided_by_member_id, to_char(r.decided_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD"T"HH24:MI'),
	r.answer_note, r.paid_how, to_char(r.paid_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD"T"HH24:MI'),
	(SELECT p.entry_id FROM txn_proposal p WHERE p.id = r.paid_proposal_id),
	to_char(r.created_at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD"T"HH24:MI')`

// visibleRequest: the requester, the approver, and admins see a request.
const visibleRequest = `(r.requester_member_id = $2 OR r.approver_member_id = $2 OR $3)`

func GetRequest(ctx context.Context, q db.Q, by Member, id int64) (Request, error) {
	list, err := listRequests(ctx, q, by, "r.id = $4", id, 1)
	if err != nil {
		return Request{}, err
	}
	if len(list) == 0 {
		return Request{}, ErrNotFound
	}
	return list[0], nil
}

// ListRequests: requests the member made or can answer: open ones, then the latest decided.
func ListRequests(ctx context.Context, q db.Q, by Member, limit int) ([]Request, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return listRequests(ctx, q, by, "$4::bigint IS NULL", nil, limit)
}

func listRequests(ctx context.Context, q db.Q, by Member, where string, arg any, limit int) ([]Request, error) {
	nm, err := names(ctx, q, by.HouseholdID)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT `+requestCols+` FROM money_request r
		WHERE r.household_id = $1 AND `+visibleRequest+` AND `+where+`
		ORDER BY r.status NOT IN ('pending','approved'), r.created_at DESC, r.id DESC LIMIT $5`, by.HouseholdID, by.ID, by.Admin, arg, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Request, error) {
		var r Request
		var decidedBy *int64
		err := row.Scan(&r.ID, &r.Kind, &r.RequesterID, &r.ApproverID, &r.AmountPaise, &r.Purpose, &r.AllowanceID, &r.PeriodStart,
			&r.Status, &decidedBy, &r.DecidedAt, &r.AnswerNote, &r.PaidHow, &r.PaidAt, &r.PaidEntryID, &r.CreatedAt)
		if decidedBy != nil {
			r.DecidedBy = nm[*decidedBy]
		}
		return r, err
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		r := &out[i]
		r.Requester = nm[r.RequesterID]
		r.Approver = "an admin"
		if r.ApproverID != nil {
			r.Approver = nm[*r.ApproverID]
		}
		if (r.Status == "pending" || r.Status == "approved") && r.RequesterID != by.ID {
			if r.VPA, err = settle.MemberVPA(ctx, q, by.HouseholdID, r.RequesterID); err != nil {
				return nil, err
			}
			if r.Status == "approved" {
				r.UPILink = upi.Link(r.VPA, r.Requester, r.AmountPaise, r.Purpose)
			}
		}
	}
	return out, nil
}

// canAnswer: the named approver, or any admin when none is named (or as a fallback for an allowance
// instalment). Never the requester.
func canAnswer(by Member, r Request) bool {
	if r.RequesterID == by.ID {
		return false
	}
	if r.ApproverID != nil && *r.ApproverID == by.ID {
		return true
	}
	return by.Admin
}

// Decide approves (optionally for a different amount) or declines a pending request.
func Decide(ctx context.Context, q db.Q, by Member, id int64, approve bool, amount *int64, note string) (Request, error) {
	r, err := GetRequest(ctx, q, by, id)
	if err != nil {
		return r, err
	}
	if !canAnswer(by, r) {
		return r, fmt.Errorf("%w: only %s can answer this", ErrForbidden, r.Approver)
	}
	if r.Status != "pending" {
		if approve && r.Status == "approved" && amount == nil {
			return r, nil // approve twice (the card and the notification): already done
		}
		return r, fmt.Errorf("%w: it is %s", ErrDecided, r.Status)
	}
	if amount != nil {
		if err := checkAmount(*amount, "amount_paise"); err != nil {
			return r, err
		}
	}
	status := "declined"
	if approve {
		status = "approved"
	}
	n := trimNote(&note, 300)
	if _, err := q.Exec(ctx, `UPDATE money_request SET status = $2, amount_paise = COALESCE($3, amount_paise),
		decided_by_member_id = $4, decided_at = now(), answer_note = $5,
		approver_member_id = COALESCE(approver_member_id, $4) WHERE id = $1`, id, status, amount, by.ID, n); err != nil {
		return r, err
	}
	if err := resolveCards(ctx, q, id); err != nil {
		return r, err
	}
	if approve {
		if err := openCard(ctx, q, by.HouseholdID, id); err != nil {
			return r, err
		}
	}
	if err := answerCard(ctx, q, by.HouseholdID, id); err != nil {
		return r, err
	}
	return GetRequest(ctx, q, by, id)
}

// MarkPaid closes an approved (or pending: approving it) request paid outside UPI: cash, or a
// payment the sources didn't catch.
func MarkPaid(ctx context.Context, q db.Q, by Member, id int64, how string) (Request, error) {
	r, err := GetRequest(ctx, q, by, id)
	if err != nil {
		return r, err
	}
	if !canAnswer(by, r) {
		return r, fmt.Errorf("%w: only %s can mark it paid", ErrForbidden, r.Approver)
	}
	if r.Status == "paid" {
		return r, nil
	}
	if r.Status != "pending" && r.Status != "approved" {
		return r, fmt.Errorf("%w: it is %s", ErrDecided, r.Status)
	}
	if how == "" {
		how = "cash"
	}
	if how != "cash" && how != "upi" && how != "other" {
		return r, fmt.Errorf("%w: how must be cash, upi or other", ErrInvalid)
	}
	if _, err := q.Exec(ctx, `UPDATE money_request SET status = 'paid', paid_how = $2, paid_at = now(),
		decided_by_member_id = COALESCE(decided_by_member_id, $3), decided_at = COALESCE(decided_at, now()),
		approver_member_id = COALESCE(approver_member_id, $3) WHERE id = $1`, id, how, by.ID); err != nil {
		return r, err
	}
	if err := resolveCards(ctx, q, id); err != nil {
		return r, err
	}
	if err := answerCard(ctx, q, by.HouseholdID, id); err != nil {
		return r, err
	}
	return GetRequest(ctx, q, by, id)
}

// Cancel: the requester withdraws a pending request, or the payer skips this period's pocket money.
func Cancel(ctx context.Context, q db.Q, by Member, id int64) (Request, error) {
	r, err := GetRequest(ctx, q, by, id)
	if err != nil {
		return r, err
	}
	switch {
	case r.Kind == "request" && r.RequesterID == by.ID && r.Status == "pending":
	case r.Kind == "allowance" && canAnswer(by, r) && (r.Status == "approved" || r.Status == "pending"):
	case r.Status == "cancelled":
		return r, nil
	case r.Status != "pending" && r.Status != "approved":
		return r, fmt.Errorf("%w: it is %s", ErrDecided, r.Status)
	default:
		return r, fmt.Errorf("%w: you can't withdraw this", ErrForbidden)
	}
	if err := closeOpen(ctx, q, `id = $1`, id); err != nil {
		return r, err
	}
	return GetRequest(ctx, q, by, id)
}

// ---------------------------------------------------------------------------------------------
// Cards

// cardRow is what the cards are written from (the owner role reads any request).
func cardRow(ctx context.Context, q db.Q, hh, id int64) (Request, error) {
	return GetRequest(ctx, q, Member{HouseholdID: hh, ID: 0, Admin: true}, id)
}

// openCard: a pending request asks its approver (or the admins); an approved one tells whoever pays
// it to pay, with the UPI link.
func openCard(ctx context.Context, q db.Q, hh, id int64) error {
	r, err := cardRow(ctx, q, hh, id)
	if err != nil {
		return err
	}
	payload := map[string]any{"request_id": r.ID, "kind": r.Kind, "amount_paise": r.AmountPaise, "purpose": r.Purpose,
		"requester_member_id": r.RequesterID, "requester": r.Requester, "vpa": r.VPA}
	switch r.Status {
	case "pending":
		return open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: r.ApproverID, Kind: "money_request",
			DedupeKey: fmt.Sprintf("money_request:%d", r.ID), Payload: payload,
			Title: fmt.Sprintf("%s asks for %s · %s", r.Requester, Rupees(r.AmountPaise), r.Purpose)})
	case "approved":
		title := fmt.Sprintf("Pay %s %s · %s", r.Requester, Rupees(r.AmountPaise), r.Purpose)
		if r.Kind == "allowance" {
			title = fmt.Sprintf("%s's pocket money is due: %s", r.Requester, Rupees(r.AmountPaise))
		}
		return open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: r.ApproverID, Kind: "allowance_due",
			DedupeKey: fmt.Sprintf("allowance_due:%d", r.ID), Payload: payload, Title: title})
	}
	return nil
}

func open(ctx context.Context, q db.Q, it inbox.Item) error {
	_, err := inbox.Open(ctx, q, it)
	return err
}

// resolveCards clears the approver's and payer's cards for a request.
func resolveCards(ctx context.Context, q db.Q, id int64) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE kind IN ('money_request','allowance_due') AND dedupe_key IN ($1, $2) AND status = 'open'`,
		fmt.Sprintf("money_request:%d", id), fmt.Sprintf("allowance_due:%d", id))
	return err
}

// answerCard tells the requester what became of their request (not for pocket money approvals,
// which nobody asked for; they hear when it is paid).
func answerCard(ctx context.Context, q db.Q, hh, id int64) error {
	r, err := cardRow(ctx, q, hh, id)
	if err != nil {
		return err
	}
	who := r.DecidedBy
	if who == "" {
		who = r.Approver
	}
	var title string
	switch r.Status {
	case "approved":
		if r.Kind == "allowance" {
			return nil
		}
		title = fmt.Sprintf("%s approved %s · %s", who, Rupees(r.AmountPaise), r.Purpose)
	case "declined":
		title = fmt.Sprintf("%s said no to %s · %s", who, Rupees(r.AmountPaise), r.Purpose)
	case "paid":
		title = fmt.Sprintf("%s paid you %s · %s", who, Rupees(r.AmountPaise), r.Purpose)
		if r.Kind == "allowance" {
			title = fmt.Sprintf("%s paid your pocket money: %s", who, Rupees(r.AmountPaise))
		}
	default:
		return nil
	}
	rid := r.RequesterID
	return open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &rid, Kind: "money_request_answer",
		DedupeKey: fmt.Sprintf("money_request_answer:%d:%s", r.ID, r.Status), Title: title,
		Payload: map[string]any{"request_id": r.ID, "status": r.Status, "note": r.AnswerNote, "paid_how": r.PaidHow}})
}
