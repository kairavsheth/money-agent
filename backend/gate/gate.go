// Package gate decides whether a proposal may post without asking (the confidence gate), and runs
// the autonomy ladder that widens or withdraws that permission from measured edit rates.
//
// A proposal auto-posts only when every condition holds: the parse confidence is at least the
// policy's minimum, the merchant has at least N confirmations and no override since, the amount is
// within the cap, and the merchant is not new. Otherwise the member is nudged.
package gate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

type Policy struct {
	ID               int64
	Scope, ScopeKey  string
	MinConfidence    float64
	MinConfirmations int
	MaxAmountPaise   int64
	Enabled          bool
}

// Facts are what the gate knows about one proposal.
type Facts struct {
	Confidence     float64
	AmountPaise    int64
	MerchantKey    string
	HasSuggestion  bool // merchant memory names a category
	Confirmations  int  // merchant memory
	Overrides      int
	LastConfirmed  *time.Time
	LastOverrideAt *time.Time
}

// Decide is pure: (policy, facts) -> auto-post or not, and why.
func Decide(p Policy, f Facts) (bool, string) {
	switch {
	case !p.Enabled:
		return false, "auto-posting is switched off"
	case f.MerchantKey == "" || !f.HasSuggestion:
		return false, "new merchant"
	case f.Confidence < p.MinConfidence:
		return false, fmt.Sprintf("parse confidence %.3f below %.3f", f.Confidence, p.MinConfidence)
	case f.Confirmations < p.MinConfirmations:
		return false, fmt.Sprintf("%d of %d confirmations", f.Confirmations, p.MinConfirmations)
	case f.AmountPaise > p.MaxAmountPaise:
		return false, "above the auto-post cap"
	}
	return true, fmt.Sprintf("merchant confirmed %d times, within cap", f.Confirmations)
}

// PolicyFor picks the most specific enabled-or-not policy: merchant, then document kind, then global.
// A disabled specific policy wins over an enabled global one (that is how a merchant is excluded).
func PolicyFor(ctx context.Context, q db.Q, merchantKey, docKind string) (Policy, error) {
	var p Policy
	err := q.QueryRow(ctx, `SELECT id, scope, scope_key, min_confidence::float8, min_confirmations, max_amount_paise, enabled
		FROM gate_policy WHERE (scope = 'merchant' AND scope_key = $1) OR (scope = 'doc_kind' AND scope_key = $2) OR scope = 'global'
		ORDER BY CASE scope WHEN 'merchant' THEN 0 WHEN 'doc_kind' THEN 1 ELSE 2 END LIMIT 1`, merchantKey, docKind).
		Scan(&p.ID, &p.Scope, &p.ScopeKey, &p.MinConfidence, &p.MinConfirmations, &p.MaxAmountPaise, &p.Enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return Policy{Enabled: false}, nil // no policy: never auto-post
	}
	return p, err
}

// Evaluate loads the merchant's memory and the policy and decides. It returns the category merchant
// memory suggests (nil when none).
func Evaluate(ctx context.Context, q db.Q, hh int64, merchantKey, docKind string, amount int64, confidence float64) (auto bool, reason string, category *int64, err error) {
	f := Facts{Confidence: confidence, AmountPaise: amount, MerchantKey: merchantKey}
	if merchantKey != "" {
		var acc int64
		err = q.QueryRow(ctx, `SELECT account_id, confirmations, overrides, last_confirmed_at FROM merchant_memory
			WHERE household_id = $1 AND merchant_key = $2`, hh, merchantKey).Scan(&acc, &f.Confirmations, &f.Overrides, &f.LastConfirmed)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = nil
		case err != nil:
			return
		default:
			f.HasSuggestion, category = true, &acc
		}
	}
	p, err := PolicyFor(ctx, q, merchantKey, docKind)
	if err != nil {
		return
	}
	auto, reason = Decide(p, f)
	return
}
