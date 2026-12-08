// Package bills keeps household bill ownership (spec, Family features): each recurring bill
// (electricity, gas, broadband, society maintenance, rent, school fees) has a payer, an expected
// amount, a cadence and a due day. The tick nudges the payer three days before the due date
// (bill_due), raises bill_missed when the date passes with no matching debit from the payer's
// accounts, and bill_jump when the matched amount is more than 20% above the last one paid.
//
// CRUD runs as the member (row-level security: bills are household-wide; the creator, the payer and
// the admin may change one). The tick runs on the owner role.
package bills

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
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrInvalid   = errors.New("invalid bill")
	ErrNotFound  = errors.New("bill not found")
	ErrForbidden = errors.New("not allowed")
)

const (
	NudgeDays = 3  // bill_due this many days before the due date
	LookBack  = 20 // a payment up to this many days before the due date pays it
	GiveUp    = 15 // after this many days past due an unpaid cycle is left missed and the bill moves on
	JumpPct   = 20 // bill_jump when the amount is more than this percent above the last one
)

var kinds = map[string]bool{"electricity": true, "gas": true, "broadband": true, "maintenance": true, "rent": true, "school_fees": true,
	"water": true, "mobile": true, "other": true}

var cadenceMonths = map[string]int{"monthly": 1, "bimonthly": 2, "quarterly": 3, "yearly": 12}

// Bill is one recurring household bill.
type Bill struct {
	ID            int64    `json:"id"`
	Kind          string   `json:"kind"`
	Name          string   `json:"name"`
	PayerMemberID int64    `json:"payer_member_id"`
	ExpectedPaise *int64   `json:"expected_paise,omitempty"`
	Cadence       string   `json:"cadence"`
	DueDay        int      `json:"due_day"`
	MatchWords    []string `json:"match_words"`
	NextDueOn     string   `json:"next_due_on"`
	LastPaidPaise *int64   `json:"last_paid_paise,omitempty"`
	LastPaidOn    *string  `json:"last_paid_on,omitempty"`
	Active        bool     `json:"active"`
	CreatedBy     int64    `json:"created_by_member_id"`
	// Found from sources (H1): the biller that sends it, the latest bill it sent.
	BillerKey   *string `json:"biller_key,omitempty"`
	AccountRef  string  `json:"account_ref,omitempty"`
	Source      string  `json:"source"`
	BilledPaise *int64  `json:"billed_paise,omitempty"`
	BilledDueOn *string `json:"billed_due_on,omitempty"`
}

// Input creates or changes a bill. FirstDueOn (YYYY-MM-DD) sets the next due date; without it the
// next date on or after today with the due day is used.
type Input struct {
	Kind          *string  `json:"kind,omitempty"`
	Name          *string  `json:"name,omitempty"`
	PayerMemberID *int64   `json:"payer_member_id,omitempty"`
	ExpectedPaise *int64   `json:"expected_paise,omitempty"`
	Cadence       *string  `json:"cadence,omitempty"`
	DueDay        *int     `json:"due_day,omitempty"`
	MatchWords    []string `json:"match_words,omitempty"`
	FirstDueOn    *string  `json:"next_due_on,omitempty"`
	Active        *bool    `json:"active,omitempty"`
}

// dueIn is due day d of the month m months after t's month, clamped to the month's last day.
func dueIn(t time.Time, months, day int) time.Time {
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, months, 0)
	last := first.AddDate(0, 1, -1).Day()
	if day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}

// Next is the due date one cadence after due.
func Next(due time.Time, cadence string, day int) time.Time {
	return dueIn(due, cadenceMonths[cadence], day)
}

// FirstDue is the first date on or after today with the due day.
func FirstDue(today time.Time, day int) time.Time {
	d := dueIn(today, 0, day)
	if d.Before(today) {
		d = dueIn(today, 1, day)
	}
	return d
}

func day(t time.Time) time.Time {
	l := t.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

func cleanWords(ws []string) []string {
	out := []string{}
	for _, w := range ws {
		if w = strings.TrimSpace(w); w != "" && len(w) <= 60 {
			out = append(out, w)
		}
	}
	return out
}

func check(b *Bill) error {
	switch {
	case !kinds[b.Kind]:
		return fmt.Errorf("%w: kind must be electricity, gas, broadband, maintenance, rent, school_fees, water, mobile or other", ErrInvalid)
	case strings.TrimSpace(b.Name) == "" || len(b.Name) > 100:
		return fmt.Errorf("%w: name is required (at most 100 characters)", ErrInvalid)
	case cadenceMonths[b.Cadence] == 0:
		return fmt.Errorf("%w: cadence must be monthly, bimonthly, quarterly or yearly", ErrInvalid)
	case b.DueDay < 1 || b.DueDay > 31:
		return fmt.Errorf("%w: due_day must be 1 to 31", ErrInvalid)
	case b.ExpectedPaise != nil && *b.ExpectedPaise <= 0:
		return fmt.Errorf("%w: expected_paise must be positive", ErrInvalid)
	case len(b.MatchWords) > 10:
		return fmt.Errorf("%w: at most 10 match words", ErrInvalid)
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

const cols = `id, kind, name, payer_member_id, expected_paise, cadence, due_day, match_words, to_char(next_due_on, 'YYYY-MM-DD'),
	last_paid_paise, to_char(last_paid_on, 'YYYY-MM-DD'), active, created_by_member_id, biller_key, account_ref, source,
	billed_paise, to_char(billed_due_on, 'YYYY-MM-DD')`

func scan(r pgx.Row) (Bill, error) {
	var b Bill
	err := r.Scan(&b.ID, &b.Kind, &b.Name, &b.PayerMemberID, &b.ExpectedPaise, &b.Cadence, &b.DueDay, &b.MatchWords,
		&b.NextDueOn, &b.LastPaidPaise, &b.LastPaidOn, &b.Active, &b.CreatedBy, &b.BillerKey, &b.AccountRef, &b.Source,
		&b.BilledPaise, &b.BilledDueOn)
	return b, err
}

// List returns the household's bills (q: a member transaction).
func List(ctx context.Context, q db.Q) ([]Bill, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM household_bill ORDER BY active DESC, next_due_on, id`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Bill, error) { return scan(r) })
	if list == nil {
		list = []Bill{}
	}
	return list, err
}

// Get reads one bill.
func Get(ctx context.Context, q db.Q, id int64) (Bill, error) {
	b, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM household_bill WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

func checkMember(ctx context.Context, q db.Q, hh, m int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, m, hh).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, m)
	}
	return nil
}

// Create adds a bill (q: a member transaction). The payer defaults to the caller.
func Create(ctx context.Context, q db.Q, hh, me int64, in Input, now time.Time) (Bill, error) {
	b := Bill{PayerMemberID: me, Cadence: "monthly", Active: true}
	apply(&b, in)
	if b.Kind == "" {
		b.Kind = "other"
	}
	if err := check(&b); err != nil {
		return b, err
	}
	if err := checkMember(ctx, q, hh, b.PayerMemberID); err != nil {
		return b, err
	}
	next := FirstDue(day(now), b.DueDay)
	if in.FirstDueOn != nil {
		t, err := time.Parse("2006-01-02", *in.FirstDueOn)
		if err != nil {
			return b, fmt.Errorf("%w: next_due_on must be YYYY-MM-DD", ErrInvalid)
		}
		next = t
	}
	id, err := db.NextID(ctx, q, "household_bill")
	if err != nil {
		return b, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO household_bill (id, household_id, kind, name, payer_member_id, expected_paise, cadence,
		due_day, match_words, next_due_on, created_by_member_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, hh, b.Kind, strings.TrimSpace(b.Name), b.PayerMemberID, b.ExpectedPaise, b.Cadence, b.DueDay, cleanWords(b.MatchWords),
		next.Format("2006-01-02"), me); err != nil {
		return b, rlsErr(err)
	}
	return Get(ctx, q, id)
}

func apply(b *Bill, in Input) {
	if in.Kind != nil {
		b.Kind = *in.Kind
	}
	if in.Name != nil {
		b.Name = *in.Name
	}
	if in.PayerMemberID != nil {
		b.PayerMemberID = *in.PayerMemberID
	}
	if in.ExpectedPaise != nil {
		b.ExpectedPaise = in.ExpectedPaise
	}
	if in.Cadence != nil {
		b.Cadence = *in.Cadence
	}
	if in.DueDay != nil {
		b.DueDay = *in.DueDay
	}
	if in.MatchWords != nil {
		b.MatchWords = in.MatchWords
	}
	if in.Active != nil {
		b.Active = *in.Active
	}
}

// Update changes a bill (q: a member transaction; RLS lets the creator, the payer and the admin).
func Update(ctx context.Context, q db.Q, hh, id int64, in Input) (Bill, error) {
	b, err := Get(ctx, q, id)
	if err != nil {
		return b, err
	}
	apply(&b, in)
	if err := check(&b); err != nil {
		return b, err
	}
	if err := checkMember(ctx, q, hh, b.PayerMemberID); err != nil {
		return b, err
	}
	next := b.NextDueOn
	if in.FirstDueOn != nil {
		if _, err := time.Parse("2006-01-02", *in.FirstDueOn); err != nil {
			return b, fmt.Errorf("%w: next_due_on must be YYYY-MM-DD", ErrInvalid)
		}
		next = *in.FirstDueOn
	}
	tag, err := q.Exec(ctx, `UPDATE household_bill SET kind = $2, name = $3, payer_member_id = $4, expected_paise = $5, cadence = $6,
		due_day = $7, match_words = $8, next_due_on = $9, active = $10, updated_at = now() WHERE id = $1`,
		id, b.Kind, strings.TrimSpace(b.Name), b.PayerMemberID, b.ExpectedPaise, b.Cadence, b.DueDay, cleanWords(b.MatchWords), next, b.Active)
	if err != nil {
		return b, rlsErr(err)
	}
	if tag.RowsAffected() == 0 {
		return b, ErrForbidden
	}
	return Get(ctx, q, id)
}

// ---------------------------------------------------------------------------
// Tick

// Candidate is a debit that may have paid a bill.
type Candidate struct {
	EntryID int64
	Date    time.Time
	Paise   int64 // positive
	Text    string
}

// Pick chooses the debit that paid a bill: its words must name the bill (counterparty words, else
// its name), the amount may differ (bills change), and the closest amount wins by match.Pick's
// rules (a clear best, never one of two look-alikes). ref is the last amount paid, else the
// expected one, else 0 (unknown).
func Pick(b Bill, ref int64, cands []Candidate) (int, bool) {
	words := strings.Join(b.MatchWords, " ")
	if words == "" {
		words = b.Name
	}
	var scores []float64
	for _, c := range cands {
		text := match.TextScore(words, c.Text)
		if text < 0.5 {
			scores = append(scores, 0)
			continue
		}
		closeness := 0.5
		if ref > 0 {
			d := c.Paise - ref
			if d < 0 {
				d = -d
			}
			closeness = 1 - float64(d)/float64(ref)
			if closeness < 0 {
				closeness = 0
			}
		}
		scores = append(scores, 0.5+0.35*text+0.15*closeness)
	}
	return match.Pick(scores)
}

// candidates are the payer's debits (from accounts they own, manage or use) in [from, to], not yet
// paying another bill, not reversed.
func candidates(ctx context.Context, q db.Q, hh, payer int64, from, to time.Time) ([]Candidate, error) {
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, -p.amount_paise,
		e.narration || ' ' || COALESCE((SELECT string_agg(COALESCE(x.counterparty, '') || ' ' || COALESCE(x.note, ''), ' ')
			FROM txn_proposal x WHERE x.entry_id = e.id), '')
		FROM journal_entry e JOIN posting p ON p.entry_id = e.id
		JOIN account_registry r ON r.account_id = p.account_id
		WHERE e.household_id = $1 AND e.entry_date BETWEEN $3::date AND $4::date AND p.amount_paise < 0
		  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry v WHERE v.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM bill_cycle c WHERE c.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE e.id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		  AND (r.legal_owner_member_id = $2 OR EXISTS (SELECT 1 FROM account_access a WHERE a.registry_id = r.id
		       AND a.member_id = $2 AND a.role IN ('manager','user')))
		ORDER BY e.entry_date, e.id`, hh, payer, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Candidate, error) {
		var c Candidate
		err := r.Scan(&c.EntryID, &c.Date, &c.Paise, &c.Text)
		return c, err
	})
}

// Result counts what a tick did.
type Result struct {
	Due    int `json:"due"`
	Paid   int `json:"paid"`
	Missed int `json:"missed"`
	Jumps  int `json:"jumps"`
}

func resolve(ctx context.Context, q db.Q, hh int64, keys ...string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND dedupe_key = ANY($2) AND status = 'open'`, hh, keys)
	return err
}

// Run checks every active bill of the household (q: the owner role).
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	today := day(now)
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM household_bill WHERE household_id = $1 AND active ORDER BY id`, hh)
	if err != nil {
		return res, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Bill, error) { return scan(r) })
	if err != nil {
		return res, err
	}
	for _, b := range list {
		// A bill may be several cycles behind (the tick did not run): settle each in turn.
		for i := 0; i < 24; i++ {
			due, _ := time.Parse("2006-01-02", b.NextDueOn)
			if due.After(today.AddDate(0, 0, NudgeDays)) {
				break
			}
			moved, err := cycle(ctx, q, hh, &b, due, today, &res)
			if err != nil {
				return res, err
			}
			if !moved {
				break
			}
		}
	}
	return res, nil
}

// cycle handles the bill's current due date; moved is true when the bill moved on to the next one.
func cycle(ctx context.Context, q db.Q, hh int64, b *Bill, due, today time.Time, res *Result) (bool, error) {
	key := func(stage string) string { return fmt.Sprintf("bill_%s:%d:%s", stage, b.ID, due.Format("2006-01-02")) }
	payer := b.PayerMemberID
	ref := int64(0)
	if b.BilledPaise != nil && b.BilledDueOn != nil && *b.BilledDueOn == due.Format("2006-01-02") {
		// The biller's own notice for this due date says what it is.
		ref = *b.BilledPaise
	} else if b.LastPaidPaise != nil {
		ref = *b.LastPaidPaise
	} else if b.ExpectedPaise != nil {
		ref = *b.ExpectedPaise
	}
	end := today
	if late := due.AddDate(0, 0, GiveUp); end.After(late) {
		end = late
	}
	cands, err := candidates(ctx, q, hh, payer, due.AddDate(0, 0, -LookBack), end)
	if err != nil {
		return false, err
	}
	advance := func(status string, entry *int64, amount *int64) error {
		if _, err := q.Exec(ctx, `INSERT INTO bill_cycle (bill_id, due_on, household_id, status, entry_id, amount_paise)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`, b.ID, due.Format("2006-01-02"), hh, status, entry, amount); err != nil {
			return err
		}
		next := Next(due, b.Cadence, b.DueDay)
		b.NextDueOn = next.Format("2006-01-02")
		_, err := q.Exec(ctx, `UPDATE household_bill SET next_due_on = $2, updated_at = now() WHERE id = $1`, b.ID, b.NextDueOn)
		return err
	}
	if i, ok := Pick(*b, ref, cands); ok {
		c := cands[i]
		amt := c.Paise
		if err := advance("paid", &c.EntryID, &amt); err != nil {
			return false, err
		}
		if _, err := q.Exec(ctx, `UPDATE household_bill SET last_paid_paise = $2, last_paid_on = $3 WHERE id = $1`,
			b.ID, amt, c.Date); err != nil {
			return false, err
		}
		b.LastPaidPaise = &amt
		res.Paid++
		if err := resolve(ctx, q, hh, key("due"), key("missed")); err != nil {
			return false, err
		}
		// Dearer than last time (else than expected)?
		if ref > 0 && amt*100 > ref*(100+JumpPct) {
			if ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &payer, Kind: "bill_jump", DedupeKey: key("jump"),
				Title: fmt.Sprintf("%s was %s, up from %s", b.Name, splitwise.Rupees(amt), splitwise.Rupees(ref)),
				Payload: map[string]any{"bill_id": b.ID, "due_on": due.Format("2006-01-02"), "amount_paise": amt,
					"previous_paise": ref, "entry_id": c.EntryID}}); err != nil {
				return false, err
			} else if ok {
				res.Jumps++
			}
		}
		return true, nil
	}
	expected := ""
	if ref > 0 {
		expected = " (about " + splitwise.Rupees(ref) + ")"
	}
	payload := map[string]any{"bill_id": b.ID, "due_on": due.Format("2006-01-02"), "expected_paise": ref, "kind": b.Kind}
	switch {
	case today.After(due):
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &payer, Kind: "bill_missed", DedupeKey: key("missed"),
			Title: fmt.Sprintf("%s%s was due %s; no payment found", b.Name, expected, due.Format("Mon 2 Jan")), Payload: payload})
		if err != nil {
			return false, err
		}
		if ok {
			res.Missed++
		}
		if err := resolve(ctx, q, hh, key("due")); err != nil {
			return false, err
		}
		if today.After(due.AddDate(0, 0, GiveUp)) {
			// Left missed (its item stays open); the bill moves on.
			return true, advance("missed", nil, nil)
		}
		return false, nil
	case !today.Before(due.AddDate(0, 0, -NudgeDays)):
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &payer, Kind: "bill_due", DedupeKey: key("due"),
			Title: fmt.Sprintf("%s%s is due %s", b.Name, expected, due.Format("Mon 2 Jan")), Payload: payload})
		if err != nil {
			return false, err
		}
		if ok {
			res.Due++
		}
	}
	return false, nil
}
