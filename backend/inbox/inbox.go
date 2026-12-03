// Package inbox opens items a person has to look at. Items are never auto-fixed.
package inbox

import (
	"context"
	"encoding/json"

	"github.com/kairavsheth/money-agent/backend/db"
)

type Item struct {
	HouseholdID int64
	MemberID    *int64 // nil: the household admin
	Kind        string // missing_transaction, books_mismatch, registry_prompt, splitwise_mismatch, unsupported_currency, sync_error
	DedupeKey   string // same key, same item: re-running a check never duplicates it
	Title       string
	Payload     any
}

// Open creates the item unless one with the same dedupe key exists. It reports whether it was new.
func Open(ctx context.Context, q db.Q, it Item) (bool, error) {
	payload, err := json.Marshal(it.Payload)
	if err != nil {
		return false, err
	}
	if it.Payload == nil {
		payload = []byte("{}")
	}
	tag, err := q.Exec(ctx, `INSERT INTO inbox_item (household_id, member_id, kind, dedupe_key, title, payload)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (household_id, dedupe_key) DO NOTHING`,
		it.HouseholdID, it.MemberID, it.Kind, it.DedupeKey, it.Title, payload)
	return tag.RowsAffected() == 1, err
}
