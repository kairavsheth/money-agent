// Package migrate applies schema.sql and migrations/NNN_*.sql once each, in order.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	moneyagent "github.com/kairavsheth/money-agent"
)

type file struct{ name, sql string }

func files() ([]file, error) {
	out := []file{{"000_schema.sql", moneyagent.SchemaSQL}}
	names, err := fs.Glob(moneyagent.Migrations, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, n := range names {
		b, err := fs.ReadFile(moneyagent.Migrations, n)
		if err != nil {
			return nil, err
		}
		out = append(out, file{n[len("migrations/"):], string(b)})
	}
	return out, nil
}

// Up applies every migration not yet recorded. It must run as the role that owns the schema.
// A file that was changed after it was applied is an error: add a new migration instead.
func Up(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name TEXT PRIMARY KEY, sha256 TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	// One migrator at a time.
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(7212026)`); err != nil {
		return nil, err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock(7212026)`)

	fs, err := files()
	if err != nil {
		return nil, err
	}
	var applied []string
	for _, f := range fs {
		sum := sha256.Sum256([]byte(f.sql))
		h := hex.EncodeToString(sum[:])
		var have string
		err := conn.QueryRow(ctx, `SELECT sha256 FROM schema_migrations WHERE name = $1`, f.name).Scan(&have)
		if err == nil {
			if have != h {
				return applied, fmt.Errorf("migration %s changed after it was applied; add a new migration instead", f.name)
			}
			continue
		}
		if err != pgx.ErrNoRows {
			return applied, err
		}
		// Each file carries its own BEGIN/COMMIT; executed with the simple protocol.
		if _, err := conn.Exec(ctx, f.sql); err != nil {
			return applied, fmt.Errorf("%s: %w", f.name, err)
		}
		if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations (name, sha256) VALUES ($1, $2)`, f.name, h); err != nil {
			return applied, err
		}
		applied = append(applied, f.name)
	}
	return applied, nil
}
