package oblig

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// IST is the household's calendar: due dates and "today" are Indian dates.
var IST = time.FixedZone("IST", 5*3600+1800)

// lookback bounds how far back candidate entries are read.
const lookback = 180 * 24 * time.Hour

// row is an open (or escalated) obligation as the engine works on it.
type row struct {
	id           int64
	member       *int64
	kind         string
	title        string
	expected     *int64
	dueFrom      *time.Time
	dueBy        *time.Time
	counterparty string
	matcher      Matcher
	status       string
	created      time.Time
	sourceRaw    *int64
}

const rowCols = `id, member_id, kind, title, expected_paise, due_from, due_by, COALESCE(counterparty, ''), matcher, status,
	created_at, source_raw_event_id`

func scanRow(r pgx.Row) (row, error) {
	var o row
	var m []byte
	err := r.Scan(&o.id, &o.member, &o.kind, &o.title, &o.expected, &o.dueFrom, &o.dueBy, &o.counterparty, &m, &o.status,
		&o.created, &o.sourceRaw)
	o.matcher = ParseMatcher(m)
	return o, err
}

// loadOpen reads the household's open and escalated obligations of the given kinds, oldest first.
func loadOpen(ctx context.Context, q db.Q, hh int64, kinds ...string) ([]row, error) {
	rows, err := q.Query(ctx, `SELECT `+rowCols+` FROM obligation
		WHERE household_id = $1 AND status IN ('open','escalated') AND kind = ANY($2) ORDER BY created_at, id`, hh, kinds)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) { return scanRow(r) })
}

// window is the dates an entry is expected in.
func (o row) expect() Expect {
	x := Expect{Paise: o.expected}
	if o.dueFrom != nil {
		x.From = *o.dueFrom
	} else {
		c := o.created.In(IST)
		x.From = time.Date(c.Year(), c.Month(), c.Day(), 0, 0, 0, 0, time.UTC)
	}
	if o.dueBy != nil {
		x.By = *o.dueBy
	}
	if o.matcher.Recurrence != "" && o.dueBy != nil {
		x.From, x.By = o.dueBy.AddDate(0, 0, -2), o.dueBy.AddDate(0, 0, 2)
	}
	return x
}

// today is the Indian calendar date of now, at midnight UTC (how DATE columns scan).
func today(now time.Time) time.Time {
	l := now.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// recordMatch links an entry to an obligation; false when the entry already closed another one.
func recordMatch(ctx context.Context, q db.Q, oblID, entryID int64, score *float64, by string) (bool, error) {
	tag, err := q.Exec(ctx, `INSERT INTO obligation_match (obligation_id, entry_id, score, matched_by)
		VALUES ($1, $2, $3, $4) ON CONFLICT (entry_id) WHERE entry_id IS NOT NULL DO NOTHING`, oblID, entryID, score, by)
	return tag.RowsAffected() == 1, err
}

func closeOblig(ctx context.Context, q db.Q, id int64, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE obligation SET status = 'closed', closed_at = $2 WHERE id = $1 AND status IN ('open','escalated')`, id, now)
	return err
}

// settledKinds are the inbox kinds that remind about an obligation (payload.obligation_id): due soon,
// overdue, follow up. They mean nothing once it is settled.
var settledKinds = []string{KindCardBillDue, KindRefundOverdue, KindReimbursement, KindSubscriptionAlert}

// ClearSettled resolves the reminder and overdue cards of obligations no longer open: a refund that
// came back, a card bill paid in full or superseded by a newer statement, a reimbursement received, or
// one closed or cancelled by hand. Most often the settling credit arrives late, in an imported
// statement, after the card went up. A card bill's earlier nudges (5 days, 1 day) go too once a later
// stage of the same bill is up, so one bill shows one card. It returns how many it resolved.
func ClearSettled(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	tag, err := q.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = $3
		FROM obligation o
		WHERE i.household_id = $1 AND i.status = 'open' AND i.kind = ANY($2)
		  AND i.payload ? 'obligation_id' AND jsonb_typeof(i.payload->'obligation_id') = 'number'
		  AND o.household_id = $1 AND o.id = (i.payload->>'obligation_id')::bigint
		  AND o.status NOT IN ('open', 'escalated')`, hh, settledKinds, now)
	if err != nil {
		return 0, err
	}
	n := int(tag.RowsAffected())
	// Agent cards about an obligation (a refund being watched, "paying twice?", "still using it?")
	// come down with it too: prod 2026-12-16 had them open on cancelled subscriptions.
	tag, err = q.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = $2
		FROM obligation o
		WHERE i.household_id = $1 AND i.status = 'open' AND i.kind IN ('agent_question', 'agent_insight')
		  AND jsonb_typeof(i.payload->'flag'->'obligation_id') = 'number'
		  AND o.household_id = $1 AND o.id = (i.payload->'flag'->>'obligation_id')::bigint
		  AND o.status NOT IN ('open', 'escalated')`, hh, now)
	if err != nil {
		return n, err
	}
	n += int(tag.RowsAffected())
	tag, err = q.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = $3
		WHERE i.household_id = $1 AND i.status = 'open' AND i.kind = $2
		  AND i.payload->>'stage' IN ('5d', '1d')
		  AND EXISTS (SELECT 1 FROM inbox_item l WHERE l.household_id = $1 AND l.kind = $2 AND l.id <> i.id
		    AND l.payload->'obligation_id' = i.payload->'obligation_id'
		    AND CASE i.payload->>'stage' WHEN '5d' THEN l.payload->>'stage' IN ('1d', 'overdue')
		                                 ELSE l.payload->>'stage' = 'overdue' END)`, hh, KindCardBillDue, now)
	if err != nil {
		return n, err
	}
	return n + int(tag.RowsAffected()), nil
}

// note adds a dated event to the obligation's escalation log.
func note(ctx context.Context, q db.Q, id int64, key string, v any) error {
	b, err := json.Marshal(map[string]any{key: v})
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE obligation SET escalation = escalation || $2::jsonb WHERE id = $1`, id, b)
	return err
}

// escalate marks an obligation escalated (once).
func escalate(ctx context.Context, q db.Q, id int64) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE obligation SET status = 'escalated' WHERE id = $1 AND status = 'open'`, id)
	return tag.RowsAffected() == 1, err
}

// nextPeriod rolls a recurring date one period on.
func nextPeriod(d time.Time, recurrence string) time.Time {
	if recurrence == "yearly" {
		return d.AddDate(1, 0, 0)
	}
	return d.AddDate(0, 1, 0)
}

// managerOf is who gets an account's bills: its first manager, else its legal owner.
func managerOf(ctx context.Context, q db.Q, regID int64) (int64, error) {
	var m int64
	err := q.QueryRow(ctx, `SELECT COALESCE((SELECT member_id FROM account_access WHERE registry_id = r.id AND role = 'manager'
		ORDER BY member_id LIMIT 1), r.legal_owner_member_id) FROM account_registry r WHERE r.id = $1`, regID).Scan(&m)
	return m, err
}

var errNoRows = pgx.ErrNoRows

func isNoRows(err error) bool { return errors.Is(err, errNoRows) }
