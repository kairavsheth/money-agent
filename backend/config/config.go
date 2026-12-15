// Package config reads the service's environment. Secrets arrive as environment variables mapped
// from Secret Manager by Cloud Run; nothing secret is in the repository.
package config

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/backup"
	"github.com/kairavsheth/money-agent/backend/booking"
	"github.com/kairavsheth/money-agent/backend/books"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/tick"
)

type Env struct {
	DatabaseURL    string // owner role: migrations, system jobs
	AppDatabaseURL string // login role in money_app: member requests
	Port           string
}

func FromEnv() Env {
	e := Env{
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		AppDatabaseURL: os.Getenv("APP_DATABASE_URL"),
		Port:           os.Getenv("PORT"),
	}
	if e.Port == "" {
		e.Port = "8080"
	}
	return e
}

func (e Env) Pools(ctx context.Context) (sys, app *pgxpool.Pool, err error) {
	if e.DatabaseURL == "" {
		return nil, nil, fmt.Errorf("DATABASE_URL is not set")
	}
	if sys, err = db.Open(ctx, e.DatabaseURL); err != nil {
		return
	}
	if e.AppDatabaseURL != "" {
		app, err = db.Open(ctx, e.AppDatabaseURL)
	}
	return
}

// Runner builds the /tick job runner from the environment.
func Runner(e Env, sys, app *pgxpool.Pool, log *slog.Logger) *tick.Runner {
	cmd := strings.Fields(os.Getenv("BEANCHECK_CMD"))
	if len(cmd) == 0 {
		cmd = []string{"python3", "/app/beancheck.py"}
	}
	// Splitwise: each member links their own account through the deployment's Composio project.
	sw := splitwise.ComposioFromEnv(os.Getenv)
	r := &tick.Runner{
		Sys: sys, App: app, Store: storage.FromEnv(), Checker: books.Checker{Command: cmd},
		SysDSN: e.DatabaseURL, Splitwise: tick.SplitwiseFromEnv(os.Getenv("SPLITWISE_BASE_URL"), sw),
		SplitwiseLink: &splitwise.Linker{Sys: sys, Composio: sw},
		AMFIURL:       amfiURL(),
	}
	skey, err := SecretsKey()
	if err != nil {
		log.Error("SECRETS_KEY ignored", "err", err)
	}
	r.Email = Email(sys, app, r.Store, skey, log)
	var triage gmail.Triager
	if rt, err := router.FromEnv(os.Getenv, sys, log); err != nil {
		log.Error("model router not configured", "err", err)
	} else if len(rt.Providers) > 0 {
		triage = &gmail.RouterTriage{R: rt} // what the header rules leave undecided: email_triage
		if r.Email != nil {
			r.Email.Docs = docread.RouterModels{R: rt} // emailed PDFs that aren't statements: pdf_classify, pdf_extract
		}
		r.Shadows = func(ctx context.Context, deadline time.Time) (any, error) {
			return rt.RunShadows(ctx, 50, deadline)
		}
		r.LLM = &router.SMSParser{R: rt}                                                     // unparsed messages: sms_parse (Qwen3, then Haiku)
		r.Bookings = &booking.RouterLLM{R: rt}                                               // booking emails the templates can't read: email_extract
		r.Payouts = &invest.PayoutRouterLLM{R: rt}                                           // broker payout emails the templates can't read: email_extract
		ag := &agent.Agent{Sys: sys, App: app, Models: rt, Log: log, Splitwise: r.Splitwise} // passes after new payments, evenings, Sundays
		r.AgentPasses = func(ctx context.Context, hh int64, until time.Time) (any, error) {
			return ag.RunDue(ctx, hh, until)
		}
	}
	if l := Gmail(sys, skey); l.Configured() && r.Email != nil {
		r.Gmail = &gmail.Syncer{Sys: sys, Google: l.Google, Key: skey, Intake: r.Email, LLM: triage, Log: log}
	}
	if k := os.Getenv("BACKUP_KEY"); k != "" {
		key, err := backup.ParseKey(k)
		if err != nil {
			log.Error("BACKUP_KEY ignored", "err", err)
		} else {
			r.BackupKey = key
		}
	}
	return r
}

// SecretsKey reads SECRETS_KEY, which seals members' statement-password details. Unset is allowed
// (nil): locked PDFs then open only with a password sent alongside them.
func SecretsKey() ([]byte, error) {
	k := os.Getenv("SECRETS_KEY")
	if k == "" {
		return nil, nil
	}
	return secrets.ParseKey(k)
}

// Router builds the model router from the environment (see router.FromEnv).
func Router(sys *pgxpool.Pool, log *slog.Logger) (*router.Router, error) {
	return router.FromEnv(os.Getenv, sys, log)
}

// Gmail builds the mailbox linker from GOOGLE_OAUTH_CLIENT_ID, GOOGLE_OAUTH_CLIENT_SECRET,
// GOOGLE_OAUTH_REDIRECT_URL and GMAIL_BACKFILL_DAYS (how far back a new mailbox is read, default
// 45). Without the client or SECRETS_KEY it reports itself unconfigured.
func Gmail(sys *pgxpool.Pool, secretsKey []byte) *gmail.Linker {
	l := &gmail.Linker{Sys: sys, Google: gmail.GoogleFromEnv(os.Getenv), Key: secretsKey}
	if d, err := strconv.Atoi(strings.TrimSpace(os.Getenv("GMAIL_BACKFILL_DAYS"))); err == nil && d > 0 {
		l.Backfill = time.Duration(d) * 24 * time.Hour
	}
	return l
}

// Email builds the email intake. It shares the runner's store (R2 keeps raw mail and attachments).
func Email(sys, app *pgxpool.Pool, store storage.Store, secretsKey []byte, log *slog.Logger) *email.Intake {
	st, ok := store.(email.Store)
	if !ok || app == nil {
		return nil
	}
	return &email.Intake{Sys: sys, App: app, Store: st, SecretsKey: secretsKey, Docling: Docling(), Log: log}
}

// Docling reads DOCLING_URL (see statement.DoclingFromEnv).
func Docling() *statement.Docling { return statement.DoclingFromEnv(os.Getenv) }

// amfiURL is where fund NAVs come from each night: AMFI_NAV_URL, else AMFI's public file
// (invest.AMFIURL, approved by the owner on 2026-12-04). "off" turns the job off.
func amfiURL() string {
	switch u := os.Getenv("AMFI_NAV_URL"); u {
	case "":
		return invest.AMFIURL
	case "off":
		return ""
	default:
		return u
	}
}
