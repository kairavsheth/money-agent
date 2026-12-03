// Package testdb gives tests a fresh, migrated database. Tests that need Postgres are skipped
// unless TEST_DATABASE_URL points at a server where that user may create databases and roles.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/migrate"
)

// AppRole is the login role tests use for member connections. It belongs to money_app and is
// not a superuser, so row-level security applies to it.
const AppRole = "money_app_test"

type DB struct {
	Sys *pgxpool.Pool // owner: no RLS
	App *pgxpool.Pool // money_app member: RLS applies
	DSN string
}

func New(t *testing.T) *DB {
	t.Helper()
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	// Roles are cluster-wide and test packages run in parallel: serialise setup on the admin database.
	if _, err := admin.Exec(ctx, `SELECT pg_advisory_lock(4242)`); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, `SELECT pg_advisory_unlock(4242)`)
	b := make([]byte, 6)
	rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	cfg, _ := pgx.ParseConfig(base)
	cfg.Database = name
	dsn := cfg.ConnString()
	sysCfg, _ := pgxpool.ParseConfig(base)
	sysCfg.ConnConfig.Database = name
	sys, err := pgxpool.NewWithConfig(ctx, sysCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Up(ctx, sys); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Exec(ctx, `DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '`+AppRole+`') THEN
		  CREATE ROLE `+AppRole+` LOGIN PASSWORD 'test' IN ROLE money_app;
		END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	appCfg, _ := pgxpool.ParseConfig(base)
	appCfg.ConnConfig.Database = name
	appCfg.ConnConfig.User = AppRole
	appCfg.ConnConfig.Password = "test"
	app, err := pgxpool.NewWithConfig(ctx, appCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		app.Close()
		sys.Close()
		c, err := pgx.Connect(context.Background(), base)
		if err == nil {
			c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
			c.Close(context.Background())
		}
	})
	return &DB{Sys: sys, App: app, DSN: dsn}
}
