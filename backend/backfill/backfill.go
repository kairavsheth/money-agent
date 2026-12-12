// Package backfill reads every source of a household back to a date a member picks (migration 050).
//
// Start records the run and points each source at the date; the sources then do the reading in
// their usual way, so the usual rules hold (Gmail's two-pass triage keeps only money mail, phones
// redact before sending, everything dedupes on its source id):
//   - Gmail: each active mailbox lists mail from the date up to what it has already read, a page per
//     /tick, and its job keeps running while there is a backlog.
//   - Splitwise: the first sync reads the whole history already; the cursor moves back to the date
//     so the next sync re-checks everything changed since (expenses already seen are skipped).
//   - Phones: each phone sees the run (GET /backfill), reads its own SMS inbox back to the date,
//     sends the bank messages through POST /events and reports here. Android keeps no history of
//     notifications, so those can't be read back.
package backfill

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

var (
	ErrInvalid  = errors.New("invalid backfill")
	ErrNotFound = errors.New("backfill not found")
)

// Oldest is how far back a run may go. Banks rarely keep more in SMS, and Gmail triage of years of
// mail costs model calls; ten years is plenty.
const Oldest = 10 * 365 * 24 * time.Hour

var IST = time.FixedZone("IST", 5*3600+1800)

type Run struct {
	ID          int64     `json:"id"`
	Since       string    `json:"since"` // YYYY-MM-DD
	RequestedBy int64     `json:"requested_by"`
	CreatedAt   time.Time `json:"created_at"`
	// Processing: "external" (the backfill processor reads what the rules can't) or "model".
	Processing string     `json:"processing"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
}

// Start records a run for the household and points every source at the date. q must be the owner
// role.
//
// processing says who does the model work for what the rules can't read: "external" (the default:
// the backfill processor, package external) or "model".
func Start(ctx context.Context, q db.Q, household, member int64, since string, now time.Time, processing string) (Run, error) {
	if processing == "" {
		processing = "external"
	}
	if processing != "external" && processing != "model" {
		return Run{}, fmt.Errorf("%w: processing must be external or model", ErrInvalid)
	}
	day, err := time.ParseInLocation("2006-01-02", since, IST)
	if err != nil {
		return Run{}, fmt.Errorf("%w: since must be a date (YYYY-MM-DD)", ErrInvalid)
	}
	if !day.Before(now) {
		return Run{}, fmt.Errorf("%w: since must be in the past", ErrInvalid)
	}
	if day.Before(now.Add(-Oldest)) {
		return Run{}, fmt.Errorf("%w: at most ten years back", ErrInvalid)
	}
	r := Run{Since: since, RequestedBy: member, Processing: processing}
	if err := q.QueryRow(ctx, `INSERT INTO backfill_run (household_id, since, requested_by, created_at, processing) VALUES ($1, $2, $3, $4, $5)
		RETURNING id, created_at`, household, since, member, now, processing).Scan(&r.ID, &r.CreatedAt); err != nil {
		return r, err
	}

	// Gmail: read what isn't covered yet. A mailbox already read back past the date only records the
	// run. A look back already running to an older date keeps going.
	if _, err := q.Exec(ctx, `UPDATE gmail_connection SET
			backfill_before = CASE WHEN backfill_done THEN covered_from ELSE NULL END,
			backfill_after = $2, backfill_page = NULL, backfill_done = false, backfill_listed = 0, backfill_run_id = $3
		WHERE household_id = $1 AND status = 'active'
		  AND (covered_from IS NULL OR covered_from > $2)
		  AND (backfill_done OR backfill_after IS NULL OR backfill_after > $2)`, household, day, r.ID); err != nil {
		return r, err
	}
	if _, err := q.Exec(ctx, `UPDATE gmail_connection SET backfill_run_id = $2
		WHERE household_id = $1 AND status = 'active' AND backfill_run_id IS DISTINCT FROM $2`, household, r.ID); err != nil {
		return r, err
	}

	// Splitwise: move each member's cursor back to the date (never forward).
	if _, err := q.Exec(ctx, `UPDATE sync_cursor s SET cursor = $2, updated_at = now()
		FROM splitwise_connection c
		WHERE c.household_id = $1 AND s.source = 'splitwise' AND s.scope = 'member:' || c.member_id
		  AND s.cursor::timestamptz > $3`, household, day.UTC().Format(time.RFC3339Nano), day); err != nil {
		return r, err
	}
	if _, err := q.Exec(ctx, `UPDATE splitwise_connection SET backfill_run_id = $2, backfill_since = $3 WHERE household_id = $1`,
		household, r.ID, since); err != nil {
		return r, err
	}

	// Run the household's mailbox and Splitwise jobs at the next /tick.
	_, err = q.Exec(ctx, `UPDATE job SET next_run_at = now()
		WHERE household_id = $1 AND kind IN ('gmail_sync', 'splitwise_poll') AND next_run_at > now()`, household)
	return r, err
}

// DeviceReport is what a phone says about its part of a run.
type DeviceReport struct {
	Scanned  int        `json:"scanned"`
	Captured int        `json:"captured"`
	Oldest   *time.Time `json:"oldest,omitempty"`
	Note     string     `json:"note,omitempty"`
	Done     bool       `json:"done"`
}

// Report records a phone's progress on a run of its household.
func Report(ctx context.Context, q db.Q, household, device, run int64, d DeviceReport, now time.Time) error {
	if d.Scanned < 0 || d.Captured < 0 || len(d.Note) > 300 {
		return fmt.Errorf("%w: bad report", ErrInvalid)
	}
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM backfill_run WHERE id = $1 AND household_id = $2)`, run, household).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	var note *string
	if d.Note != "" {
		note = &d.Note
	}
	var finished *time.Time
	if d.Done {
		finished = &now
	}
	_, err := q.Exec(ctx, `INSERT INTO backfill_device (run_id, device_id, household_id, scanned, captured, oldest, note, started_at, finished_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (run_id, device_id) DO UPDATE SET scanned = EXCLUDED.scanned, captured = EXCLUDED.captured,
			oldest = EXCLUDED.oldest, note = EXCLUDED.note, finished_at = EXCLUDED.finished_at`,
		run, device, household, d.Scanned, d.Captured, d.Oldest, note, now, finished)
	return err
}

// Status is the latest run and how far each source has got.
type Status struct {
	Run       *Run            `json:"run"`
	Mailboxes []MailboxStatus `json:"mailboxes"`
	Splitwise []SplitStatus   `json:"splitwise"`
	Phones    []PhoneStatus   `json:"phones"`
	Done      bool            `json:"done"` // every source finished (phones that never reported don't count)
}

type MailboxStatus struct {
	ID          int64      `json:"id"`
	Address     string     `json:"address"`
	State       string     `json:"state"` // reading | done | expired | revoked
	Listed      int        `json:"listed"`
	Queued      int        `json:"queued"`
	CoveredFrom *time.Time `json:"covered_from,omitempty"`
	Note        string     `json:"note,omitempty"`
}

type SplitStatus struct {
	MemberID int64  `json:"member_id"`
	Member   string `json:"member"`
	State    string `json:"state"` // waiting | done | expired | pending | revoked
	Note     string `json:"note,omitempty"`
}

type PhoneStatus struct {
	DeviceID int64      `json:"device_id"`
	Label    string     `json:"label"`
	Member   string     `json:"member"`
	State    string     `json:"state"` // waiting | reading | done
	Scanned  int        `json:"scanned"`
	Captured int        `json:"captured"`
	Oldest   *time.Time `json:"oldest,omitempty"`
	Note     string     `json:"note,omitempty"`
}

// Latest reports the household's newest run (Run is nil when there has been none). q must be the
// owner role.
func Latest(ctx context.Context, q db.Q, household int64) (Status, error) {
	st := Status{Mailboxes: []MailboxStatus{}, Splitwise: []SplitStatus{}, Phones: []PhoneStatus{}}
	var r Run
	var since time.Time
	err := q.QueryRow(ctx, `SELECT id, since, requested_by, created_at, processing, released_at FROM backfill_run WHERE household_id = $1
		ORDER BY id DESC LIMIT 1`, household).Scan(&r.ID, &since, &r.RequestedBy, &r.CreatedAt, &r.Processing, &r.ReleasedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	r.Since = since.Format("2006-01-02")
	st.Run = &r
	sinceIST := time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, IST)
	done := true

	rows, err := q.Query(ctx, `SELECT id, address, status, backfill_done, backfill_listed, cardinality(queue), covered_from,
			backfill_run_id = $2
		FROM gmail_connection WHERE household_id = $1 AND status <> 'revoked' ORDER BY id`, household, r.ID)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var m MailboxStatus
		var finished, inRun bool
		var status string
		if err := rows.Scan(&m.ID, &m.Address, &status, &finished, &m.Listed, &m.Queued, &m.CoveredFrom, &inRun); err != nil {
			rows.Close()
			return st, err
		}
		switch {
		case status != "active":
			m.State, m.Note = status, "sign in to this mailbox again to read it"
		case !inRun:
			m.State, m.Note = "waiting", "linked after this backfill started; it reads its own look back"
		case finished && m.Queued == 0 && m.CoveredFrom != nil && !m.CoveredFrom.After(sinceIST):
			m.State = "done"
		default:
			m.State = "reading"
			done = false
		}
		st.Mailboxes = append(st.Mailboxes, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}

	rows, err = q.Query(ctx, `SELECT c.member_id, m.display_name, c.status, c.last_synced_at
		FROM splitwise_connection c JOIN member m ON m.id = c.member_id
		WHERE c.household_id = $1 AND c.status <> 'revoked' ORDER BY c.id`, household)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var s SplitStatus
		var status string
		var synced *time.Time
		if err := rows.Scan(&s.MemberID, &s.Member, &status, &synced); err != nil {
			rows.Close()
			return st, err
		}
		switch {
		case status != "active":
			s.State, s.Note = status, "link Splitwise again to read it"
		case synced != nil && !synced.Before(r.CreatedAt):
			s.State = "done"
		default:
			s.State = "waiting"
			done = false
		}
		st.Splitwise = append(st.Splitwise, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}

	rows, err = q.Query(ctx, `SELECT d.id, d.label, m.display_name, b.scanned, b.captured, b.oldest, b.note, b.finished_at, b.run_id IS NOT NULL
		FROM member_device d JOIN member m ON m.id = d.member_id
		LEFT JOIN backfill_device b ON b.device_id = d.id AND b.run_id = $2
		WHERE d.household_id = $1 AND d.revoked_at IS NULL ORDER BY d.id`, household, r.ID)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var p PhoneStatus
		var scanned, captured *int
		var note *string
		var finished *time.Time
		var started bool
		if err := rows.Scan(&p.DeviceID, &p.Label, &p.Member, &scanned, &captured, &p.Oldest, &note, &finished, &started); err != nil {
			return st, err
		}
		if scanned != nil {
			p.Scanned = *scanned
		}
		if captured != nil {
			p.Captured = *captured
		}
		if note != nil {
			p.Note = *note
		}
		switch {
		case finished != nil:
			p.State = "done"
		case started:
			p.State = "reading"
			done = false
		default:
			p.State = "waiting" // picks the run up at its next sync
		}
		st.Phones = append(st.Phones, p)
	}
	st.Done = done
	return st, rows.Err()
}
