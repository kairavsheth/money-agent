// Package external keeps a backfill's leftover model work for a Claude session to do outside the
// app (migration 220, Kairav 2026-12-12). The rules, seed templates and the phone's engine still
// read first; only what would have gone to a model is set aside here, for old items of a backfill
// run whose processing is 'external'. The answers are filed by the code that would have used the
// model's answer (parsers, gmail, system1), so the same checks, dedupe and logs apply.
package external

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Kinds of items.
const (
	KindSMS    = "sms_parse"
	KindTriage = "email_triage"
	KindS1     = "s1_decide"
	// KindPDF: a statement or contract note PDF whose text layer did not read; the answer is its
	// tables as Markdown, read by the same parsers as docling's output.
	KindPDF = "pdf_tables"
	// KindDoc: an emailed PDF that isn't a statement (an invoice, a broker's ledger, an exchange's
	// trade confirmation); the answer names its kind and reads it (package docread's schemas).
	KindDoc = "pdf_read"
)

// States.
const (
	StatePending  = "pending"
	StateAnswered = "answered"
	StateApplied  = "applied"
	StateReleased = "released"
	StateDropped  = "dropped"
)

var (
	// ErrPending: the item waits for an external answer; nothing was decided.
	ErrPending  = errors.New("external: waiting for the backfill processor")
	ErrInvalid  = errors.New("external: invalid")
	ErrNotFound = errors.New("external: item not found")
)

// Lane is the household's open external run: items dated before Cutoff go to it.
type Lane struct {
	RunID  int64
	Cutoff time.Time
}

// Takes reports whether an item dated at is set aside for the external processor.
func (l *Lane) Takes(at time.Time) bool {
	return l != nil && !at.IsZero() && at.Before(l.Cutoff)
}

// Open returns the household's newest backfill run if its processing is external and it hasn't
// been released; nil otherwise.
func Open(ctx context.Context, q db.Q, hh int64) (*Lane, error) {
	var l Lane
	var processing string
	var released *time.Time
	err := q.QueryRow(ctx, `SELECT id, created_at, processing, released_at FROM backfill_run WHERE household_id = $1
		ORDER BY id DESC LIMIT 1`, hh).Scan(&l.RunID, &l.Cutoff, &processing, &released)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if processing != "external" || released != nil {
		return nil, nil
	}
	return &l, nil
}

// Hash is a short digest of what an answer depends on.
func Hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

// Item is one thing to read.
type Item struct {
	ID          int64           `json:"id"`
	HouseholdID int64           `json:"-"`
	RunID       *int64          `json:"run_id,omitempty"`
	Kind        string          `json:"kind"`
	Subject     string          `json:"subject"`
	Input       json.RawMessage `json:"input"`
	InputHash   string          `json:"-"`
	State       string          `json:"state"`
	Answer      json.RawMessage `json:"answer,omitempty"`
	Error       string          `json:"error,omitempty"`
	Attempts    int             `json:"attempts"`
	CreatedAt   time.Time       `json:"created_at"`
}

// Enqueue sets an item aside (pending). An item already there keeps its answer unless the input
// it depends on changed (hash), when it is pending again with the new input.
func Enqueue(ctx context.Context, q db.Q, hh int64, l *Lane, kind, subject string, input any, hash string) error {
	b, err := json.Marshal(input)
	if err != nil {
		return err
	}
	var run *int64
	if l != nil {
		run = &l.RunID
	}
	_, err = q.Exec(ctx, `INSERT INTO external_item (household_id, run_id, kind, subject, input, input_hash)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6)
		ON CONFLICT (household_id, kind, subject) DO UPDATE SET input = EXCLUDED.input, input_hash = EXCLUDED.input_hash,
			run_id = COALESCE(EXCLUDED.run_id, external_item.run_id),
			state = CASE WHEN external_item.input_hash = EXCLUDED.input_hash AND external_item.state <> 'released'
			             THEN external_item.state ELSE 'pending' END,
			answer = CASE WHEN external_item.input_hash = EXCLUDED.input_hash THEN external_item.answer ELSE NULL END`,
		hh, run, kind, subject, string(b), hash)
	return err
}

const cols = `id, household_id, run_id, kind, subject, input, input_hash, state, answer, COALESCE(error, ''), attempts, created_at`

func scan(r pgx.Row) (Item, error) {
	var it Item
	var in, ans []byte
	err := r.Scan(&it.ID, &it.HouseholdID, &it.RunID, &it.Kind, &it.Subject, &in, &it.InputHash, &it.State, &ans, &it.Error,
		&it.Attempts, &it.CreatedAt)
	it.Input = in
	if ans != nil {
		it.Answer = ans
	}
	return it, err
}

// Get loads an item of the household, locked for update.
func Get(ctx context.Context, q db.Q, hh, id int64) (Item, error) {
	it, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM external_item WHERE household_id = $1 AND id = $2 FOR UPDATE`, hh, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return it, ErrNotFound
	}
	return it, err
}

// BySubject loads an item by kind and subject (nil when there is none).
func BySubject(ctx context.Context, q db.Q, hh int64, kind, subject string) (*Item, error) {
	it, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM external_item WHERE household_id = $1 AND kind = $2 AND subject = $3`,
		hh, kind, subject))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &it, nil
}

// Answered lists the answered items of a kind whose subjects are given, by subject.
func Answered(ctx context.Context, q db.Q, hh int64, kind string, subjects []string) (map[string]Item, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM external_item WHERE household_id = $1 AND kind = $2 AND state = 'answered'
		AND subject = ANY($3)`, hh, kind, subjects)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Item, error) { return scan(r) })
	out := map[string]Item{}
	for _, it := range list {
		out[it.Subject] = it
	}
	return out, err
}

// Pending lists up to limit pending items, oldest first; kind "" lists every kind.
func Pending(ctx context.Context, q db.Q, hh int64, kind string, limit int) ([]Item, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM external_item WHERE household_id = $1 AND state = 'pending'
		AND ($2 = '' OR kind = $2) ORDER BY id LIMIT $3`, hh, kind, limit)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Item, error) { return scan(r) })
	if list == nil {
		list = []Item{}
	}
	return list, err
}

// SetState moves an item on, keeping the answer given (nil keeps the stored one).
func SetState(ctx context.Context, q db.Q, id int64, state string, answer json.RawMessage, msg string, now time.Time) error {
	var ans *string
	if answer != nil {
		s := string(answer)
		ans = &s
	}
	_, err := q.Exec(ctx, `UPDATE external_item SET state = $2, answer = COALESCE($3::jsonb, answer), error = NULLIF($4, ''),
		attempts = attempts + CASE WHEN $3::jsonb IS NULL THEN 0 ELSE 1 END,
		answered_at = CASE WHEN $3::jsonb IS NULL THEN answered_at ELSE $5 END,
		applied_at = CASE WHEN $2 = 'applied' THEN $5 ELSE applied_at END
		WHERE id = $1`, id, state, ans, msg, now)
	return err
}

// Count is how many items of a kind are in a state.
type Count struct {
	Kind  string `json:"kind"`
	State string `json:"state"`
	N     int    `json:"n"`
}

// Counts reports the household's items by kind and state.
func Counts(ctx context.Context, q db.Q, hh int64) ([]Count, error) {
	rows, err := q.Query(ctx, `SELECT kind, state, count(*) FROM external_item WHERE household_id = $1 GROUP BY 1, 2 ORDER BY 1, 2`, hh)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Count, error) {
		var c Count
		err := r.Scan(&c.Kind, &c.State, &c.N)
		return c, err
	})
	if out == nil {
		out = []Count{}
	}
	return out, err
}
