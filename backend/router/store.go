package router

import (
	"context"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/telemetry"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/inbox"
)

// IST is the calendar monthly caps are counted in.
var IST = time.FixedZone("IST", 5*3600+1800)

func monthStart(t time.Time) time.Time {
	l := t.In(IST)
	return time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, IST)
}

// state reads the call log and evaluations that selection needs. A handful of indexed queries,
// one short-lived connection: nothing is cached between requests.
func (r *Router) state(ctx context.Context, t Task) (State, error) {
	now := r.now()
	st := State{Now: now, Usage: map[string]ModelUsage{}, Spend: map[string]int64{}, RouteSpend: map[string]int64{},
		Evals: map[string]Eval{}, Configured: r.configured()}
	var ids, provs []string
	for id, m := range r.Cfg.Models {
		for _, rt := range m.Routes {
			ids, provs = append(ids, id), append(provs, rt.Provider)
		}
	}
	rows, err := r.Sys.Query(ctx, `
		SELECT m.id, m.provider,
		  (SELECT count(*) FROM model_call c WHERE c.model_id = m.id AND c.provider = m.provider AND c.at > $3::timestamptz - interval '1 minute'),
		  (SELECT count(*) FROM model_call c WHERE c.model_id = m.id AND c.provider = m.provider AND c.at > $3::timestamptz - interval '1 day'),
		  (SELECT max(c.at) FROM model_call c WHERE c.model_id = m.id AND c.provider = m.provider AND c.outcome = 'rate_limited'
		     AND c.at > $3::timestamptz - interval '1 minute'),
		  COALESCE(l.outcomes, '{}'), COALESCE(l.ats, '{}')
		FROM unnest($1::text[], $2::text[]) AS m(id, provider)
		LEFT JOIN LATERAL (
		  SELECT array_agg(x.outcome ORDER BY x.at DESC, x.id DESC) AS outcomes, array_agg(x.at ORDER BY x.at DESC, x.id DESC) AS ats
		  FROM (SELECT c.id, c.at, c.outcome FROM model_call c WHERE c.model_id = m.id AND c.provider = m.provider
		        ORDER BY c.at DESC, c.id DESC LIMIT $4) x
		) l ON true`, ids, provs, now, breakerErrors)
	if err != nil {
		return st, fmt.Errorf("router state: %w", err)
	}
	for rows.Next() {
		var id, prov string
		var u ModelUsage
		var rl *time.Time
		var outcomes []string
		var ats []time.Time
		if err := rows.Scan(&id, &prov, &u.LastMinute, &u.LastDay, &rl, &outcomes, &ats); err != nil {
			rows.Close()
			return st, err
		}
		if rl != nil {
			u.RateLimitedAt = *rl
		}
		for i, o := range outcomes {
			if o != OutcomeError && o != OutcomeTimeout {
				break
			}
			if i == 0 {
				u.LastErrorAt = ats[0]
			}
			u.RecentErrors++
		}
		st.Usage[RouteKey(id, prov)] = u
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	if st.Spend, st.RouteSpend, err = r.spend(ctx, now); err != nil {
		return st, err
	}
	erows, err := r.Sys.Query(ctx, `SELECT model_id, n, accuracy::float8, brier::float8, state FROM model_eval WHERE task_id = $1`, t.ID)
	if err != nil {
		return st, err
	}
	defer erows.Close()
	for erows.Next() {
		var id string
		var e Eval
		if err := erows.Scan(&id, &e.N, &e.Accuracy, &e.Brier, &e.State); err != nil {
			return st, err
		}
		st.Evals[id] = e
	}
	return st, erows.Err()
}

// spend is nano-USD spent this month (IST) per provider and per route, shadow calls included.
func (r *Router) spend(ctx context.Context, now time.Time) (byProvider, byRoute map[string]int64, err error) {
	byProvider, byRoute = map[string]int64{}, map[string]int64{}
	rows, err := r.Sys.Query(ctx, `SELECT provider, model_id, COALESCE(sum(cost_nanousd), 0)::bigint FROM model_call
		WHERE at >= $1 GROUP BY provider, model_id`, monthStart(now))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, m string
		var n int64
		if err := rows.Scan(&p, &m, &n); err != nil {
			return nil, nil, err
		}
		byProvider[p] += n
		byRoute[RouteKey(m, p)] = n
	}
	return byProvider, byRoute, rows.Err()
}

func (r *Router) logCall(ctx context.Context, rec callRecord) (int64, error) {
	var subject *string
	if rec.Subject != "" {
		subject = &rec.Subject
	}
	var output any
	if len(rec.Output) > 0 {
		output = string(rec.Output)
	}
	var errText *string
	if rec.Error != "" {
		errText = &rec.Error
	}
	var id int64
	err := r.Sys.QueryRow(ctx, `INSERT INTO model_call (household_id, at, task_id, model_id, provider, subject, attempt,
		shadow, tokens_in, tokens_out, audio_ms, cost_nanousd, latency_ms, outcome, error, output, confidence)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::jsonb, $17) RETURNING id`,
		rec.HouseholdID, r.now(), rec.Task, rec.Model.ID, rec.Model.Provider, subject, rec.Attempt, rec.Shadow,
		rec.Resp.TokensIn, rec.Resp.TokensOut, rec.Resp.AudioMS, rec.Model.Cost(rec.Resp), rec.LatencyMS,
		rec.Outcome, errText, output, rec.Confidence).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("router: log call: %w", err)
	}
	telemetry.AI(ctx, telemetry.AICall{HouseholdID: rec.HouseholdID, Task: rec.Task, Model: rec.Model.ID,
		Provider: rec.Model.Provider, Attempt: rec.Attempt, Shadow: rec.Shadow, TokensIn: rec.Resp.TokensIn,
		TokensOut: rec.Resp.TokensOut, AudioMS: rec.Resp.AudioMS, CostNanoUSD: rec.Model.Cost(rec.Resp),
		LatencyMS: rec.LatencyMS, Outcome: rec.Outcome, Error: rec.Error, Subject: rec.Subject,
		SpanID: rec.SpanID, Kind: rec.Kind, MaxTokens: rec.MaxTokens, HTTPStatus: rec.HTTPStatus,
		Tools: rec.Tools, ToolCalls: rec.ToolCalls, Step: rec.Step, Conversation: rec.Conversation,
		System: rec.System, Input: rec.Input, Output: string(rec.Output)})
	return id, nil
}

func (r *Router) queueShadow(ctx context.Context, c Call, m Model, liveID int64) error {
	var subject *string
	if c.Subject != "" {
		subject = &c.Subject
	}
	var sch any
	if len(c.Schema) > 0 {
		sch = string(c.Schema)
	}
	_, err := r.Sys.Exec(ctx, `INSERT INTO model_shadow (household_id, task_id, model_id, subject, system, input, schema, live_call_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)`, c.HouseholdID, c.Task, m.ID, subject, c.System, c.Input, sch, liveID)
	return err
}

// askOwner opens an inbox item for the household admin: a money task got no valid answer, so a
// person decides. Re-running the same subject never opens a second item.
func (r *Router) askOwner(ctx context.Context, c Call, fe *FailedError) error {
	_, err := inbox.Open(ctx, r.Sys, inbox.Item{
		HouseholdID: c.HouseholdID,
		Kind:        "model_ask",
		DedupeKey:   "model_ask:" + c.Task + ":" + subjectKey(c),
		Title:       AskTitle(c.Task, c.Input),
		Payload: map[string]any{
			"task": c.Task, "subject": c.Subject, "attempts": fe.Attempts, "skipped": fe.Skipped,
			// The (already redacted) text that couldn't be read, so the card can show it.
			"text": clip(c.Input, 600),
		},
	})
	return err
}

// AskTitle says what couldn't be read: the sender and the start of the message, never only "this".
func AskTitle(task, input string) string {
	what := map[string]string{
		"sms_parse":        "this message",
		"email_extract":    "this email",
		"dictation_intent": "what you said",
	}[task]
	if what == "" {
		what = "this"
	}
	from, body := "", strings.TrimSpace(input)
	if rest, ok := strings.CutPrefix(body, "From: "); ok {
		from, body, _ = strings.Cut(rest, "\n")
		from = strings.TrimSpace(from)
	}
	body = strings.Join(strings.Fields(body), " ")
	if r := []rune(body); len(r) > 140 {
		body = string(r[:140]) + "…"
	}
	t := "Couldn't read " + what
	if from != "" {
		t += " from " + from
	}
	if body == "" {
		return t + ". Please check it."
	}
	return t + ": \u201c" + body + "\u201d"
}

// Total is one line of the weekly digest's model spend.
type Total struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Calls    int    `json:"calls"`
	Failed   int    `json:"failed"`
	StepUps  int    `json:"step_ups"` // calls that were a second or later attempt
	Shadow   int    `json:"shadow"`
	TokensIn int64  `json:"tokens_in"`
	TokOut   int64  `json:"tokens_out"`
	CostNano int64  `json:"cost_nanousd"`
}

// Totals sums model_call since a time, per provider and model, for the weekly digest.
func (r *Router) Totals(ctx context.Context, householdID int64, since time.Time) ([]Total, error) {
	rows, err := r.Sys.Query(ctx, `SELECT provider, model_id, count(*),
		  count(*) FILTER (WHERE outcome <> 'ok'), count(*) FILTER (WHERE attempt > 0), count(*) FILTER (WHERE shadow),
		  COALESCE(sum(tokens_in), 0)::bigint, COALESCE(sum(tokens_out), 0)::bigint, COALESCE(sum(cost_nanousd), 0)::bigint
		FROM model_call WHERE household_id = $1 AND at >= $2 GROUP BY 1, 2 ORDER BY 1, 2`, householdID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Total
	for rows.Next() {
		var t Total
		if err := rows.Scan(&t.Provider, &t.Model, &t.Calls, &t.Failed, &t.StepUps, &t.Shadow, &t.TokensIn, &t.TokOut, &t.CostNano); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
