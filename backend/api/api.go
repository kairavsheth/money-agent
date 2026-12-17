// Package api is the HTTPS surface of the backend (see AGENTS.md, "API between phone and backend").
// Phone requests are signed with the device key and run under row-level security as that member;
// /tick is called by Cloud Scheduler with an OIDC token. All amounts are integer paise.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/kairavsheth/money-agent/backend/kin"
	"github.com/kairavsheth/money-agent/backend/telemetry"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/system1"
	"github.com/kairavsheth/money-agent/backend/tick"
)

type Server struct {
	Sys       *pgxpool.Pool // owner role: device lookup, registration, /tick
	App       *pgxpool.Pool // money_app login role: every member request
	Scheduler interface {
		Verify(ctx context.Context, r *http.Request) error
	}
	Tick *tick.Runner
	// SecretsKey opens member_secret, for statement passwords; nil leaves only a password sent with
	// the upload.
	SecretsKey []byte
	Docling    *statement.Docling // nil: no fallback for PDFs whose text layer misreads
	// Email stores the money mail the Gmail sync keeps; nil turns attachment retries off.
	Email *email.Intake
	// Gmail links, edits and removes the household's mailboxes (/gmail/...); nil answers 503.
	Gmail *gmail.Linker
	// Dictation reads what members say (POST /dictation); nil: deterministic only, no audio kept.
	Dictation *dictation.Service
	// SplitwiseLink links members' Splitwise through Composio (POST/GET/DELETE /splitwise/link); nil
	// answers 503.
	SplitwiseLink *splitwise.Linker
	// Agent answers Ask and card replies (POST /ask, /agent/...); nil: no model, Ask falls back to
	// dictation's fixed questions.
	Agent *agent.Agent
	// AppFiles holds the Android app's releases (/app/...); nil answers 404.
	AppFiles AppFiles
	// System1 decides chips, look-alike groups and card order ahead of time (backend/system1); nil
	// or without models: the rules decide.
	System1 *system1.Engine
	Now     func() time.Time
	Log     *slog.Logger
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Cloud Run's front end answers /healthz itself on run.app URLs, so /health is the one to probe
	// from outside; /healthz stays for local runs.
	health := func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) }
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("GET /healthz", health)
	mux.HandleFunc("POST /devices/register", s.register)
	mux.HandleFunc("POST /household/invite", s.member(s.invite))
	mux.HandleFunc("GET /members", s.member(s.members))
	mux.HandleFunc("GET /accounts", s.member(s.listAccounts))
	mux.HandleFunc("POST /accounts", s.member(s.createAccount))
	mux.HandleFunc("POST /accounts/{id}/access", s.member(s.setAccess))
	mux.HandleFunc("PUT /accounts/{id}/policies", s.member(s.setPolicy))
	mux.HandleFunc("POST /statements", s.importStatement)
	mux.HandleFunc("GET /inbox", s.member(s.inbox))
	mux.HandleFunc("GET /balances", s.member(s.balances))
	mux.HandleFunc("POST /events", s.system(s.events))
	mux.HandleFunc("POST /proposals/group/file", s.system(s.fileGroup))
	mux.HandleFunc("POST /proposals/group/split", s.system(s.splitGroup))
	mux.HandleFunc("POST /proposals/group/reply", s.system(s.replyToGroup))
	mux.HandleFunc("POST /answers", s.system(s.answers))
	mux.HandleFunc("GET /proposals", s.system(s.proposals))
	mux.HandleFunc("POST /proposals/{id}/ask", s.system(s.askMember))
	mux.HandleFunc("GET /proposals/{id}/asks", s.system(s.asks))
	mux.HandleFunc("GET /categories", s.system(s.categories))
	mux.HandleFunc("GET /templates", s.system(s.templates))
	mux.HandleFunc("GET /settle/balances", s.system(s.settleBalances))
	mux.HandleFunc("POST /settle/transfers/{id}", s.system(s.answerTransfer))
	mux.HandleFunc("POST /settle/transfers/{id}/reply", s.system(s.replyTransfer))
	mux.HandleFunc("POST /heartbeat", s.system(s.heartbeat))
	mux.HandleFunc("POST /devices/fcm", s.system(s.fcmToken))
	mux.HandleFunc("GET /contacts", s.system(s.listContacts))
	mux.HandleFunc("POST /contacts", s.system(s.linkContacts))
	mux.HandleFunc("POST /tick", s.tick)
	mux.HandleFunc("POST /admin/jobs/{kind}/run", s.runJob)
	mux.HandleFunc("POST /email/attachments/{id}/import", s.importAttachment)
	mux.HandleFunc("POST /email/attachments/{id}/reply", s.replyAttachment)
	s.gmailRoutes(mux)
	s.investRoutes(mux)
	s.taxViewRoutes(mux)
	s.obligationRoutes(mux)
	s.subscriptionRoutes(mux)
	s.staffRoutes(mux)
	s.planRoutes(mux)
	s.contextRoutes(mux)
	s.familyRoutes(mux)
	s.kinRoutes(mux)
	s.foundRoutes(mux)
	s.medicalRoutes(mux)
	s.n3Routes(mux)
	s.allowanceRoutes(mux)
	s.peopleRoutes(mux)
	s.splitwiseRoutes(mux)
	s.homeRoutes(mux)
	s.sourceRoutes(mux)
	s.pageRoutes(mux)
	s.txnRoutes(mux)
	s.splitRoutes(mux)
	s.accountRoutes(mux)
	s.agentRoutes(mux)
	s.reviewRoutes(mux)
	s.spendingRoutes(mux)
	s.categoryRoutes(mux)
	s.backfillRoutes(mux)
	s.externalRoutes(mux)
	s.appRoutes(mux)
	s.detailsRoutes(mux)
	s.telemetryRoutes(mux)
	publicRoutes(mux)
	return telemetry.Middleware(mux)
}

type apiErr struct {
	status int
	msg    string
}

func (e apiErr) Error() string { return e.msg }

func bad(msg string) error { return apiErr{400, msg} }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	// The telemetry middleware reports 4xx and 5xx answers with the error behind them.
	telemetry.Note(w, 0, err)
	var ae apiErr
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &ae):
		writeJSON(w, ae.status, map[string]string{"error": ae.msg})
	case errors.Is(err, auth.ErrUnauthorized):
		writeJSON(w, 401, map[string]string{"error": "unauthorized"})
	case errors.Is(err, household.ErrForbidden), errors.As(err, &pe) && pe.Code == "42501":
		writeJSON(w, 403, map[string]string{"error": "not allowed"})
	case errors.Is(err, household.ErrInvalidInvite), errors.Is(err, household.ErrInvalid), errors.Is(err, ingest.ErrBadStatement), errors.Is(err, kin.ErrInvalid):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, household.ErrConflict):
		writeJSON(w, 409, map[string]string{"error": err.Error()})
	case errors.Is(err, gmail.ErrNotConfigured):
		writeJSON(w, 503, map[string]string{"error": err.Error()})
	case errors.Is(err, gmail.ErrInvalid):
		writeJSON(w, 400, map[string]string{"error": err.Error()})
	case errors.Is(err, ingest.ErrNotVisible), errors.Is(err, pgx.ErrNoRows), errors.Is(err, email.ErrNotFound),
		errors.Is(err, gmail.ErrNotFound), errors.Is(err, household.ErrNotFound):
		writeJSON(w, 404, map[string]string{"error": "not found"})
	default:
		if s.Log != nil {
			s.Log.Error("request failed", "err", err, telemetry.NoCapture)
		}
		writeJSON(w, 500, map[string]string{"error": "internal error"})
	}
}

type memberHandler func(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error)

// member authenticates a signed phone request and runs the handler as that member under RLS.
func (s *Server) member(h memberHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		c, err := auth.Device(ctx, s.Sys, r, s.now())
		if err != nil {
			s.fail(w, err)
			return
		}
		telemetry.Note(w, c.MemberID, nil)
		var status int
		var out any
		ctx, after := withAfter(ctx)
		err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) (err error) {
			status, out, err = h(ctx, tx, c, r)
			return
		})
		if err != nil {
			s.fail(w, err)
			return
		}
		after.run(ctx)
		writeJSON(w, status, out)
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, auth.MaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return bad("invalid JSON: " + err.Error())
	}
	return nil
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, bad("invalid id")
	}
	return id, nil
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InviteCode string  `json:"invite_code"`
		PublicKey  string  `json:"public_key"` // base64: Ed25519 raw key, or P-256 uncompressed point
		KeyAlg     string  `json:"key_alg"`    // "ed25519" (default) or "p256"
		Label      string  `json:"label"`
		FCMToken   *string `json:"fcm_token"`
	}
	if err := decode(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.KeyAlg == "" {
		req.KeyAlg = "ed25519"
	}
	pub, err := base64.StdEncoding.DecodeString(req.PublicKey)
	if err == nil {
		err = auth.CheckKey(req.KeyAlg, pub)
	}
	if err != nil {
		s.fail(w, bad("public_key: "+err.Error()))
		return
	}
	var d household.Device
	err = db.InTx(r.Context(), s.Sys, func(tx pgx.Tx) (err error) {
		d, err = household.RegisterDeviceKey(r.Context(), tx, req.InviteCode, req.KeyAlg, pub, req.Label, req.FCMToken)
		return
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 201, d)
}

func (s *Server) invite(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var req household.InviteRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	code, err := household.CreateInvite(ctx, tx, c.HouseholdID, &c.MemberID, req)
	if err != nil {
		return 0, nil, err
	}
	return 201, map[string]any{"code": code, "expires_in_hours": int(household.InviteTTL.Hours())}, nil
}

func (s *Server) members(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	m, err := household.ListMembers(ctx, tx)
	return 200, map[string]any{"members": m, "me": c.MemberID}, err
}

func (s *Server) listAccounts(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	list, err := household.ListAccounts(ctx, tx)
	if list == nil {
		list = []household.Account{}
	}
	return 200, map[string]any{"accounts": list}, err
}

func (s *Server) createAccount(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var a household.Account
	if err := decode(r, &a); err != nil {
		return 0, nil, err
	}
	out, err := household.CreateAccount(ctx, tx, c.HouseholdID, c.MemberID, a)
	return 201, out, err
}

func (s *Server) setAccess(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var x household.Access
	if err := decode(r, &x); err != nil {
		return 0, nil, err
	}
	if err := household.SetAccess(ctx, tx, id, x); err != nil {
		return 0, nil, err
	}
	a, err := household.GetAccount(ctx, tx, id)
	return 200, a, err
}

func (s *Server) setPolicy(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var p household.Policy
	if err := decode(r, &p); err != nil {
		return 0, nil, err
	}
	if err := household.SetPolicy(ctx, tx, id, p); err != nil {
		return 0, nil, err
	}
	a, err := household.GetAccount(ctx, tx, id)
	return 200, a, err
}

// importStatement takes multipart form fields account_id, optional closing_balance_paise, and the
// statement as "file": a PDF (locked or not), a workbook, an HTML table or any text export. For a
// locked PDF, password_hint carries the email's description of the password (passwords are then
// built from the household's stored details, the caller's first) and password, when given, is
// tried first. The upload is the signed body.
//
// The file is read (pdftotext, maybe docling) before the member transaction opens.
func (s *Server) importStatement(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	req, opt, err := s.statementRequest(ctx, c, r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if req.Statement, err = ingest.ReadStatement(ctx, req.Data, opt); err != nil {
		s.fail(w, err)
		return
	}
	var res ingest.ImportResult
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) (err error) {
		res, err = ingest.ImportStatement(ctx, tx, req)
		return
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	// A card statement's bill (and payments of the last one); the obligations tick retries a failure.
	if err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		_, err := oblig.AfterStatement(ctx, tx, c.HouseholdID, s.now())
		return err
	}); err != nil && s.Log != nil {
		s.Log.Error("card bill after statement import", "err", err)
	}
	writeJSON(w, 201, res)
}

func (s *Server) statementRequest(ctx context.Context, c auth.Caller, r *http.Request) (ingest.ImportRequest, statement.ReadOptions, error) {
	var req ingest.ImportRequest
	opt := statement.ReadOptions{Docling: s.Docling}
	if err := r.ParseMultipartForm(auth.MaxBody); err != nil {
		return req, opt, bad("expected multipart form: " + err.Error())
	}
	reg, err := strconv.ParseInt(r.FormValue("account_id"), 10, 64)
	if err != nil {
		return req, opt, bad("account_id is required")
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		return req, opt, bad("file is required")
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return req, opt, err
	}
	req = ingest.ImportRequest{HouseholdID: c.HouseholdID, MemberID: c.MemberID, RegistryID: reg,
		FileName: fh.Filename, Data: data}
	if cb := r.FormValue("closing_balance_paise"); cb != "" {
		v, err := strconv.ParseInt(cb, 10, 64)
		if err != nil {
			return req, opt, bad("closing_balance_paise must be an integer")
		}
		req.ClosingBalance = &v
	}
	if pw := r.FormValue("password"); pw != "" {
		opt.Passwords = append(opt.Passwords, pw)
	}
	if statement.IsPDF(data) && s.SecretsKey != nil {
		ids, err := secrets.Household(ctx, s.Sys, s.SecretsKey, c.HouseholdID, c.MemberID)
		if err != nil {
			return req, opt, err
		}
		opt.Passwords = append(opt.Passwords, secrets.Passwords(r.FormValue("password_hint"), ids...)...)
	}
	return req, opt, nil
}

func (s *Server) inbox(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	type item struct {
		ID        int64           `json:"id"`
		Kind      string          `json:"kind"`
		Title     string          `json:"title"`
		Payload   json.RawMessage `json:"payload"`
		Status    string          `json:"status"`
		CreatedAt time.Time       `json:"created_at"`
	}
	rows, err := tx.Query(ctx, `SELECT id, kind, title, payload, status, created_at FROM inbox_item
		WHERE status = 'open' ORDER BY created_at DESC, id DESC LIMIT 200`)
	if err != nil {
		return 0, nil, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[item])
	if items == nil {
		items = []item{}
	}
	return 200, map[string]any{"items": items}, err
}

// balances: P0 returns each Splitwise person balance (positive: they owe you). Balances between
// household members arrive with attribution in P3.
func (s *Server) balances(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	type person struct {
		SplitwiseUserID int64  `json:"splitwise_user_id"`
		Name            string `json:"name"`
		BalancePaise    int64  `json:"balance_paise"`
	}
	rows, err := tx.Query(ctx, `SELECT sp.splitwise_user_id, sp.name, COALESCE(SUM(p.amount_paise), 0)::bigint
		FROM splitwise_person sp LEFT JOIN posting p ON p.account_id = sp.account_id
		WHERE sp.member_id = $1 GROUP BY 1, 2 ORDER BY 2`, c.MemberID)
	if err != nil {
		return 0, nil, err
	}
	ps, err := pgx.CollectRows(rows, pgx.RowToStructByPos[person])
	if ps == nil {
		ps = []person{}
	}
	return 200, map[string]any{"splitwise": ps, "members": []any{}}, err
}

func (s *Server) tick(w http.ResponseWriter, r *http.Request) {
	if s.Scheduler == nil {
		s.fail(w, auth.ErrUnauthorized)
		return
	}
	if err := s.Scheduler.Verify(r.Context(), r); err != nil {
		if s.Log != nil {
			s.Log.Warn("tick rejected", "err", err)
		}
		s.fail(w, auth.ErrUnauthorized)
		return
	}
	res, err := s.Tick.Run(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	if res == nil {
		res = []tick.JobResult{}
	}
	writeJSON(w, 200, map[string]any{"jobs": res})
}
