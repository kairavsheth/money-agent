// Package config reads the service's environment. Secrets arrive as environment variables mapped
// from Secret Manager by Cloud Run; nothing secret is in the repository.
package config

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/backup"
	"github.com/kairavsheth/money-agent/backend/books"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/secrets"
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
	r := &tick.Runner{
		Sys: sys, App: app, Store: storage.FromEnv(), Checker: books.Checker{Command: cmd},
		SysDSN: e.DatabaseURL, Splitwise: tick.SplitwiseFromEnv(os.Getenv("SPLITWISE_BASE_URL")),
	}
	if rt, err := router.FromEnv(os.Getenv, sys, log); err != nil {
		log.Error("model router not configured", "err", err)
	} else if len(rt.Providers) > 0 {
		r.Shadows = func(ctx context.Context, deadline time.Time) (any, error) {
			return rt.RunShadows(ctx, 50, deadline)
		}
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

// Docling reads DOCLING_URL (see statement.DoclingFromEnv).
func Docling() *statement.Docling { return statement.DoclingFromEnv(os.Getenv) }
