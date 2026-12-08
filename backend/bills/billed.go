package bills

import (
	"context"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Shift: a biller's notice moves the bill's next due date when the date it names is this close to
// it (the same cycle, a few days earlier or later than the usual day).
const Shift = 25

// Billed records a biller's notice on a tracked bill (q: the owner role): the amount billed and the
// due date it names. The due date found replaces the usual one for that cycle, and a bill more than
// JumpPct dearer than the last one paid (else the expected amount) raises bill_jump now, before it
// is paid. Jumped reports whether a new bill_jump was opened.
func Billed(ctx context.Context, q db.Q, hh int64, b Bill, paise int64, dueOn *time.Time, rawEvent *int64) (bool, error) {
	var due *string
	next := b.NextDueOn
	if dueOn != nil {
		s := dueOn.Format("2006-01-02")
		due = &s
		cur, _ := time.Parse("2006-01-02", b.NextDueOn)
		var decided bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bill_cycle WHERE bill_id = $1 AND due_on = $2)`, b.ID, s).Scan(&decided); err != nil {
			return false, err
		}
		if d := dueOn.Sub(cur).Hours() / 24; !decided && d >= -Shift && d <= Shift {
			next = s
		} else if !decided && dueOn.After(cur) {
			// A later cycle than the tracked one (the earlier ones were missed or paid unseen): follow it.
			next = s
		}
	}
	var amt *int64
	if paise > 0 {
		amt = &paise
	}
	if _, err := q.Exec(ctx, `UPDATE household_bill SET billed_paise = COALESCE($2, billed_paise), billed_due_on = COALESCE($3::date, billed_due_on),
		billed_raw_event_id = COALESCE($4, billed_raw_event_id), next_due_on = $5, updated_at = now() WHERE id = $1`,
		b.ID, amt, due, rawEvent, next); err != nil {
		return false, err
	}
	if paise <= 0 || due == nil {
		return false, nil
	}
	ref := int64(0)
	if b.LastPaidPaise != nil {
		ref = *b.LastPaidPaise
	} else if b.ExpectedPaise != nil {
		ref = *b.ExpectedPaise
	}
	if ref <= 0 || paise*100 <= ref*(100+JumpPct) {
		return false, nil
	}
	payer := b.PayerMemberID
	return inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &payer, Kind: "bill_jump", DedupeKey: fmt.Sprintf("bill_jump:%d:%s", b.ID, *due),
		Title:   fmt.Sprintf("%s bill is %s, up from %s", b.Name, splitwise.Rupees(paise), splitwise.Rupees(ref)),
		Payload: map[string]any{"bill_id": b.ID, "due_on": *due, "amount_paise": paise, "previous_paise": ref, "billed": true}})
}

// SetFound ties a bill to its biller (q: the owner role).
func SetFound(ctx context.Context, q db.Q, id int64, biller, accountRef string) error {
	_, err := q.Exec(ctx, `UPDATE household_bill SET biller_key = $2, account_ref = $3, updated_at = now() WHERE id = $1`, id, biller, accountRef)
	return err
}

// ByBiller finds the household's bill from a biller (q: the owner role); ok false when none.
func ByBiller(ctx context.Context, q db.Q, hh int64, biller, accountRef string) (Bill, bool, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM household_bill WHERE household_id = $1 AND biller_key = $2
		AND (account_ref = $3 OR account_ref = '' OR $3 = '') ORDER BY account_ref = $3 DESC, active DESC, id LIMIT 1`, hh, biller, accountRef)
	if err != nil {
		return Bill{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Bill{}, false, rows.Err()
	}
	b, err := scan(rows)
	return b, err == nil, err
}

// Unlinked are the household's bills of a kind not tied to any biller yet (q: the owner role).
func Unlinked(ctx context.Context, q db.Q, hh int64, kind string) ([]Bill, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM household_bill WHERE household_id = $1 AND kind = $2 AND biller_key IS NULL AND active ORDER BY id`, hh, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bill
	for rows.Next() {
		b, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
