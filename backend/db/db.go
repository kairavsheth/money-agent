// Package db opens Postgres pools and runs transactions either as the system (the owner role, not
// subject to row-level security) or as one household member (the money_app role, with RLS keyed
// on app.household_id and app.member_id).
package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Q is what ledger and service code needs: a transaction or a pool.
type Q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Open returns a pool that lets Neon's compute sleep: no minimum connections and idle
// connections are closed quickly.
func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.MinConns = 0
	cfg.MaxConns = 4
	cfg.MaxConnIdleTime = 15 * time.Second
	cfg.HealthCheckPeriod = time.Minute
	return pgxpool.NewWithConfig(ctx, cfg)
}

// InTx runs fn in one transaction on the system pool.
func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, fn)
}

// AsMember runs fn in a transaction where row-level security sees exactly what this member may see.
// pool must connect as a login role that belongs to money_app (never the owner role).
func AsMember(ctx context.Context, pool *pgxpool.Pool, householdID, memberID int64, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`SELECT set_config('app.household_id', $1, true), set_config('app.member_id', $2, true)`,
			fmt.Sprint(householdID), fmt.Sprint(memberID)); err != nil {
			return err
		}
		return fn(tx)
	})
}

// OpenFamily lets the rest of an AsMember transaction read every payment in the household
// (migration 450: permissive SELECT policies keyed on app.open_family). Writes keep the member's
// own policies. Only the payment page, its sources and History's Family view use it: the other
// screens rely on row-level security to mean "mine" (Kairav, 2026-12-16: open, but no clutter).
func OpenFamily(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT set_config('app.open_family', 'on', true)`)
	return err
}

// NextID reserves an id from a table's sequence. Inserts under RLS use it instead of RETURNING,
// because a row that is visible only through a policy helper is not visible to that helper inside
// the same statement.
func NextID(ctx context.Context, q Q, table string) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence($1, 'id'))`, table).Scan(&id)
	return id, err
}
