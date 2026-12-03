// Package rules is the tooling around the tax rule store (AGENTS.md, "Tax rule system"): storing
// official source text, citing it on a draft rule version, running the golden tests, and activating
// a draft once the owner approves it. Approval only ever happens through activate_rule_version();
// nothing here writes an approved row directly.
package rules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/tax"
)

var ErrInvalid = errors.New("invalid rule change")

// AddSource stores the official text a rule is read from.
func AddSource(ctx context.Context, q db.Q, kind, title, url, rawText string) (int64, error) {
	if strings.TrimSpace(rawText) == "" {
		return 0, fmt.Errorf("%w: a source needs its text", ErrInvalid)
	}
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO rule_source (kind, title, url, raw_text, doc_sha256)
		VALUES ($1, $2, NULLIF($3, ''), $4, encode(sha256(convert_to($4, 'UTF8')), 'hex')) RETURNING id`,
		kind, title, url, rawText).Scan(&id)
	return id, err
}

// Cite attaches a source to a draft: the section it comes from and the exact passage the value was
// read from. A quote that is not a literal substring of the stored text is refused.
func Cite(ctx context.Context, q db.Q, versionID, sourceID int64, ref, quote string) error {
	var raw *string
	if err := q.QueryRow(ctx, `SELECT raw_text FROM rule_source WHERE id = $1`, sourceID).Scan(&raw); err != nil {
		return fmt.Errorf("source %d: %w", sourceID, err)
	}
	if raw == nil || strings.TrimSpace(quote) == "" || !strings.Contains(*raw, quote) {
		return fmt.Errorf("%w: the quote is not a literal passage of source %d", ErrInvalid, sourceID)
	}
	tag, err := q.Exec(ctx, `UPDATE rule_version SET source_id = $2, source_ref = $3, source_quote = $4
		WHERE id = $1 AND status = 'draft'`, versionID, sourceID, ref, quote)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: rule version %d is not a draft", ErrInvalid, versionID)
	}
	return nil
}

// Activate approves a draft through activate_rule_version(), which supersedes what it overlaps.
func Activate(ctx context.Context, q db.Q, versionID int64, approver string) error {
	if strings.TrimSpace(approver) == "" {
		return fmt.Errorf("%w: an approver is required", ErrInvalid)
	}
	_, err := q.Exec(ctx, `SELECT activate_rule_version($1, $2)`, versionID, approver)
	return err
}

// Draft is one rule version awaiting approval.
type Draft struct {
	ID        int64           `json:"id"`
	Key       string          `json:"rule_key"`
	Value     json.RawMessage `json:"value"`
	Effective string          `json:"effective"`
	Cited     bool            `json:"cited"`
}

// Drafts lists the draft rule versions.
func Drafts(ctx context.Context, q db.Q) ([]Draft, error) {
	rows, err := q.Query(ctx, `SELECT id, rule_key, value, effective::text, source_quote IS NOT NULL
		FROM rule_version WHERE status = 'draft' ORDER BY rule_key, lower(effective), id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Draft, error) {
		var d Draft
		err := r.Scan(&d.ID, &d.Key, &d.Value, &d.Effective, &d.Cited)
		return d, err
	})
}

// GoldenResult is one rule_test outcome.
type GoldenResult struct {
	ID       int64          `json:"id"`
	Name     string         `json:"name"`
	Passed   bool           `json:"passed"`
	Got      map[string]any `json:"got,omitempty"`
	Expected map[string]any `json:"expected"`
	Error    string         `json:"error,omitempty"`
}

// RunGolden runs every active rule_test against a rule set: the approved rules (tax.DBRules), or a
// proposed set for an impact preview.
func RunGolden(ctx context.Context, q db.Q, set tax.Rules) ([]GoldenResult, error) {
	rows, err := q.Query(ctx, `SELECT id, engine_fn, name, as_of, input, expected FROM rule_test WHERE active ORDER BY id`)
	if err != nil {
		return nil, err
	}
	type row struct {
		id              int64
		fn, name        string
		asOf            time.Time
		input, expected []byte
	}
	tests, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.id, &x.fn, &x.name, &x.asOf, &x.input, &x.expected)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	var out []GoldenResult
	for _, t := range tests {
		g := GoldenResult{ID: t.id, Name: t.name}
		if err := json.Unmarshal(t.expected, &g.Expected); err != nil {
			return nil, fmt.Errorf("rule_test %d: %w", t.id, err)
		}
		got, err := tax.RunEngineFn(ctx, set, t.fn, t.asOf, t.input)
		if err != nil {
			g.Error = err.Error()
		} else {
			// Compare through JSON so integer and float encodings agree.
			gb, _ := json.Marshal(got)
			var norm map[string]any
			json.Unmarshal(gb, &norm)
			g.Got = norm
			g.Passed = reflect.DeepEqual(norm, g.Expected)
		}
		out = append(out, g)
	}
	return out, nil
}

// Proposed is the approved rule set with some drafts laid over it: what the rules would be if the
// owner approved those drafts. It answers golden tests and impact previews before approval.
type Proposed struct {
	Q      db.Q
	Drafts []int64
}

func (p Proposed) At(ctx context.Context, key string, on time.Time) (tax.Rule, error) {
	var r tax.Rule
	var val []byte
	var ref *string
	var lower, upper *time.Time
	err := p.Q.QueryRow(ctx, `SELECT id, value, source_ref, lower(effective), upper(effective) FROM rule_version
		WHERE id = ANY($3) AND status = 'draft' AND rule_key = $1 AND effective @> $2::date
		ORDER BY id DESC LIMIT 1`, key, on, p.Drafts).Scan(&r.ID, &val, &ref, &lower, &upper)
	if errors.Is(err, pgx.ErrNoRows) {
		return tax.DBRules{Q: p.Q}.At(ctx, key, on)
	}
	if err != nil {
		return r, err
	}
	r.Key, r.Value = key, val
	if ref != nil {
		r.SourceRef = *ref
	}
	if lower != nil {
		r.From = *lower
	}
	r.Until = upper
	return r, nil
}

func (p Proposed) Lookup(ctx context.Context, key string) (string, error) {
	return tax.DBRules{Q: p.Q}.Lookup(ctx, key)
}
