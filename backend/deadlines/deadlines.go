// Package deadlines is the family deadline calendar (spec, Family features): insurance renewals and
// premiums, FD maturities, SIP dates, property tax, vehicle insurance and PUC, each with a
// responsible member. The tick reminds that member 30, 7 and 1 days before (one inbox item per
// event, occurrence and stage; a later stage resolves the earlier one) and rolls a recurring event
// forward once its date has passed.
//
// CRUD runs as the member (household-wide; the creator, the responsible member and the admin may
// change one). The tick runs on the owner role.
package deadlines

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrInvalid   = errors.New("invalid deadline")
	ErrNotFound  = errors.New("deadline not found")
	ErrForbidden = errors.New("not allowed")
)

// Stages are the days before the due date a reminder goes out.
var Stages = []int{30, 7, 1}

var kinds = map[string]bool{"insurance_renewal": true, "insurance_premium": true, "fd_maturity": true, "sip": true,
	"property_tax": true, "vehicle_insurance": true, "puc": true, "fee": true, "other": true}

var recurrenceMonths = map[string]int{"none": 0, "monthly": 1, "quarterly": 3, "half_yearly": 6, "yearly": 12}

// Deadline is one calendar event.
type Deadline struct {
	ID                  int64  `json:"id"`
	Kind                string `json:"kind"`
	Title               string `json:"title"`
	ResponsibleMemberID int64  `json:"responsible_member_id"`
	DueOn               string `json:"due_on"`
	Recurrence          string `json:"recurrence"`
	AmountPaise         *int64 `json:"amount_paise,omitempty"`
	Notes               string `json:"notes"`
	Status              string `json:"status"`
	CreatedBy           int64  `json:"created_by_member_id"`
	Source              string `json:"source"` // manual | found (H1: read from an email or SMS)
}

// Input creates or changes a deadline.
type Input struct {
	Kind                *string `json:"kind,omitempty"`
	Title               *string `json:"title,omitempty"`
	ResponsibleMemberID *int64  `json:"responsible_member_id,omitempty"`
	DueOn               *string `json:"due_on,omitempty"`
	Recurrence          *string `json:"recurrence,omitempty"`
	AmountPaise         *int64  `json:"amount_paise,omitempty"`
	Notes               *string `json:"notes,omitempty"`
	Status              *string `json:"status,omitempty"` // active | done | cancelled
}

func apply(d *Deadline, in Input) {
	if in.Kind != nil {
		d.Kind = *in.Kind
	}
	if in.Title != nil {
		d.Title = strings.TrimSpace(*in.Title)
	}
	if in.ResponsibleMemberID != nil {
		d.ResponsibleMemberID = *in.ResponsibleMemberID
	}
	if in.DueOn != nil {
		d.DueOn = *in.DueOn
	}
	if in.Recurrence != nil {
		d.Recurrence = *in.Recurrence
	}
	if in.AmountPaise != nil {
		d.AmountPaise = in.AmountPaise
	}
	if in.Notes != nil {
		d.Notes = *in.Notes
	}
	if in.Status != nil {
		d.Status = *in.Status
	}
}

func check(ctx context.Context, q db.Q, hh int64, d Deadline) error {
	if !kinds[d.Kind] {
		return fmt.Errorf("%w: kind must be insurance_renewal, insurance_premium, fd_maturity, sip, property_tax, vehicle_insurance, puc, fee or other", ErrInvalid)
	}
	if d.Title == "" || len(d.Title) > 120 {
		return fmt.Errorf("%w: title is required (at most 120 characters)", ErrInvalid)
	}
	if _, ok := recurrenceMonths[d.Recurrence]; !ok {
		return fmt.Errorf("%w: recurrence must be none, monthly, quarterly, half_yearly or yearly", ErrInvalid)
	}
	if _, err := time.Parse("2006-01-02", d.DueOn); err != nil {
		return fmt.Errorf("%w: due_on must be YYYY-MM-DD", ErrInvalid)
	}
	if d.AmountPaise != nil && *d.AmountPaise < 0 {
		return fmt.Errorf("%w: amount_paise can't be negative", ErrInvalid)
	}
	if len(d.Notes) > 1000 {
		return fmt.Errorf("%w: notes are at most 1000 characters", ErrInvalid)
	}
	if d.Status != "active" && d.Status != "done" && d.Status != "cancelled" {
		return fmt.Errorf("%w: status must be active, done or cancelled", ErrInvalid)
	}
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, d.ResponsibleMemberID, hh).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, d.ResponsibleMemberID)
	}
	return nil
}

func rlsErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42501" {
		return ErrForbidden
	}
	return err
}

const cols = `id, kind, title, responsible_member_id, to_char(due_on, 'YYYY-MM-DD'), recurrence, amount_paise, notes, status, created_by_member_id, source`

func scan(r pgx.Row) (Deadline, error) {
	var d Deadline
	err := r.Scan(&d.ID, &d.Kind, &d.Title, &d.ResponsibleMemberID, &d.DueOn, &d.Recurrence, &d.AmountPaise, &d.Notes, &d.Status, &d.CreatedBy, &d.Source)
	return d, err
}

// List returns the household's deadlines, soonest first (q: a member transaction).
func List(ctx context.Context, q db.Q) ([]Deadline, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM family_deadline ORDER BY status = 'active' DESC, due_on, id`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Deadline, error) { return scan(r) })
	if list == nil {
		list = []Deadline{}
	}
	return list, err
}

func Get(ctx context.Context, q db.Q, id int64) (Deadline, error) {
	d, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM family_deadline WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// Create adds a deadline. The responsible member defaults to the caller.
func Create(ctx context.Context, q db.Q, hh, me int64, in Input) (Deadline, error) {
	d := Deadline{ResponsibleMemberID: me, Recurrence: "none", Status: "active", Kind: "other"}
	apply(&d, in)
	if err := check(ctx, q, hh, d); err != nil {
		return d, err
	}
	id, err := db.NextID(ctx, q, "family_deadline")
	if err != nil {
		return d, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO family_deadline (id, household_id, kind, title, responsible_member_id, due_on, recurrence,
		amount_paise, notes, status, created_by_member_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, hh, d.Kind, d.Title, d.ResponsibleMemberID, d.DueOn, d.Recurrence, d.AmountPaise, d.Notes, d.Status, me); err != nil {
		return d, rlsErr(err)
	}
	return Get(ctx, q, id)
}

// Update changes a deadline (RLS: the creator, the responsible member or the admin).
func Update(ctx context.Context, q db.Q, hh, id int64, in Input) (Deadline, error) {
	d, err := Get(ctx, q, id)
	if err != nil {
		return d, err
	}
	apply(&d, in)
	if err := check(ctx, q, hh, d); err != nil {
		return d, err
	}
	tag, err := q.Exec(ctx, `UPDATE family_deadline SET kind = $2, title = $3, responsible_member_id = $4, due_on = $5, recurrence = $6,
		amount_paise = $7, notes = $8, status = $9, updated_at = now() WHERE id = $1`,
		id, d.Kind, d.Title, d.ResponsibleMemberID, d.DueOn, d.Recurrence, d.AmountPaise, d.Notes, d.Status)
	if err != nil {
		return d, rlsErr(err)
	}
	if tag.RowsAffected() == 0 {
		return d, ErrForbidden
	}
	return Get(ctx, q, id)
}

// Next is the occurrence after due for a recurrence (the day clamped to short months).
func Next(due time.Time, recurrence string, day int) time.Time {
	n := recurrenceMonths[recurrence]
	first := time.Date(due.Year(), due.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, n, 0)
	if last := first.AddDate(0, 1, -1).Day(); day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}

// Stage is the reminder due today for an occurrence daysLeft away: the tightest stage that has been
// reached, 0 when none (more than 30 days away, or past).
func Stage(daysLeft int) int {
	if daysLeft < 0 {
		return 0
	}
	stage := 0
	for _, s := range Stages {
		if daysLeft <= s {
			stage = s
		}
	}
	return stage
}

// Result counts what a tick did.
type Result struct {
	Reminders int `json:"reminders"`
	Rolled    int `json:"rolled"`
	Done      int `json:"done"`
}

func key(id int64, due string, stage int) string {
	return fmt.Sprintf("deadline:%d:%s:%d", id, due, stage)
}

// Run sends the reminders due today and rolls passed events forward (q: the owner role).
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	l := now.In(IST)
	today := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM family_deadline WHERE household_id = $1 AND status = 'active' ORDER BY id`, hh)
	if err != nil {
		return res, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Deadline, error) { return scan(r) })
	if err != nil {
		return res, err
	}
	for _, d := range list {
		due, _ := time.Parse("2006-01-02", d.DueOn)
		if due.Before(today) {
			// Passed: close this occurrence's reminders, then roll forward (or finish).
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
				WHERE household_id = $1 AND kind = 'deadline_due' AND status = 'open' AND dedupe_key LIKE $2`,
				hh, fmt.Sprintf("deadline:%d:%s:%%", d.ID, d.DueOn)); err != nil {
				return res, err
			}
			if d.Recurrence == "none" {
				if _, err := q.Exec(ctx, `UPDATE family_deadline SET status = 'done', updated_at = now() WHERE id = $1`, d.ID); err != nil {
					return res, err
				}
				res.Done++
				continue
			}
			day := due.Day()
			for due.Before(today) {
				due = Next(due, d.Recurrence, day)
			}
			d.DueOn = due.Format("2006-01-02")
			if _, err := q.Exec(ctx, `UPDATE family_deadline SET due_on = $2, updated_at = now() WHERE id = $1`, d.ID, d.DueOn); err != nil {
				return res, err
			}
			res.Rolled++
		}
		left := int(due.Sub(today).Hours() / 24)
		stage := Stage(left)
		if stage == 0 {
			continue
		}
		when := "today"
		switch {
		case left == 1:
			when = "tomorrow"
		case left > 1:
			when = fmt.Sprintf("in %d days", left)
		}
		title := fmt.Sprintf("%s is due %s (%s)", d.Title, when, due.Format("Mon 2 Jan"))
		if d.AmountPaise != nil && *d.AmountPaise > 0 {
			title += " — " + splitwise.Rupees(*d.AmountPaise)
		}
		m := d.ResponsibleMemberID
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "deadline_due", DedupeKey: key(d.ID, d.DueOn, stage),
			Title: title, Payload: map[string]any{"deadline_id": d.ID, "kind": d.Kind, "due_on": d.DueOn, "stage": stage,
				"amount_paise": d.AmountPaise, "notes": d.Notes}})
		if err != nil {
			return res, err
		}
		if ok {
			res.Reminders++
			// The earlier, wider stages of this occurrence are superseded.
			for _, s := range Stages {
				if s > stage {
					if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
						WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, key(d.ID, d.DueOn, s)); err != nil {
						return res, err
					}
				}
			}
		}
	}
	return res, nil
}
