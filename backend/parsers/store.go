package parsers

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
)

// Template is a stored parser_template row.
type Template struct {
	ID            int64  `json:"id"`
	SenderPattern string `json:"sender_pattern"`
	DocKind       string `json:"doc_kind"`
	Spec          Spec   `json:"spec"`
	Status        string `json:"status,omitempty"`
}

// SenderPattern turns one sender into the pattern its messages share. Indian bulk-SMS headers read
// "AD-HDFCBK" or "VM-HDFCBK-S": the operator/circle prefix and the -S/-T/-P suffix vary per message,
// the six-letter entity code doesn't. Anything else (a notification's app package) matches exactly.
func SenderPattern(sender string) string {
	s := strings.ToUpper(strings.TrimSpace(sender))
	if m := smsHeader.FindStringSubmatch(s); m != nil {
		return `^[A-Z]{2}-` + m[1] + `(?:-[A-Z])?$`
	}
	return `^` + regexp.QuoteMeta(s) + `$`
}

var smsHeader = regexp.MustCompile(`^[A-Z]{2}-([A-Z0-9]{6})(?:-[A-Z])?$`)

func (t Template) senderMatches(sender string) bool {
	re, err := regexp.Compile(t.SenderPattern)
	return err == nil && re.MatchString(strings.ToUpper(strings.TrimSpace(sender)))
}

// Active lists the templates in use, for the server's own matching and for phones.
func Active(ctx context.Context, q db.Q) ([]Template, error) {
	rows, err := q.Query(ctx, `SELECT id, sender_pattern, doc_kind, spec FROM parser_template WHERE status = 'active' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Template{}
	for rows.Next() {
		var t Template
		var raw []byte
		if err := rows.Scan(&t.ID, &t.SenderPattern, &t.DocKind, &raw); err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &t.Spec) != nil || t.Spec.Pattern == "" {
			continue
		}
		t.Status = "active"
		out = append(out, t)
	}
	return out, rows.Err()
}

// MatchAny reads text with the first template whose sender and wording fit.
func MatchAny(ts []Template, sender, text string) (*Template, capture.Parsed, bool) {
	for i := range ts {
		if !ts[i].senderMatches(sender) {
			continue
		}
		if p, ok := ts[i].Spec.Match(text); ok {
			p.Template = ""
			return &ts[i], p, true
		}
	}
	return nil, capture.Parsed{}, false
}

// Draft stores a candidate template, or returns the one already drafted with the same wording.
func Draft(ctx context.Context, q db.Q, sender, docKind string, spec Spec) (int64, error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return 0, err
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO parser_template (sender_pattern, doc_kind, spec, origin)
		VALUES ($1, $2, $3, 'llm') ON CONFLICT (doc_kind, (spec->>'pattern')) DO NOTHING RETURNING id`,
		SenderPattern(sender), docKind, b).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `SELECT id FROM parser_template WHERE doc_kind = $1 AND spec->>'pattern' = $2`, docKind, spec.Pattern).Scan(&id)
	}
	return id, err
}
