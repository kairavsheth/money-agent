package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/backfill"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/parsers"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/system1"
)

// The backfill processor (Kairav 2026-12-12): a Claude session, signed in as a device of the
// household admin, does a backfill's leftover model work instead of the models (package external,
// migration 220, docs/backfill-processor.md). Admin only.
func (s *Server) externalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /external/status", s.system(s.admin(s.externalStatus)))
	mux.HandleFunc("GET /external/items", s.system(s.admin(s.externalItems)))
	mux.HandleFunc("POST /external/answers", s.system(s.admin(s.externalAnswers)))
	mux.HandleFunc("POST /external/release", s.system(s.admin(s.externalRelease)))
	mux.HandleFunc("POST /external/hold", s.system(s.admin(s.externalHold)))
}

type systemHandler = func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error)

// admin lets only the household's admin through.
func (s *Server) admin(h systemHandler) systemHandler {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM member WHERE id = $1 AND household_id = $2`, c.MemberID, c.HouseholdID).
			Scan(&role); err != nil {
			return 0, nil, err
		}
		if role != "admin" {
			return 0, nil, apiErr{403, "only the household admin can do this"}
		}
		return h(ctx, tx, c, r)
	}
}

type externalStatus struct {
	Run    *backfill.Run    `json:"run"`
	Lane   *external.Lane   `json:"open_run"` // nil: nothing is set aside now
	Counts []external.Count `json:"counts"`
}

func (s *Server) externalStatus(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var st externalStatus
	if err := s.dropFiled(ctx, tx, c.HouseholdID); err != nil {
		return 0, nil, err
	}
	b, err := backfill.Latest(ctx, tx, c.HouseholdID)
	if err != nil {
		return 0, nil, err
	}
	st.Run = b.Run
	if st.Lane, err = external.Open(ctx, tx, c.HouseholdID); err != nil {
		return 0, nil, err
	}
	st.Counts, err = external.Counts(ctx, tx, c.HouseholdID)
	return 200, st, err
}

// dropFiled: a payment filed (or dismissed) while it waited needs no decision any more.
func (s *Server) dropFiled(ctx context.Context, tx pgx.Tx, hh int64) error {
	_, err := tx.Exec(ctx, `UPDATE external_item x SET state = 'dropped' WHERE x.household_id = $1 AND x.kind = 's1_decide'
		AND x.state IN ('pending','answered') AND NOT EXISTS (SELECT 1 FROM txn_proposal t
		  WHERE t.household_id = x.household_id AND 'proposal:' || t.id = x.subject AND t.status = 'pending')`, hh)
	return err
}

type externalTaskSpec struct {
	Instructions string          `json:"instructions"`
	Answer       string          `json:"answer"`
	Schema       json.RawMessage `json:"schema,omitempty"`
}

func externalSpecs() map[string]externalTaskSpec {
	sys, sch := router.SMSTask()
	return map[string]externalTaskSpec{
		external.KindSMS: {Instructions: sys, Schema: sch,
			Answer: `The object the schema describes, values copied exactly as printed (they are checked against the text; ` +
				`the amount becomes paise in code). {"give_up": true} hands the message back to the models.`},
		external.KindTriage: {Instructions: gmail.TriageInstructions(),
			Answer: `{"keep": true|false, "kind": "alert"|"other"} for the one email in the item.`},
		external.KindS1: {Instructions: system1.S1Instructions,
			Answer: `{"decision": {"<question name>": {"<option id>": probability, ...}, ...}}`},
		external.KindPDF: {Instructions: email.PDFInstructions,
			Answer: `{"markdown": "<the whole document as Markdown>"}, or {"give_up": true} to hand the file to docling.`},
		external.KindDoc: {Instructions: email.DocInstructions(),
			Answer: `{"kind": "<kind>", "reading": <the object its group's schema describes, or null for kinds that aren't read>}, ` +
				`or {"give_up": true} to hand the file to the models.`},
	}
}

func (s *Server) externalItems(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	kind := r.URL.Query().Get("kind")
	switch kind {
	case "", external.KindSMS, external.KindTriage, external.KindS1, external.KindPDF, external.KindDoc:
	default:
		return 0, nil, bad("kind must be sms_parse, email_triage, s1_decide, pdf_tables or pdf_read")
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return 0, nil, bad("limit must be 1 to 500")
		}
		limit = n
	}
	if err := s.dropFiled(ctx, tx, c.HouseholdID); err != nil {
		return 0, nil, err
	}
	items, err := external.Pending(ctx, tx, c.HouseholdID, kind, limit)
	if err != nil {
		return 0, nil, err
	}
	specs := externalSpecs()
	if kind != "" {
		specs = map[string]externalTaskSpec{kind: specs[kind]}
	}
	return 200, map[string]any{"tasks": specs, "items": items}, nil
}

// ExternalAnswer is one answer from the backfill processor.
type ExternalAnswer struct {
	ID     int64           `json:"id"`
	Answer json.RawMessage `json:"answer"`
}

type externalResult struct {
	ID     int64  `json:"id"`
	Status string `json:"status"` // filed | answered | rejected | skipped
	Error  string `json:"error,omitempty"`
}

func (s *Server) externalAnswers(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req struct {
		Answers []ExternalAnswer `json:"answers"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if len(req.Answers) == 0 || len(req.Answers) > 200 {
		return 0, nil, bad("send 1 to 200 answers")
	}
	now := s.now()
	out := make([]externalResult, 0, len(req.Answers))
	for _, a := range req.Answers {
		res := externalResult{ID: a.ID}
		// Each answer in its own savepoint: one bad answer never undoes the others.
		err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			st, err := s.applyExternal(ctx, sp, c.HouseholdID, a, now)
			res.Status = st
			return err
		})
		switch {
		case err == nil:
		case errors.Is(err, external.ErrInvalid), errors.Is(err, parsers.ErrRejected), errors.Is(err, external.ErrNotFound),
			errors.Is(err, parsers.ErrNotWaiting), errors.Is(err, errNotPending):
			res.Status, res.Error = "rejected", err.Error()
			// Say why on the item, so the next pull shows it.
			if !errors.Is(err, external.ErrNotFound) {
				_, _ = tx.Exec(ctx, `UPDATE external_item SET error = $3 WHERE household_id = $1 AND id = $2 AND state = 'pending'`,
					c.HouseholdID, a.ID, clipErr(err.Error()))
			}
		default:
			return 0, nil, fmt.Errorf("external item %d: %w", a.ID, err)
		}
		out = append(out, res)
	}
	return 200, map[string]any{"results": out}, nil
}

var errNotPending = errors.New("external: this item isn't waiting for an answer")

func clipErr(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

func (s *Server) applyExternal(ctx context.Context, q pgx.Tx, hh int64, a ExternalAnswer, now time.Time) (string, error) {
	it, err := external.Get(ctx, q, hh, a.ID)
	if err != nil {
		return "", err
	}
	if it.State != external.StatePending {
		return "", fmt.Errorf("%w (it is %s)", errNotPending, it.State)
	}
	if len(a.Answer) == 0 {
		return "", fmt.Errorf("%w: no answer", external.ErrInvalid)
	}
	switch it.Kind {
	case external.KindSMS:
		var in parsers.SMSItem
		if err := json.Unmarshal(it.Input, &in); err != nil {
			return "", err
		}
		var probe struct {
			GiveUp bool `json:"give_up"`
		}
		_ = json.Unmarshal(a.Answer, &probe)
		if probe.GiveUp {
			if _, err := parsers.FileExternal(ctx, q, hh, in.RawEventID, nil, true, now); err != nil {
				return "", err
			}
			return "skipped", external.SetState(ctx, q, it.ID, external.StateReleased, a.Answer, "", now)
		}
		p, conf, err := router.ExternalSMS(nil, in.Sender, in.Text, a.Answer)
		if err != nil {
			return "", fmt.Errorf("%w: %v", external.ErrInvalid, err)
		}
		if _, err := parsers.FileExternal(ctx, q, hh, in.RawEventID, &parsers.ExternalReading{Parsed: p, Confidence: conf}, false, now); err != nil {
			return "", err
		}
		return "filed", external.SetState(ctx, q, it.ID, external.StateApplied, a.Answer, "", now)
	case external.KindTriage:
		ans, err := gmail.CheckTriageAnswer(a.Answer)
		if err != nil {
			return "", err
		}
		if err := gmail.ApplyTriage(ctx, q, it, ans, now); err != nil {
			return "", err
		}
		if ans.Keep {
			return "answered", nil // the mailbox's next sync fetches and stores it
		}
		return "filed", nil
	case external.KindS1:
		clean, err := system1.CheckS1Answer(it, a.Answer)
		if err != nil {
			return "", err
		}
		// System 1's next run (after a sync, or the next /tick) logs it as the payment's decision.
		return "answered", external.SetState(ctx, q, it.ID, external.StateAnswered, clean, "", now)
	case external.KindPDF:
		// The next /tick reads the attachment with this answer through the usual parsers.
		return email.ApplyPDF(ctx, q, it, a.Answer, now)
	case external.KindDoc:
		// The next /tick files the document with this kind and reading.
		return email.ApplyDoc(ctx, q, nil, it, a.Answer, now)
	}
	return "", fmt.Errorf("%w: unknown kind %q", external.ErrInvalid, it.Kind)
}

// externalRelease hands everything still waiting back to the models and closes the run's external
// processing: new old items go to the models too.
func (s *Server) externalRelease(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	now := s.now()
	hh := c.HouseholdID
	if _, err := tx.Exec(ctx, `UPDATE backfill_run SET released_at = $2 WHERE household_id = $1 AND processing = 'external'
		AND released_at IS NULL`, hh, now); err != nil {
		return 0, nil, err
	}
	// SMS: back to the fallback's queue.
	if _, err := tx.Exec(ctx, `UPDATE parse_attempt pa SET state = 'pending', updated_at = $2
		FROM external_item x WHERE x.household_id = $1 AND x.kind = 'sms_parse' AND x.state = 'pending'
		  AND pa.raw_event_id = substring(x.subject from 11)::bigint AND pa.state = 'external'`, hh, now); err != nil {
		return 0, nil, err
	}
	tag, err := tx.Exec(ctx, `UPDATE external_item SET state = 'released' WHERE household_id = $1 AND state = 'pending'`, hh)
	if err != nil {
		return 0, nil, err
	}
	// Mailboxes bring the released mail back on their next sync.
	if _, err := tx.Exec(ctx, `UPDATE job SET next_run_at = $2 WHERE household_id = $1 AND kind = 'gmail_sync' AND next_run_at > $2`,
		hh, now); err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"released": tag.RowsAffected()}, nil
}

// externalHold puts the newest backfill run's model work on the backfill processor (a run started
// with processing "model", or one released earlier).
func (s *Server) externalHold(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	tag, err := tx.Exec(ctx, `UPDATE backfill_run SET processing = 'external', released_at = NULL
		WHERE id = (SELECT max(id) FROM backfill_run WHERE household_id = $1)`, c.HouseholdID)
	if err != nil {
		return 0, nil, err
	}
	if tag.RowsAffected() == 0 {
		return 0, nil, apiErr{404, "no backfill run yet"}
	}
	lane, err := external.Open(ctx, tx, c.HouseholdID)
	return 200, map[string]any{"open_run": lane}, err
}
