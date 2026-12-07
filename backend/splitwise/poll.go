package splitwise

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Poll is the tick job for one member: finish a link they left waiting in the browser (when l is
// set), skip a connection that isn't active, else sync and check balances. A grant Composio has
// lost marks the connection expired and asks the member, once, to link again.
func Poll(ctx context.Context, sys *pgxpool.Pool, l *Linker, newAPI func(Connection) (API, error), memberID int64, now time.Time) (map[string]any, error) {
	var conn Connection
	load := func() error {
		return db.InTx(ctx, sys, func(tx pgx.Tx) (err error) {
			conn, err = GetConnection(ctx, tx, memberID)
			return
		})
	}
	if err := load(); err != nil {
		return nil, err
	}
	if conn.PendingAccountID != "" && l != nil {
		if _, err := l.Check(ctx, memberID); err != nil {
			return nil, err
		}
		if err := load(); err != nil {
			return nil, err
		}
	}
	if conn.Status != StatusActive {
		return map[string]any{"skipped": conn.Status}, nil
	}
	api, err := newAPI(conn)
	if err != nil {
		return nil, err
	}
	var res SyncResult
	var mm []Mismatch
	err = db.InTx(ctx, sys, func(tx pgx.Tx) (err error) {
		if res, err = Sync(ctx, tx, conn, api, now); err != nil {
			return err
		}
		mm, err = CheckBalances(ctx, tx, conn, api)
		return
	})
	if errors.Is(err, ErrRelink) {
		if xerr := db.InTx(ctx, sys, func(tx pgx.Tx) error { return Expire(ctx, tx, conn, err.Error()) }); xerr != nil {
			return nil, xerr
		}
		return map[string]any{"expired": err.Error()}, nil
	}
	out := map[string]any{"sync": res, "mismatches": len(mm)}
	if err != nil {
		return out, err
	}
	// Groups and friends for the split question: a failure leaves the old list.
	if n, cerr := RefreshContacts(ctx, sys, conn, api, now); cerr != nil {
		out["contacts_error"] = cerr.Error()
	} else if n > 0 {
		out["contacts"] = n
	}
	return out, nil
}
