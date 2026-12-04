package router

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// ShadowReport is what one /tick pass over the shadow queue did.
type ShadowReport struct {
	Ran     int `json:"ran"`
	Skipped int `json:"skipped"`
	Scored  int `json:"scored"` // shadow outputs scored at once because the answer was already confirmed
}

const shadowReclaim = 10 * time.Minute

type shadowJob struct {
	id          int64
	householdID int64
	task, model string
	subject     *string
	system      string
	input       string
	schema      []byte
}

// RunShadows runs queued shadow calls until the queue is empty, limit calls have run, or the
// deadline passes. Each call is logged with shadow = true; its answer is never used. When the
// subject already has a confirmed answer the call is scored immediately, otherwise the answer's
// arrival scores it. Called from /tick only, never on a user's request.
func (r *Router) RunShadows(ctx context.Context, limit int, deadline time.Time) (ShadowReport, error) {
	var rep ShadowReport
	for rep.Ran+rep.Skipped < limit && time.Now().Before(deadline) {
		jobs, err := r.claimShadows(ctx, min(5, limit-rep.Ran-rep.Skipped))
		if err != nil || len(jobs) == 0 {
			return rep, err
		}
		for _, j := range jobs {
			note, scored, err := r.runShadow(ctx, j)
			if err != nil {
				return rep, err
			}
			if note != "" {
				rep.Skipped++
			} else {
				rep.Ran++
			}
			if scored {
				rep.Scored++
			}
		}
	}
	return rep, nil
}

func (r *Router) claimShadows(ctx context.Context, n int) ([]shadowJob, error) {
	now := r.now()
	rows, err := r.Sys.Query(ctx, `UPDATE model_shadow SET status = 'claimed', claimed_at = $1
		WHERE id IN (SELECT id FROM model_shadow
		             WHERE status = 'queued' OR (status = 'claimed' AND claimed_at < $1::timestamptz - $3::interval)
		             ORDER BY created_at, id FOR UPDATE SKIP LOCKED LIMIT $2)
		RETURNING id, household_id, task_id, model_id, subject, system, input, schema`, now, n, shadowReclaim.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []shadowJob
	for rows.Next() {
		var j shadowJob
		if err := rows.Scan(&j.id, &j.householdID, &j.task, &j.model, &j.subject, &j.system, &j.input, &j.schema); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (r *Router) finishShadow(ctx context.Context, id int64, status, note string, callID *int64) error {
	var n *string
	if note != "" {
		n = &note
	}
	_, err := r.Sys.Exec(ctx, `UPDATE model_shadow SET status = $2, note = $3, call_id = $4 WHERE id = $1`, id, status, n, callID)
	return err
}

// runShadow runs one job. A non-empty note means it was skipped.
func (r *Router) runShadow(ctx context.Context, j shadowJob) (note string, scored bool, err error) {
	t, tok := r.Cfg.Tasks[j.task]
	m, mok := r.Cfg.Models[j.model]
	if !tok || !mok {
		return "task or model no longer configured", false, r.finishShadow(ctx, j.id, "skipped", "task or model no longer configured", nil)
	}
	st, err := r.state(ctx, t)
	if err != nil {
		return "", false, err
	}
	inTokens := estimateTokens(j.system, j.input)
	if reason := usable(r.Cfg, t, m, inTokens, st); reason != "" {
		return reason, false, r.finishShadow(ctx, j.id, "skipped", reason, nil)
	}
	sm, ok := shadowRoutes(r.Cfg, t, m, inTokens, st)
	if !ok {
		note := "every route of " + m.ID + " is past 80% of its cap"
		return note, false, r.finishShadow(ctx, j.id, "skipped", note, nil)
	}
	// A shadow call takes the first route that may run one; it never falls through to another.
	req := Request{Model: sm.Via(sm.Routes[0]), Kind: t.kind(), System: j.system, Input: j.input, MaxTokens: t.MaxTokens}
	var sch *schema
	if req.Kind == KindJSON {
		if sch, err = compileSchema(j.schema); err != nil {
			return err.Error(), false, r.finishShadow(ctx, j.id, "skipped", clip(err.Error(), 300), nil)
		}
		if req.Schema, err = stripLiteral(j.schema); err != nil {
			return err.Error(), false, r.finishShadow(ctx, j.id, "skipped", clip(err.Error(), 300), nil)
		}
	}
	_, rec := r.attempt(ctx, t, req, sch)
	rec.HouseholdID, rec.Task, rec.Shadow = j.householdID, t.ID, true
	if j.subject != nil {
		rec.Subject = *j.subject
	}
	id, err := r.logCall(ctx, rec)
	if err != nil {
		return "", false, err
	}
	if err := r.finishShadow(ctx, j.id, "done", "", &id); err != nil {
		return "", false, err
	}
	if j.subject == nil || rec.Output == nil {
		return "", false, nil
	}
	// Already answered? Score this call now.
	err = db.InTx(ctx, r.Sys, func(tx pgx.Tx) error {
		var answer []byte
		err := tx.QueryRow(ctx, `SELECT answer FROM labelled_example WHERE household_id = $1 AND task_id = $2 AND subject = $3`,
			j.householdID, t.ID, *j.subject).Scan(&answer)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		ans, err := decodeJSON(answer)
		if err != nil {
			return err
		}
		got, err := decodeJSON(rec.Output)
		ok := err == nil && Matches(t, got, ans)
		if _, err := tx.Exec(ctx, `UPDATE model_call SET correct = $2, scored_at = $3 WHERE id = $1`, id, ok, r.now()); err != nil {
			return err
		}
		scored = true
		return r.refreshEval(ctx, tx, t, m.ID, j.householdID)
	})
	return "", scored, err
}
