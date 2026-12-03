package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/oblig"
)

// Obligations (P4): money the household expects to move later. Reads run under row-level security
// (obligation_visible: the member's own and the household's unassigned ones). Writes are checked
// under RLS first (the caller can see the obligation, the entry, the account), then done on the
// system pool, since money_app may only read obligations.
func (s *Server) obligationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /obligations", s.member(s.listObligations))
	mux.HandleFunc("POST /obligations", s.openObligation)
	mux.HandleFunc("POST /obligations/{id}/close", s.closeObligation)
	mux.HandleFunc("POST /obligations/{id}/cancel", s.cancelObligation)
}

type obligationOut struct {
	ID           int64           `json:"id"`
	MemberID     *int64          `json:"member_id"`
	Kind         string          `json:"kind"`
	Title        string          `json:"title"`
	Expected     *int64          `json:"expected_paise"`
	DueFrom      *string         `json:"due_from"`
	DueBy        *string         `json:"due_by"`
	Counterparty *string         `json:"counterparty"`
	Matcher      json.RawMessage `json:"matcher"`
	Status       string          `json:"status"`
	Escalation   json.RawMessage `json:"escalation"`
	OpenedBy     string          `json:"opened_by"`
	CreatedAt    time.Time       `json:"created_at"`
	ClosedAt     *time.Time      `json:"closed_at"`
	Matches      json.RawMessage `json:"matches"`
}

func (s *Server) listObligations(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	status, kind := r.URL.Query().Get("status"), r.URL.Query().Get("kind")
	rows, err := tx.Query(ctx, `SELECT o.id, o.member_id, o.kind, o.title, o.expected_paise, o.due_from::text, o.due_by::text,
		  o.counterparty, o.matcher, o.status, o.escalation, o.opened_by, o.created_at, o.closed_at,
		  COALESCE((SELECT json_agg(json_build_object('entry_id', m.entry_id, 'score', m.score, 'matched_by', m.matched_by,
		    'created_at', m.created_at) ORDER BY m.id) FROM obligation_match m WHERE m.obligation_id = o.id), '[]')
		FROM obligation o
		WHERE ($1 = '' AND o.status IN ('open','escalated') OR $1 = 'all' OR o.status = $1)
		  AND ($2 = '' OR o.kind = $2)
		ORDER BY o.due_by NULLS LAST, o.id LIMIT 500`, status, kind)
	if err != nil {
		return 0, nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[obligationOut])
	if list == nil {
		list = []obligationOut{}
	}
	return 200, map[string]any{"obligations": list}, err
}

// signed authenticates a phone request outside the member()/system() wrappers.
func (s *Server) signed(w http.ResponseWriter, r *http.Request) (auth.Caller, bool) {
	c, err := auth.Device(r.Context(), s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return c, false
	}
	return c, true
}

func parseDay(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, bad("dates are YYYY-MM-DD")
	}
	return &t, nil
}

// openObligation: a member opens a refund, reimbursement or return window by hand.
func (s *Server) openObligation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.signed(w, r)
	if !ok {
		return
	}
	var req struct {
		Kind          string `json:"kind"`
		Title         string `json:"title"`
		Counterparty  string `json:"counterparty"`
		ExpectedPaise *int64 `json:"expected_paise"`
		DueFrom       string `json:"due_from"`
		DueBy         string `json:"due_by"`
		RegistryID    *int64 `json:"registry_id"` // the account the money should arrive in (optional)
		Reference     string `json:"reference"`
		ContextID     *int64 `json:"context_id"`
		ClientRef     string `json:"client_ref"` // makes a retried request idempotent
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	switch req.Kind {
	case oblig.Refund, oblig.Reimbursement, oblig.ReturnWindow:
	default:
		s.fail(w, bad("kind must be refund, reimbursement or return_window"))
		return
	}
	if req.ExpectedPaise != nil && *req.ExpectedPaise <= 0 {
		s.fail(w, bad("expected_paise must be positive"))
		return
	}
	from, err := parseDay(req.DueFrom)
	if err == nil && req.DueBy == "" && req.Kind == oblig.ReturnWindow {
		err = bad("a return window needs due_by")
	}
	var by *time.Time
	if err == nil {
		by, err = parseDay(req.DueBy)
	}
	if err == nil && from != nil && by != nil && by.Before(*from) {
		err = bad("due_by is before due_from")
	}
	if err == nil && strings.TrimSpace(req.Title) == "" && strings.TrimSpace(req.Counterparty) == "" {
		err = bad("title or counterparty is required")
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if req.RegistryID != nil || req.ContextID != nil {
		err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
			if req.RegistryID != nil {
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT can_see_registry($1)`, *req.RegistryID).Scan(&ok); err != nil {
					return err
				}
				if !ok {
					return bad("account not found")
				}
			}
			if req.ContextID != nil {
				var n int
				tx.QueryRow(ctx, `SELECT count(*) FROM context WHERE id = $1`, *req.ContextID).Scan(&n)
				if n == 0 {
					return bad("context not found")
				}
			}
			return nil
		})
		if err != nil {
			s.fail(w, err)
			return
		}
	}
	m := oblig.Matcher{CounterpartyWords: oblig.Words(req.Counterparty), Reference: req.Reference, RegistryID: req.RegistryID}
	if req.Kind != oblig.ReturnWindow {
		m.Direction, m.OpenEnded = "credit", true
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = strings.ReplaceAll(req.Kind, "_", " ") + ": " + req.Counterparty
	}
	key := ""
	if req.ClientRef != "" {
		key = fmt.Sprintf("user:%d:%s", c.MemberID, req.ClientRef)
	}
	member := c.MemberID
	var id int64
	var isNew bool
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		id, isNew, err = oblig.Open(ctx, tx, oblig.Obligation{HouseholdID: c.HouseholdID, MemberID: &member, Kind: req.Kind,
			Title: title, ExpectedPaise: req.ExpectedPaise, DueFrom: from, DueBy: by, Counterparty: strings.TrimSpace(req.Counterparty),
			ContextID: req.ContextID, Matcher: m.Map(), OpenedBy: "user", DedupeKey: key})
		return
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	status := 201
	if !isNew {
		status = 200
	}
	writeJSON(w, status, map[string]any{"id": id, "new": isNew})
}

// writable checks, as the member, that the obligation is visible and theirs to settle: their own,
// or (for the admin) one assigned to nobody. It returns its status.
func writable(ctx context.Context, tx pgx.Tx, id int64) (string, error) {
	var member *int64
	var status string
	var me int64
	var admin bool
	err := tx.QueryRow(ctx, `SELECT o.member_id, o.status, app_member(), app_is_admin() FROM obligation o WHERE o.id = $1`, id).
		Scan(&member, &status, &me, &admin)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", apiErr{404, "not found"}
	}
	if err != nil {
		return "", err
	}
	if (member == nil && !admin) || (member != nil && *member != me) {
		return "", apiErr{403, "not allowed"}
	}
	if status != "open" && status != "escalated" {
		return status, apiErr{409, "obligation is " + status}
	}
	return status, nil
}

// closeObligation settles an obligation by hand with a ledger entry the member can see.
func (s *Server) closeObligation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.signed(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var req struct {
		EntryID int64 `json:"entry_id"`
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		if _, err := writable(ctx, tx, id); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM journal_entry WHERE id = $1`, req.EntryID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return apiErr{404, "entry not found"}
		}
		return nil
	})
	if err == nil {
		err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
			return oblig.Close(ctx, tx, c.HouseholdID, id, req.EntryID, s.now())
		})
	}
	switch {
	case errors.Is(err, oblig.ErrClosed):
		err = apiErr{409, "the obligation or the entry is already settled"}
	case errors.Is(err, oblig.ErrNotFound):
		err = apiErr{404, "not found"}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "entry_id": req.EntryID})
}

// cancelObligation: the money is no longer expected.
func (s *Server) cancelObligation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, ok := s.signed(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		_, err := writable(ctx, tx, id)
		return err
	})
	if err == nil {
		err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) error { return oblig.Cancel(ctx, tx, c.HouseholdID, id) })
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "status": "cancelled"})
}
