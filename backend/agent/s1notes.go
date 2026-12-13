package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/router"
)

// note_payee (System 1 stage D): the agent teaches the payment cards something it learned about a
// payee, as a "note" edge in the association graph. System 1 reads it with the payee's history,
// and its category becomes one of the answers it can pick. Listed under the agent's actions and
// undoable there (the edge is taken back out).
var notePayeeTool = router.Tool{Name: "note_payee", Description: "Teach the payment cards how a payee is usually " +
	"filed, when you are sure of it from what the member said or from a clear pattern (\"BigBasket is always groceries " +
	"for the household\"). Name a payment to that payee by its entry id. It only changes what the cards suggest, never " +
	"files anything, and can be undone.",
	Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["entry_id", "category", "why"], "properties": {
  "entry_id": {"type": "integer", "description": "a payment to the payee, from find_transactions"},
  "category": {"type": "string", "description": "the category account name, as find_transactions shows it"},
  "for": {"type": "string", "enum": ["me", "family"], "description": "who it is usually for, if clear"},
  "why": {"type": "string", "minLength": 1, "maxLength": 200}}}`)}

// noteEdge is one edge a note added, kept on the action so Undo takes back exactly that.
type noteEdge struct {
	Merchant string    `json:"merchant"`
	DstType  string    `json:"dst_type"`
	DstID    string    `json:"dst_id"`
	At       time.Time `json:"at"`
}

func (s *session) notePayee(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		EntryID  int64  `json:"entry_id"`
		Category string `json:"category"`
		For      string `json:"for"`
		Why      string `json:"why"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		var merchant, name string
		err := tx.QueryRow(ctx, `SELECT merchant_key, COALESCE(clean_name(counterparty), merchant_key) FROM txn_proposal
			WHERE household_id = $1 AND entry_id = $2 AND merchant_key IS NOT NULL AND merchant_key <> ''
			ORDER BY id DESC LIMIT 1`, s.hh, in.EntryID).Scan(&merchant, &name)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no payee known for entry %d", ErrInvalid, in.EntryID)
		}
		if err != nil {
			return err
		}
		var catID int64
		err = tx.QueryRow(ctx, `SELECT id FROM account WHERE household_id = $1 AND name = $2 AND closed_on IS NULL`, s.hh, in.Category).Scan(&catID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !categorize.Pickable(in.Category) {
			return fmt.Errorf("%w: %q is not a category that can be picked", ErrInvalid, in.Category)
		}
		if err != nil {
			return err
		}
		at := s.now
		edges := []noteEdge{{merchant, "category", strconv.FormatInt(catID, 10), at}}
		switch in.For {
		case "me":
			edges = append(edges, noteEdge{merchant, "for", fmt.Sprintf("member:%d", s.member), at})
		case "family":
			edges = append(edges, noteEdge{merchant, "for", "family", at})
		}
		for _, e := range edges {
			if _, err := tx.Exec(ctx, `SELECT assoc_add($1, 'merchant', $2, 'note', $3, $4, 1, $5)`, s.hh, e.Merchant, e.DstType, e.DstID, e.At); err != nil {
				return err
			}
		}
		summary := fmt.Sprintf("Taught the cards: %s is usually %s", name, categorize.Label(in.Category))
		if in.For == "family" {
			summary += " for the household"
		}
		aid, err := s.logAction(ctx, tx, "note_payee", in, summary, map[string]any{"unnote": edges})
		out = map[string]any{"done": "noted", "action_id": aid}
		return err
	})
	return out, err
}

// unnote takes a note's edges back out of the graph.
func unnote(ctx context.Context, tx pgx.Tx, hh int64, edges []noteEdge) error {
	for _, e := range edges {
		if _, err := tx.Exec(ctx, `SELECT assoc_add($1, 'merchant', $2, 'note', $3, $4, -1, $5)`, hh, e.Merchant, e.DstType, e.DstID, e.At); err != nil {
			return err
		}
	}
	return nil
}
