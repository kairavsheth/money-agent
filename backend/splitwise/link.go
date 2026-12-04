package splitwise

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Linker lets each member link their own Splitwise through the deployment's Composio project
// (Composio-managed OAuth): StartLink hands back the consent URL, Check finishes the link once
// Composio says the account is ACTIVE, Unlink removes it. Calls to Composio happen outside any
// database transaction.
type Linker struct {
	Sys      *pgxpool.Pool
	Composio *Composio // nil: linking is not configured (Check still reports the stored state)
	Now      func() time.Time
}

var (
	// ErrNotConfigured: COMPOSIO_API_KEY or COMPOSIO_SPLITWISE_AUTH_CONFIG_ID is not set.
	ErrNotConfigured = errors.New("splitwise linking is not configured: set COMPOSIO_API_KEY and COMPOSIO_SPLITWISE_AUTH_CONFIG_ID")
	// ErrNotLinked: the member has no Splitwise connection.
	ErrNotLinked = errors.New("splitwise is not linked")
)

// LinkState is what the member sees about their Splitwise link.
type LinkState struct {
	// Status: none, pending (never linked), active, expired (link again) or revoked (unlinked).
	Status   string `json:"status"`
	Provider string `json:"provider,omitempty"`
	// Linking: a link is waiting for the member to finish in the browser (URL, when just started).
	Linking         bool       `json:"linking"`
	URL             string     `json:"url,omitempty"`
	SplitwiseUserID int64      `json:"splitwise_user_id,omitempty"`
	SplitwiseUser   string     `json:"splitwise_user,omitempty"`
	Reason          string     `json:"reason,omitempty"` // why it expired or why the last link failed
	LinkedAt        *time.Time `json:"linked_at,omitempty"`
	LastSyncedAt    *time.Time `json:"last_synced_at,omitempty"`
}

func (l *Linker) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// State reads the member's link from the database only.
func (l *Linker) State(ctx context.Context, memberID int64) (LinkState, error) {
	var st LinkState
	var pending, name, reason *string
	var uid *int64
	err := l.Sys.QueryRow(ctx, `SELECT status, provider, pending_account_id, splitwise_user_id, splitwise_user_name,
			status_reason, linked_at, last_synced_at
		FROM splitwise_connection WHERE member_id = $1`, memberID).
		Scan(&st.Status, &st.Provider, &pending, &uid, &name, &reason, &st.LinkedAt, &st.LastSyncedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return LinkState{Status: "none"}, nil
	}
	if err != nil {
		return st, err
	}
	st.Linking = pending != nil
	if uid != nil {
		st.SplitwiseUserID = *uid
	}
	if name != nil {
		st.SplitwiseUser = *name
	}
	if reason != nil {
		st.Reason = *reason
	}
	return st, nil
}

// StartLink begins linking the member's Splitwise and returns the consent URL to open. An earlier
// unfinished link is dropped. A working link keeps syncing until the new one is ACTIVE; an expired
// or unlinked account is deleted at Composio straight away.
func (l *Linker) StartLink(ctx context.Context, householdID, memberID int64) (LinkState, error) {
	if l.Composio == nil {
		return LinkState{}, ErrNotConfigured
	}
	var old *Connection
	if c, err := GetConnection(ctx, l.Sys, memberID); err == nil {
		if c.HouseholdID != householdID {
			return LinkState{}, fmt.Errorf("member %d is not in household %d", memberID, householdID)
		}
		old = &c
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return LinkState{}, err
	}
	userID := ComposioUserID(householdID, memberID)
	acc, err := l.Composio.Link(ctx, userID)
	if err != nil {
		return LinkState{}, err
	}
	var stale []string
	if old != nil {
		if old.PendingAccountID != "" {
			stale = append(stale, old.PendingAccountID)
		}
		if old.ComposioAccountID != "" && old.Status != StatusActive {
			stale = append(stale, old.ComposioAccountID)
		}
	}
	err = db.InTx(ctx, l.Sys, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO splitwise_connection (household_id, member_id, provider, status,
				composio_user_id, pending_account_id)
			VALUES ($1, $2, 'composio', 'pending', $3, $4) ON CONFLICT (member_id) DO UPDATE
			SET composio_user_id = EXCLUDED.composio_user_id, pending_account_id = EXCLUDED.pending_account_id,
				status_reason = NULL,
				composio_account_id = CASE WHEN splitwise_connection.status = 'active'
					THEN splitwise_connection.composio_account_id END`,
			householdID, memberID, userID, acc.ID)
		return err
	})
	if err != nil {
		l.Composio.Delete(ctx, acc.ID) // best effort: nothing points at it
		return LinkState{}, err
	}
	for _, id := range stale {
		l.Composio.Delete(ctx, id) // best effort: a leftover account holds no data of ours
	}
	st, err := l.State(ctx, memberID)
	st.URL = acc.RedirectURL
	return st, err
}

// Check brings the member's link up to date with Composio: a waiting link that turned ACTIVE is
// finished (the Splitwise user is read and the connection goes active), one that failed is dropped,
// and an active Composio link whose account stopped working is marked expired. When Composio can't
// be reached the stored state is returned.
func (l *Linker) Check(ctx context.Context, memberID int64) (LinkState, error) {
	c, err := GetConnection(ctx, l.Sys, memberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LinkState{Status: "none"}, nil
	}
	if err != nil {
		return LinkState{}, err
	}
	if l.Composio != nil {
		if c.PendingAccountID != "" {
			if err := l.finish(ctx, c); err != nil {
				return LinkState{}, err
			}
		} else if c.Provider == ProviderComposio && c.Status == StatusActive && c.ComposioAccountID != "" {
			if acc, err := l.Composio.Account(ctx, c.ComposioAccountID); err == nil && !acc.Active() && !acc.Waiting() {
				if err := Expire(ctx, l.Sys, c, fmt.Sprintf("Composio says the connected account is %s %s", acc.Status, acc.StatusReason)); err != nil {
					return LinkState{}, err
				}
			}
		}
	}
	return l.State(ctx, memberID)
}

// CheckAccount runs Check for whichever member is linking this connected account (the callback
// page). An unknown id is ignored.
func (l *Linker) CheckAccount(ctx context.Context, accountID string) error {
	var member int64
	err := l.Sys.QueryRow(ctx, `SELECT member_id FROM splitwise_connection WHERE pending_account_id = $1`, accountID).Scan(&member)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = l.Check(ctx, member)
	return err
}

// finish looks at a waiting link and completes or drops it.
func (l *Linker) finish(ctx context.Context, c Connection) error {
	pending := c.PendingAccountID
	acc, err := l.Composio.Account(ctx, pending)
	if err != nil {
		return nil // try again later; the stored state stands
	}
	if acc.Waiting() {
		return nil
	}
	if !acc.Active() {
		_, err := l.Sys.Exec(ctx, `UPDATE splitwise_connection SET pending_account_id = NULL, status_reason = $3
			WHERE member_id = $1 AND pending_account_id = $2`, c.MemberID, pending,
			fmt.Sprintf("linking failed: Composio says %s %s", acc.Status, acc.StatusReason))
		if err == nil {
			l.Composio.Delete(ctx, pending)
		}
		return err
	}
	u, err := l.Composio.API(c.ComposioUserID, pending).CurrentUser(ctx)
	if err != nil {
		return nil // Composio says ACTIVE but the toolkit didn't answer: try again on the next check
	}
	if c.SplitwiseUserID != 0 && u.ID != c.SplitwiseUserID {
		// Another Splitwise account would mix two people's expenses under this member's ledger.
		_, err := l.Sys.Exec(ctx, `UPDATE splitwise_connection SET pending_account_id = NULL, status_reason = $3
			WHERE member_id = $1 AND pending_account_id = $2`, c.MemberID, pending,
			fmt.Sprintf("linking failed: that is Splitwise user %d (%s), but this member synced Splitwise user %d before; sign in to Splitwise as that user",
				u.ID, u.Name(), c.SplitwiseUserID))
		if err == nil {
			l.Composio.Delete(ctx, pending)
		}
		return err
	}
	var won bool
	err = db.InTx(ctx, l.Sys, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE splitwise_connection SET provider = 'composio', status = 'active',
				composio_account_id = pending_account_id, pending_account_id = NULL, splitwise_user_id = $3,
				splitwise_user_name = $4, status_reason = NULL, linked_at = $5, unlinked_at = NULL
			WHERE member_id = $1 AND pending_account_id = $2`, c.MemberID, pending, u.ID, u.Name(), l.now())
		if err != nil {
			return err
		}
		if won = tag.RowsAffected() == 1; !won {
			return nil // finished by a concurrent check
		}
		return resolveRelink(ctx, tx, c.MemberID)
	})
	if err != nil {
		return err
	}
	if won && c.ComposioAccountID != "" && c.ComposioAccountID != pending {
		l.Composio.Delete(ctx, c.ComposioAccountID) // the account this link replaces
	}
	return nil
}

// Unlink deletes the member's connected account(s) at Composio and stops syncing. The connection row,
// the sync cursor and everything synced stay (the ledger is append-only); linking again resumes.
func (l *Linker) Unlink(ctx context.Context, memberID int64) (LinkState, error) {
	c, err := GetConnection(ctx, l.Sys, memberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return LinkState{}, ErrNotLinked
	}
	if err != nil {
		return LinkState{}, err
	}
	for _, id := range []string{c.PendingAccountID, c.ComposioAccountID} {
		if id == "" {
			continue
		}
		if l.Composio == nil {
			return LinkState{}, ErrNotConfigured
		}
		if err := l.Composio.Delete(ctx, id); err != nil {
			return LinkState{}, err
		}
	}
	err = db.InTx(ctx, l.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE splitwise_connection SET status = 'revoked', composio_account_id = NULL,
				pending_account_id = NULL, status_reason = NULL, unlinked_at = $2
			WHERE member_id = $1`, memberID, l.now()); err != nil {
			return err
		}
		return resolveRelink(ctx, tx, memberID)
	})
	if err != nil {
		return LinkState{}, err
	}
	return l.State(ctx, memberID)
}
