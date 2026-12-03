// Package tax computes tax figures as pure functions of their inputs and a snapshot of approved
// rules. Every figure carries a trace naming the rule versions it read, their source references
// and the working, so a run can be explained and reproduced.
//
// Rules are data (AGENTS.md, invariant 8): the engine reads them only through Rules.At, which
// answers with the approved version effective on a date or an error. A missing rule is an error,
// never a default. Each rule_def says which date to pass: the transaction date for rates and
// holding periods, the first day of the financial year for exemptions and cess.
package tax

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Rule is one approved rule_version.
type Rule struct {
	ID        int64           `json:"id"`
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	SourceRef string          `json:"source_ref,omitempty"`
	From      time.Time       `json:"from"`
	Until     *time.Time      `json:"until,omitempty"` // exclusive
}

// Rules answers rule_at(key, date) with the whole version, for the trace.
type Rules interface {
	At(ctx context.Context, key string, on time.Time) (Rule, error)
}

// ErrNoRule wraps every "no approved rule" answer.
var ErrNoRule = errors.New("no approved rule")

// DBRules reads approved rules from rule_version, with exactly rule_version_at's semantics (the
// approved version whose effective range contains the date; none is an error). It selects instead
// of calling rule_version_at because that function raises, and a raised exception would abort the
// caller's transaction, while a missing rule here only blocks one disposal.
type DBRules struct{ Q db.Q }

func (r DBRules) At(ctx context.Context, key string, on time.Time) (Rule, error) {
	var out Rule
	var val []byte
	var ref *string
	var lower, upper *time.Time
	err := r.Q.QueryRow(ctx, `SELECT id, value, source_ref, lower(effective), upper(effective) FROM rule_version
		WHERE rule_key = $1 AND status = 'approved' AND effective @> $2::date`, key, on).Scan(&out.ID, &val, &ref, &lower, &upper)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fmt.Errorf("%w %s effective on %s", ErrNoRule, key, on.Format("2006-01-02"))
	}
	if err != nil {
		return out, err
	}
	out.Key, out.Value = key, val
	if ref != nil {
		out.SourceRef = *ref
	}
	if lower != nil {
		out.From = *lower
	}
	out.Until = upper
	return out, nil
}

// MemRules is an in-memory rule set, for golden tests and impact previews of draft rules.
type MemRules struct {
	rules   []Rule
	lookups map[string]string
}

// Add registers a version effective from `from` until `until` (exclusive; zero = open).
func (m *MemRules) Add(id int64, key, value string, from, until string) *MemRules {
	r := Rule{ID: id, Key: key, Value: json.RawMessage(value), From: mustDate(from)}
	if until != "" {
		u := mustDate(until)
		r.Until = &u
	}
	m.rules = append(m.rules, r)
	return m
}

func (m *MemRules) At(_ context.Context, key string, on time.Time) (Rule, error) {
	var hits []Rule
	for _, r := range m.rules {
		if r.Key == key && !on.Before(r.From) && (r.Until == nil || on.Before(*r.Until)) {
			hits = append(hits, r)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Rule{}, fmt.Errorf("%w %s effective on %s", ErrNoRule, key, on.Format("2006-01-02"))
	}
	return Rule{}, fmt.Errorf("%d rules %s overlap on %s", len(hits), key, on.Format("2006-01-02"))
}

func mustDate(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

// FYStart is the first day of the Indian financial year containing d (1 April).
func FYStart(d time.Time) time.Time {
	y := d.Year()
	if d.Month() < time.April {
		y--
	}
	return time.Date(y, time.April, 1, 0, 0, 0, 0, time.UTC)
}

// FYLabel names the financial year containing d, e.g. "2024-25".
func FYLabel(d time.Time) string {
	s := FYStart(d).Year()
	return fmt.Sprintf("%d-%02d", s, (s+1)%100)
}

// ParseFY reads "2024-25" into the year's first and last day.
func ParseFY(label string) (from, to time.Time, err error) {
	var a, b int
	if _, err = fmt.Sscanf(label, "%d-%d", &a, &b); err != nil || (a+1)%100 != b {
		return from, to, fmt.Errorf("financial year must look like 2024-25, got %q", label)
	}
	from = time.Date(a, time.April, 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(1, 0, -1), nil
}

// recorder keeps every rule version a computation read, for tax_run.rule_version_ids.
type recorder struct {
	Rules
	used map[int64]bool
}

func (r *recorder) At(ctx context.Context, key string, on time.Time) (Rule, error) {
	rule, err := r.Rules.At(ctx, key, on)
	if err == nil {
		if r.used == nil {
			r.used = map[int64]bool{}
		}
		r.used[rule.ID] = true
	}
	return rule, err
}

func (r *recorder) ids() []int64 {
	out := make([]int64, 0, len(r.used))
	for id := range r.used {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Lookup reads rule_def.lookup: which date the rule is read on.
func (r DBRules) Lookup(ctx context.Context, key string) (string, error) {
	var l string
	if err := r.Q.QueryRow(ctx, `SELECT lookup FROM rule_def WHERE rule_key = $1`, key).Scan(&l); err != nil {
		return "", fmt.Errorf("%w %s: no rule_def (%v)", ErrNoRule, key, err)
	}
	return l, nil
}

// SetLookup records a rule's lookup kind (default transaction_date).
func (m *MemRules) SetLookup(key, kind string) *MemRules {
	if m.lookups == nil {
		m.lookups = map[string]string{}
	}
	m.lookups[key] = kind
	return m
}

func (m *MemRules) Lookup(_ context.Context, key string) (string, error) {
	if k, ok := m.lookups[key]; ok {
		return k, nil
	}
	return LookupTransactionDate, nil
}
