package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// Label is a confirmed or edited answer for a task's subject: the ground truth calls are scored on.
type Label struct {
	HouseholdID int64
	Task        string
	Subject     string
	Input       string          // the redacted input the answer is for
	Answer      json.RawMessage // a JSON object in the task's output shape
	Source      string          // "confirmed" or "edited"
	MemberID    *int64          // who answered
}

// Record stores a labelled example, scores every call made about the same subject (live, step-up
// and shadow) against it, refreshes those models' rolling evaluation, and applies promotion and
// demotion. A later edit of the same subject replaces the answer and rescores.
func (r *Router) Record(ctx context.Context, l Label) error {
	t, ok := r.Cfg.Tasks[l.Task]
	if !ok {
		return fmt.Errorf("router: unknown task %q", l.Task)
	}
	if l.Subject == "" {
		return errors.New("router: a label needs a subject")
	}
	if l.Source != "confirmed" && l.Source != "edited" {
		return fmt.Errorf("router: label source %q", l.Source)
	}
	ans, err := decodeJSON(l.Answer)
	if err != nil {
		return fmt.Errorf("router: label answer: %w", err)
	}
	if _, ok := ans.(map[string]any); !ok {
		return errors.New("router: label answer must be a JSON object")
	}
	return db.InTx(ctx, r.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO labelled_example (household_id, task_id, subject, input, answer, source, member_id)
			VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7)
			ON CONFLICT (household_id, task_id, subject) DO UPDATE SET answer = EXCLUDED.answer, source = EXCLUDED.source,
			  input = EXCLUDED.input, member_id = EXCLUDED.member_id, updated_at = now()`,
			l.HouseholdID, l.Task, l.Subject, l.Input, string(l.Answer), l.Source, l.MemberID); err != nil {
			return err
		}
		models, err := scoreSubject(ctx, tx, t, l.HouseholdID, l.Subject, ans, r.now())
		if err != nil {
			return err
		}
		for _, m := range models {
			if err := r.refreshEval(ctx, tx, t, m, l.HouseholdID); err != nil {
				return err
			}
		}
		return nil
	})
}

// scoreSubject marks each stored output for the subject correct or not, and returns the models touched.
func scoreSubject(ctx context.Context, tx pgx.Tx, t Task, hh int64, subject string, ans any, now time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id, model_id, output FROM model_call
		WHERE household_id = $1 AND task_id = $2 AND subject = $3 AND output IS NOT NULL FOR UPDATE`, hh, t.ID, subject)
	if err != nil {
		return nil, err
	}
	type scored struct {
		id      int64
		correct bool
	}
	var out []scored
	var models []string
	for rows.Next() {
		var id int64
		var model string
		var output []byte
		if err := rows.Scan(&id, &model, &output); err != nil {
			rows.Close()
			return nil, err
		}
		got, err := decodeJSON(output)
		out = append(out, scored{id, err == nil && Matches(t, got, ans)})
		if !slices.Contains(models, model) {
			models = append(models, model)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, s := range out {
		if _, err := tx.Exec(ctx, `UPDATE model_call SET correct = $2, scored_at = $3 WHERE id = $1`, s.id, s.correct, now); err != nil {
			return nil, err
		}
	}
	sort.Strings(models)
	return models, nil
}

// refreshEval recomputes a model's rolling record on a task and moves its promotion state.
func (r *Router) refreshEval(ctx context.Context, tx pgx.Tx, t Task, model string, hh int64) error {
	var e Eval
	var correct int
	if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE correct),
		  avg(power(confidence - CASE WHEN correct THEN 1 ELSE 0 END, 2))::float8
		FROM (SELECT correct, confidence FROM model_call WHERE task_id = $1 AND model_id = $2 AND correct IS NOT NULL
		      ORDER BY at DESC, id DESC LIMIT $3) w`, t.ID, model, EvalWindow).Scan(&e.N, &correct, &e.Brier); err != nil {
		return err
	}
	if e.N > 0 {
		e.Accuracy = float64(correct) / float64(e.N)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO model_eval (task_id, model_id) VALUES ($1, $2)
		ON CONFLICT (task_id, model_id) DO UPDATE SET task_id = EXCLUDED.task_id RETURNING state`, t.ID, model).Scan(&e.State); err != nil {
		return err
	}
	next := e.State
	if !t.Fixed {
		next = nextState(t, e)
	}
	if _, err := tx.Exec(ctx, `UPDATE model_eval SET n = $3, correct = $4, accuracy = $5, brier = $6, last_scored_at = $7,
		  state = $8, state_changed_at = CASE WHEN state = $8 THEN state_changed_at ELSE $7 END
		WHERE task_id = $1 AND model_id = $2`, t.ID, model, e.N, correct, e.Accuracy, e.Brier, r.now(), next); err != nil {
		return err
	}
	if next == e.State {
		return nil
	}
	r.log().Info("router: model state changed", "task", t.ID, "model", model, "from", e.State, "to", next,
		"n", e.N, "accuracy", e.Accuracy)
	if next == StatePendingApproval {
		_, err := inbox.Open(ctx, tx, inbox.Item{
			HouseholdID: hh,
			Kind:        "model_promotion",
			DedupeKey:   fmt.Sprintf("model_promotion:%s:%s:%d", t.ID, model, e.N),
			Title:       fmt.Sprintf("Let %s handle %s first? It matched %d of your last %d answers.", model, t.ID, correct, e.N),
			Payload:     map[string]any{"task": t.ID, "model": model, "n": e.N, "accuracy": e.Accuracy, "floor": t.Floor},
		})
		return err
	}
	return nil
}

// ApprovePromotion is the owner approving a model on a money task. Only the household admin may,
// and only a model waiting for approval is promoted.
func (r *Router) ApprovePromotion(ctx context.Context, householdID, memberID int64, task, model string) error {
	return db.InTx(ctx, r.Sys, func(tx pgx.Tx) error {
		var admin bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2 AND role = 'admin')`,
			memberID, householdID).Scan(&admin); err != nil {
			return err
		}
		if !admin {
			return errors.New("router: only the household admin approves a promotion")
		}
		tag, err := tx.Exec(ctx, `UPDATE model_eval SET state = 'promoted', state_changed_at = $4, approved_by = $3, approved_at = $4
			WHERE task_id = $1 AND model_id = $2 AND state = 'pending_approval'`, task, model, memberID, r.now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("router: %s on %s is not waiting for approval", model, task)
		}
		_, err = tx.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = $3
			WHERE household_id = $1 AND kind = 'model_promotion' AND status = 'open' AND payload->>'task' = $2 AND payload->>'model' = $4`,
			householdID, task, r.now(), model)
		return err
	})
}

// Matches reports whether an output agrees with a confirmed answer on the task's score fields (or
// every field of the answer). Numbers compare by value ("1,234.50" equals 1234.5), dates by calendar
// day, text ignoring case and spacing; a missing field equals null.
func Matches(t Task, output, answer any) bool {
	om, ok1 := output.(map[string]any)
	am, ok2 := answer.(map[string]any)
	if !ok1 || !ok2 {
		return false
	}
	fields := t.ScoreFields
	if len(fields) == 0 {
		for k := range am {
			if k != t.confidenceField() {
				fields = append(fields, k)
			}
		}
	}
	for _, f := range fields {
		if !valueEq(om[f], am[f]) {
			return false
		}
	}
	return true
}

func scalarString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	}
	return "", false
}

func valueEq(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	as, aok := scalarString(a)
	bs, bok := scalarString(b)
	if !aok || !bok {
		return jsonEqual(a, b)
	}
	if an, ok := canonAmount(as); ok {
		if bn, ok := canonAmount(bs); ok {
			return an == bn
		}
	}
	if ad, ok := parseOneDate(strings.TrimSpace(as)); ok {
		if bd, ok := parseOneDate(strings.TrimSpace(bs)); ok {
			return ad.Equal(bd)
		}
	}
	return normText(as) == normText(bs)
}

// canonAmount reads a number written with optional currency marks and grouping commas.
func canonAmount(s string) (string, bool) {
	low := strings.ToLower(strings.TrimSpace(s))
	for _, p := range []string{"inr", "rs.", "rs", "₹"} {
		low = strings.TrimSpace(strings.TrimPrefix(low, p))
	}
	neg := strings.HasPrefix(low, "-")
	low = strings.TrimLeft(low, "+-")
	// "0123" is an identifier (last four digits, a reference), not an amount: compare it as text.
	if len(low) > 1 && low[0] == '0' && low[1] >= '0' && low[1] <= '9' {
		return "", false
	}
	n, ok := canonNumber(low)
	if neg && ok {
		n = "-" + n
	}
	return n, ok
}
