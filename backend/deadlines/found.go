package deadlines

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// ByFoundKey is the deadline accepted earlier from a notice with this key (q: the owner role).
func ByFoundKey(ctx context.Context, q db.Q, hh int64, key string) (Deadline, bool, error) {
	d, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM family_deadline WHERE household_id = $1 AND found_key = $2`, hh, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

// Found records a new notice on a tracked deadline (q: the owner role): the date it names becomes
// the next occurrence (a renewal moved, a premium for the next year) and the amount is kept when
// given. A cancelled deadline stays cancelled; a done one that comes round again is active again.
func Found(ctx context.Context, q db.Q, d Deadline, due time.Time, amount *int64, rawEvent *int64) (bool, error) {
	s := due.Format("2006-01-02")
	if d.Status == "cancelled" || (s == d.DueOn && amount == nil) {
		return false, nil
	}
	if d.Status == "active" && s < d.DueOn && d.Recurrence != "none" {
		// An older notice than the occurrence tracked (a backfill): nothing new.
		return false, nil
	}
	tag, err := q.Exec(ctx, `UPDATE family_deadline SET due_on = $2, amount_paise = COALESCE($3, amount_paise), status = 'active',
		source_raw_event_id = COALESCE($4, source_raw_event_id), updated_at = now() WHERE id = $1`, d.ID, s, amount, rawEvent)
	return err == nil && tag.RowsAffected() > 0, err
}

// SetFound ties a deadline to the notices that name it (q: the owner role).
func SetFound(ctx context.Context, q db.Q, id int64, key string, rawEvent *int64) error {
	_, err := q.Exec(ctx, `UPDATE family_deadline SET found_key = $2, source = 'found', source_raw_event_id = $3, updated_at = now()
		WHERE id = $1`, id, key, rawEvent)
	return err
}
