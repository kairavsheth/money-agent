package gmail

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/external"
)

// A backfill whose processing is external sets aside the old mail the triage rules can't decide
// (package external). The backfill processor answers keep or skip for each from the redacted
// sender and subject, exactly what the email_triage model would have seen; a keep brings the id
// back to the front of the mailbox's queue and the next sync fetches and stores it as usual.

// ExternalSubject names a message in external_item.
func ExternalSubject(connID int64, gmailID string) string {
	return fmt.Sprintf("gmail:%d:%s", connID, gmailID)
}

// TriageItemOut is what the backfill processor sees of a message.
type TriageItemOut struct {
	From    string    `json:"from"`
	Subject string    `json:"subject"`
	Date    time.Time `json:"date"`
	Mailbox string    `json:"mailbox"`
}

// TriageAnswer is the backfill processor's answer for one message.
type TriageAnswer struct {
	Keep bool   `json:"keep"`
	Kind string `json:"kind"` // alert | other
}

// TriageInstructions are the email_triage model's instructions, for the backfill processor.
func TriageInstructions() string { return triageSystem }

// CheckTriageAnswer parses and checks an answer.
func CheckTriageAnswer(raw json.RawMessage) (TriageAnswer, error) {
	var a TriageAnswer
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	if a.Kind == "" && !a.Keep {
		a.Kind = "other"
	}
	if a.Kind != "alert" && a.Kind != "other" {
		return a, fmt.Errorf("%w: kind must be alert or other", external.ErrInvalid)
	}
	return a, nil
}

// ApplyTriage records an answer for a message set aside: a skip is done (nothing is fetched, as
// for a skip by the model); a keep waits for the next sync of its mailbox, which is asked to run.
func ApplyTriage(ctx context.Context, q db.Q, it external.Item, a TriageAnswer, now time.Time) error {
	b, _ := json.Marshal(a)
	if !a.Keep {
		return external.SetState(ctx, q, it.ID, external.StateApplied, b, "", now)
	}
	if err := external.SetState(ctx, q, it.ID, external.StateAnswered, b, "", now); err != nil {
		return err
	}
	parts := strings.SplitN(it.Subject, ":", 3)
	if len(parts) == 3 {
		_, err := q.Exec(ctx, `UPDATE job SET next_run_at = $3 WHERE household_id = $1 AND kind = $2 AND scope = 'gmail:' || $4
			AND next_run_at > $3`, it.HouseholdID, "gmail_sync", now, parts[1])
		return err
	}
	return nil
}

// externalBack lists the mailbox's message ids the backfill processor answered or handed back that
// aren't queued yet.
func (s *Syncer) externalBack(ctx context.Context, c conn) ([]string, error) {
	rows, err := s.Sys.Query(ctx, `SELECT subject FROM external_item WHERE household_id = $1 AND kind = $2
		AND state IN ('answered','released') AND subject LIKE $3 ORDER BY id`, c.household, external.KindTriage,
		fmt.Sprintf("gmail:%d:%%", c.id))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	prefix := fmt.Sprintf("gmail:%d:", c.id)
	for rows.Next() {
		var sub string
		if err := rows.Scan(&sub); err != nil {
			return nil, err
		}
		id := strings.TrimPrefix(sub, prefix)
		if !slices.Contains(c.queue, id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// externalItems loads the external items for a batch's subjects (any state but pending: a pending
// one is still waiting, and is left out of the queue).
func (s *Syncer) externalItems(ctx context.Context, hh int64, subjects []string) (map[string]external.Item, error) {
	out := map[string]external.Item{}
	rows, err := s.Sys.Query(ctx, `SELECT id, subject, state, answer FROM external_item WHERE household_id = $1 AND kind = $2
		AND subject = ANY($3)`, hh, external.KindTriage, subjects)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it external.Item
		var ans []byte
		if err := rows.Scan(&it.ID, &it.Subject, &it.State, &ans); err != nil {
			return nil, err
		}
		it.Answer = ans
		out[it.Subject] = it
	}
	return out, rows.Err()
}
