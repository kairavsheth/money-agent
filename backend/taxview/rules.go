package taxview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/rules"
	"github.com/kairavsheth/money-agent/backend/tax"
)

// Replaced is an approved version a draft would cut into or supersede.
type Replaced struct {
	ID        int64           `json:"id"`
	Value     json.RawMessage `json:"value"`
	Effective string          `json:"effective"`
}

type Source struct {
	Kind  string  `json:"kind"`
	Title string  `json:"title"`
	URL   *string `json:"url,omitempty"`
	Ref   *string `json:"ref,omitempty"`
	Quote *string `json:"quote,omitempty"`
}

// Impact is the owner's own capital-gains tax for a year on today's approved rules and with the
// draft approved as well. A nil tax means the year can't be worked out on that rule set.
type Impact struct {
	FY        string `json:"fy"`
	Sales     int    `json:"sales"`
	NowPaise  *int64 `json:"now_paise,omitempty"`
	NowDone   bool   `json:"now_complete"`
	WithPaise *int64 `json:"with_paise,omitempty"`
	WithDone  bool   `json:"with_complete"`
}

// Golden sums the golden tests run with the draft laid over the approved rules. NotRun counts tests
// that need another rule nobody has approved yet; they say nothing against this draft.
type Golden struct {
	Passed int      `json:"passed"`
	Failed []string `json:"failed"`
	NotRun int      `json:"not_run"`
}

type Draft struct {
	ID          int64           `json:"id"`
	Key         string          `json:"rule_key"`
	Description string          `json:"description"`
	Value       json.RawMessage `json:"value"`
	From        string          `json:"from"`
	Until       *string         `json:"until,omitempty"`
	ExtractedBy *string         `json:"extracted_by,omitempty"`
	Source      Source          `json:"source"`
	Cited       bool            `json:"cited"`
	Replaces    []Replaced      `json:"replaces"`
	// Alternatives are other drafts for the same rule and overlapping dates: approve one of them.
	Alternatives []int64  `json:"alternatives"`
	Golden       Golden   `json:"golden"`
	Impact       []Impact `json:"impact"`
}

// Drafts lists every draft rule version with what the owner needs to decide on it: the source and
// quote, what it replaces, the golden tests with it laid over the approved rules, and the owner's
// own tax with and without it. q must be the system pool.
func Drafts(ctx context.Context, q db.Q, hh, member int64, day time.Time) ([]Draft, error) {
	rows, err := q.Query(ctx, `SELECT v.id, v.rule_key, d.description, v.value, lower(v.effective)::text, upper(v.effective)::text,
			v.extracted_by, s.kind, s.title, s.url, v.source_ref, v.source_quote, v.source_quote IS NOT NULL,
			ARRAY(SELECT o.id FROM rule_version o WHERE o.status = 'draft' AND o.id <> v.id AND o.rule_key = v.rule_key
			      AND o.effective && v.effective ORDER BY o.id)
		FROM rule_version v JOIN rule_def d ON d.rule_key = v.rule_key LEFT JOIN rule_source s ON s.id = v.source_id
		WHERE v.status = 'draft' ORDER BY v.rule_key, lower(v.effective), v.id`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Draft, error) {
		var d Draft
		var kind, title *string
		err := r.Scan(&d.ID, &d.Key, &d.Description, &d.Value, &d.From, &d.Until, &d.ExtractedBy, &kind, &title,
			&d.Source.URL, &d.Source.Ref, &d.Source.Quote, &d.Cited, &d.Alternatives)
		if kind != nil {
			d.Source.Kind = *kind
		}
		if title != nil {
			d.Source.Title = *title
		}
		return d, err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []Draft{}
	}
	fys := []string{tax.FYLabel(day)}
	from, _, _ := tax.ParseFY(fys[0])
	fys = append(fys, tax.FYLabel(from.AddDate(0, 0, -1)))
	type yearIn struct {
		fy  string
		ds  []tax.Disposal
		now *tax.CGResult
	}
	var years []yearIn
	for _, fy := range fys {
		f, t, _ := tax.ParseFY(fy)
		ds, err := tax.LoadDisposals(ctx, q, hh, member, f, t)
		if err != nil {
			return nil, err
		}
		now, err := tax.CapitalGains(ctx, tax.DBRules{Q: q}, fy, ds)
		if err != nil {
			return nil, err
		}
		years = append(years, yearIn{fy, ds, now})
	}
	for i := range out {
		d := &out[i]
		if d.Alternatives == nil {
			d.Alternatives = []int64{}
		}
		rows, err := q.Query(ctx, `SELECT o.id, o.value, o.effective::text FROM rule_version o JOIN rule_version v ON v.id = $1
			WHERE o.status = 'approved' AND o.rule_key = v.rule_key AND o.effective && v.effective ORDER BY lower(o.effective)`, d.ID)
		if err != nil {
			return nil, err
		}
		if d.Replaces, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Replaced]); err != nil {
			return nil, err
		}
		if d.Replaces == nil {
			d.Replaces = []Replaced{}
		}
		set := rules.Proposed{Q: q, Drafts: []int64{d.ID}}
		if d.Golden, err = golden(ctx, q, set); err != nil {
			return nil, err
		}
		d.Impact = []Impact{}
		for _, y := range years {
			if len(y.ds) == 0 {
				continue
			}
			with, err := tax.CapitalGains(ctx, set, y.fy, y.ds)
			if err != nil {
				return nil, err
			}
			d.Impact = append(d.Impact, Impact{FY: y.fy, Sales: len(y.ds), NowPaise: y.now.TotalTaxPaise, NowDone: y.now.Complete,
				WithPaise: with.TotalTaxPaise, WithDone: with.Complete})
		}
	}
	return out, nil
}

func golden(ctx context.Context, q db.Q, set tax.Rules) (Golden, error) {
	res, err := rules.RunGolden(ctx, q, set)
	g := Golden{Failed: []string{}}
	for _, r := range res {
		switch {
		case r.Passed:
			g.Passed++
		case r.Error != "" && strings.Contains(r.Error, tax.ErrNoRule.Error()):
			g.NotRun++
		default:
			g.Failed = append(g.Failed, r.Name)
		}
	}
	return g, err
}

// Citation is the official text the owner read the rule from, given with the approval when the draft
// has none yet.
type Citation struct {
	Kind    string `json:"kind"`  // act, finance_act, notification, circular, budget_speech
	Title   string `json:"title"` // "Income-tax Act, 1961"
	URL     string `json:"url"`
	Ref     string `json:"ref"`     // "s.112A(1)"
	Passage string `json:"passage"` // the exact words the value is read from
}

var (
	ErrNotDraft     = errors.New("that rule is no longer waiting for approval")
	ErrNeedsCite    = errors.New("cite the official text this rule comes from first")
	ErrGoldenFailed = errors.New("golden tests fail with this rule")
)

// Approve activates a draft on the admin's explicit tap. A draft with no citation needs one: the
// passage is stored as the source text and quoted in full, so the quote is literal by construction.
// Golden tests that give a wrong answer with the draft laid over the approved rules refuse it.
// q must be the system pool, in a transaction.
func Approve(ctx context.Context, q db.Q, admin bool, approver string, id int64, cite *Citation) error {
	if !admin {
		return ErrForbidden
	}
	var cited bool
	err := q.QueryRow(ctx, `SELECT source_quote IS NOT NULL FROM rule_version WHERE id = $1 AND status = 'draft' FOR UPDATE`, id).Scan(&cited)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotDraft
	}
	if err != nil {
		return err
	}
	if cite != nil && strings.TrimSpace(cite.Passage) != "" {
		kind := cite.Kind
		if kind == "" {
			kind = "act"
		}
		switch kind {
		case "act", "finance_act", "notification", "circular", "budget_speech":
		default:
			return fmt.Errorf("%w: unknown source kind %q", rules.ErrInvalid, kind)
		}
		if len(strings.TrimSpace(cite.Passage)) < 20 || strings.TrimSpace(cite.Title) == "" || strings.TrimSpace(cite.Ref) == "" {
			return fmt.Errorf("%w: give the source's title, the section and the passage itself", rules.ErrInvalid)
		}
		passage := strings.TrimSpace(cite.Passage)
		src, err := rules.AddSource(ctx, q, kind, strings.TrimSpace(cite.Title), strings.TrimSpace(cite.URL), passage)
		if err != nil {
			return err
		}
		if err := rules.Cite(ctx, q, id, src, strings.TrimSpace(cite.Ref), passage); err != nil {
			return err
		}
		cited = true
	}
	if !cited {
		return ErrNeedsCite
	}
	g, err := golden(ctx, q, rules.Proposed{Q: q, Drafts: []int64{id}})
	if err != nil {
		return err
	}
	if len(g.Failed) > 0 {
		return fmt.Errorf("%w: %s", ErrGoldenFailed, strings.Join(g.Failed, ", "))
	}
	return rules.Activate(ctx, q, id, approver)
}

// Reject sets a draft aside on the admin's tap; it stays in history as rejected.
func Reject(ctx context.Context, q db.Q, admin bool, id int64) error {
	if !admin {
		return ErrForbidden
	}
	tag, err := q.Exec(ctx, `UPDATE rule_version SET status = 'rejected' WHERE id = $1 AND status = 'draft'`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotDraft
	}
	return nil
}

// Pending is how many drafts wait on the admin, and whether some rule has drafts but no approved
// version on the day, so tax figures that need it are blocked: what the home card says.
func Pending(ctx context.Context, q db.Q, day time.Time) (drafts int, blocking bool, err error) {
	err = q.QueryRow(ctx, `SELECT count(*), COALESCE(bool_or(NOT EXISTS (SELECT 1 FROM rule_version a
			WHERE a.status = 'approved' AND a.rule_key = d.rule_key AND a.effective @> $1::date)), false)
		FROM rule_version d WHERE d.status = 'draft'`, day).Scan(&drafts, &blocking)
	return
}
