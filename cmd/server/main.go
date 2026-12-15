// Command server is the Cloud Run service.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/config"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/migrate"
	"github.com/kairavsheth/money-agent/backend/system1"
	"github.com/kairavsheth/money-agent/backend/telemetry"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if keys, err := config.LoadBundle(); err != nil {
		log.Error("bundled env", "err", err)
		os.Exit(1)
	} else if len(keys) > 0 {
		log.Info("bundled env loaded", "keys", keys)
	}
	// PostHog: usage, errors and AI call metrics; off unless POSTHOG_API_KEY is set.
	if tc := telemetry.FromEnv(); tc != nil {
		telemetry.Init(tc)
		log = slog.New(telemetry.Handler(log.Handler()))
		log.Info("telemetry on", "host", tc.Host)
	}
	slog.SetDefault(log)
	env := config.FromEnv()
	sys, app, err := env.Pools(ctx)
	if err != nil {
		log.Error("database", "err", err)
		os.Exit(1)
	}
	if app == nil {
		log.Error("APP_DATABASE_URL is not set: member requests must run under row-level security")
		os.Exit(1)
	}
	if os.Getenv("MIGRATE_ON_START") == "1" {
		applied, err := migrate.Up(ctx, sys)
		if err != nil {
			log.Error("migrate", "err", err)
			os.Exit(1)
		}
		log.Info("migrations applied", "files", applied)
	}
	skey, err := config.SecretsKey()
	if err != nil {
		log.Error("secrets", "err", err)
		os.Exit(1)
	}
	if skey == nil {
		log.Warn("SECRETS_KEY is not set: locked PDF statements open only with a password sent with them")
	}
	runner := config.Runner(env, sys, app, log)
	gm := config.Gmail(sys, skey)
	if !gm.Configured() {
		log.Warn("GOOGLE_OAUTH_CLIENT_ID, GOOGLE_OAUTH_CLIENT_SECRET, GOOGLE_OAUTH_REDIRECT_URL or SECRETS_KEY is not set: mailboxes can't be linked")
	}
	s := &api.Server{
		Email: runner.Email, Gmail: gm,
		SecretsKey: skey, Docling: config.Docling(),
		Sys: sys, App: app, Log: log,
		Scheduler:     auth.SchedulerVerifier{Audience: os.Getenv("TICK_AUDIENCE"), ServiceAccount: os.Getenv("SCHEDULER_SA_EMAIL")},
		Tick:          runner,
		SplitwiseLink: runner.SplitwiseLink,
	}
	if files, ok := runner.Store.(api.AppFiles); ok {
		s.AppFiles = files
	}
	s.Dictation = &dictation.Service{Sys: sys, App: app, Store: runner.Store, Log: log}
	if rt, err := config.Router(sys, log); err == nil && len(rt.Providers) > 0 {
		s.Dictation.Models = dictation.RouterModels{R: rt}
		s.Agent = &agent.Agent{Sys: sys, App: app, Models: rt, Log: log}
		// System 1: chips, look-alike groups and card order, decided ahead of time (Clef, then Jev).
		s.System1 = &system1.Engine{Sys: sys, Models: rt, Log: log}
		runner.System1 = s.RunSystem1
	}
	srv := &http.Server{Addr: ":" + env.Port, Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shut)
		telemetry.Flush(shut)
	}()
	log.Info("listening", "port", env.Port)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
