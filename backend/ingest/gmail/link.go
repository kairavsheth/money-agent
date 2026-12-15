package gmail

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/secrets"
)

var (
	// ErrNotConfigured: the Google OAuth client or SECRETS_KEY is missing.
	ErrNotConfigured = errors.New("gmail linking is not configured: set GOOGLE_OAUTH_CLIENT_ID, GOOGLE_OAUTH_CLIENT_SECRET, GOOGLE_OAUTH_REDIRECT_URL and SECRETS_KEY")
	// ErrNotFound: no such mailbox in the caller's household.
	ErrNotFound = errors.New("mailbox not found")
	// ErrInvalid: a bad request (a member outside the household, a malformed address).
	ErrInvalid = errors.New("invalid")
	// ErrLinkExpired: the sign-in took too long or was already used.
	ErrLinkExpired = errors.New("this sign-in link has expired: start again from the app")
)

// StateTTL is how long a started sign-in stays usable.
const StateTTL = 30 * time.Minute

// DefaultBackfill is how far back a newly linked mailbox is read.
const DefaultBackfill = 45 * 24 * time.Hour

// Linker links, edits and removes the household's mailboxes. Anyone in the household may.
type Linker struct {
	Sys      *pgxpool.Pool
	Google   *Google // nil: not configured
	Key      []byte  // SECRETS_KEY; nil: not configured
	Backfill time.Duration
	Now      func() time.Time
}

func (l *Linker) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Configured reports whether mailboxes can be linked.
func (l *Linker) Configured() bool { return l != nil && l.Google != nil && len(l.Key) == 32 }

// Alias hands mail sent to Address (in a To, Cc or Delivered-To header) to MemberID.
type Alias struct {
	Address  string `json:"address"`
	MemberID int64  `json:"member_id"` // 0 when Skip
	// Skip: mail sent to this address isn't read at all.
	Skip bool `json:"skip,omitempty"`
}

// Mailbox is what the app shows about a linked mailbox.
type Mailbox struct {
	ID           int64      `json:"id"`
	Address      string     `json:"address"`
	Label        string     `json:"label"`
	MemberID     *int64     `json:"member_id,omitempty"` // whose mail it is by default
	Shared       bool       `json:"shared"`              // the household's
	LinkedBy     int64      `json:"linked_by"`
	Status       string     `json:"status"` // active, expired (sign in again), revoked (removed)
	Reason       string     `json:"reason,omitempty"`
	LinkedAt     time.Time  `json:"linked_at"`
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty"`
	Aliases      []Alias    `json:"aliases"`
}

// LinkRequest starts a sign-in. ConnectionID signs an existing mailbox in again (its settings stay);
// otherwise the new mailbox is MemberID's (default: whoever signs in), or the household's if Shared.
type LinkRequest struct {
	ConnectionID *int64 `json:"connection_id,omitempty"`
	MemberID     *int64 `json:"member_id,omitempty"`
	Shared       bool   `json:"shared,omitempty"`
	Label        string `json:"label,omitempty"`
}

func hashState(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func inHousehold(ctx context.Context, q db.Q, household, member int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, member, household).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: member %d is not in this household", ErrInvalid, member)
	}
	return nil
}

// Start returns the Google sign-in URL for a new or existing mailbox.
func (l *Linker) Start(ctx context.Context, household, member int64, req LinkRequest) (string, error) {
	if !l.Configured() {
		return "", ErrNotConfigured
	}
	hint := ""
	owner := &member
	if req.ConnectionID != nil {
		var addr string
		err := l.Sys.QueryRow(ctx, `SELECT address FROM gmail_connection WHERE id = $1 AND household_id = $2`,
			*req.ConnectionID, household).Scan(&addr)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		if err != nil {
			return "", err
		}
		hint = addr
	} else {
		if req.MemberID != nil {
			owner = req.MemberID
		}
		if req.Shared && req.MemberID == nil {
			owner = nil
		}
		if owner != nil {
			if err := inHousehold(ctx, l.Sys, household, *owner); err != nil {
				return "", err
			}
		}
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	state := base64.RawURLEncoding.EncodeToString(b)
	if _, err := l.Sys.Exec(ctx, `DELETE FROM gmail_link_state WHERE expires_at < $1`, l.now()); err != nil {
		return "", err
	}
	if _, err := l.Sys.Exec(ctx, `INSERT INTO gmail_link_state (state_sha256, household_id, member_id, owner_id, shared, label, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, hashState(state), household, member, owner, req.Shared,
		strings.TrimSpace(req.Label), l.now().Add(StateTTL)); err != nil {
		return "", err
	}
	return l.Google.ConsentURL(state, hint), nil
}

// Finish completes a sign-in from Google's redirect: exchanges the code, reads the mailbox's
// address and history id, and stores the sealed refresh token. Signing the same address in again
// (in this household) keeps its settings, aliases and cursor.
func (l *Linker) Finish(ctx context.Context, state, code string) (Mailbox, error) {
	if !l.Configured() {
		return Mailbox{}, ErrNotConfigured
	}
	var household, member int64
	var owner *int64
	var shared bool
	var label string
	err := l.Sys.QueryRow(ctx, `DELETE FROM gmail_link_state WHERE state_sha256 = $1 AND expires_at >= $2
		RETURNING household_id, member_id, owner_id, shared, label`, hashState(state), l.now()).
		Scan(&household, &member, &owner, &shared, &label)
	if errors.Is(err, pgx.ErrNoRows) {
		return Mailbox{}, ErrLinkExpired
	}
	if err != nil {
		return Mailbox{}, err
	}
	access, refresh, err := l.Google.Exchange(ctx, code)
	if err != nil {
		return Mailbox{}, err
	}
	prof, err := l.Google.Session(access).Profile(ctx)
	if err != nil {
		return Mailbox{}, err
	}
	addr := strings.ToLower(strings.TrimSpace(prof.EmailAddress))
	if !strings.Contains(addr, "@") {
		return Mailbox{}, errors.New("google did not say which mailbox this is")
	}
	if owner == nil && !shared {
		owner = &member
	}
	backfill := l.Backfill
	if backfill == 0 {
		backfill = DefaultBackfill
	}
	var id int64
	var oldSealed []byte
	err = db.InTx(ctx, l.Sys, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id, refresh_token_sealed FROM gmail_connection WHERE household_id = $1 AND address = $2 FOR UPDATE`,
			household, addr).Scan(&id, &oldSealed)
		existing := err == nil
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('gmail_connection', 'id'))`).Scan(&id)
		}
		if err != nil {
			return err
		}
		sealed, err := secrets.SealBytes(l.Key, tokenLabel(id), []byte(refresh))
		if err != nil {
			return err
		}
		if existing {
			_, err = tx.Exec(ctx, `UPDATE gmail_connection SET status = 'active', status_reason = NULL, refresh_token_sealed = $2,
					history_id = COALESCE(history_id, $3), unlinked_at = NULL,
					backfill_after = CASE WHEN status = 'revoked' THEN COALESCE(last_synced_at, linked_at) - interval '1 day' ELSE backfill_after END,
					backfill_done = CASE WHEN status = 'revoked' THEN false ELSE backfill_done END,
					backfill_page = CASE WHEN status = 'revoked' THEN NULL ELSE backfill_page END
				WHERE id = $1`, id, sealed, prof.HistoryID)
		} else {
			if label == "" {
				label = addr
			}
			_, err = tx.Exec(ctx, `INSERT INTO gmail_connection (id, household_id, address, label, member_id, shared, linked_by,
					status, refresh_token_sealed, history_id, backfill_after, linked_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'active', $8, $9, $10, $11)`,
				id, household, addr, label, owner, shared, member, sealed, prof.HistoryID, l.now().Add(-backfill), l.now())
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND kind = 'gmail_relink' AND status = 'open' AND dedupe_key LIKE $2`,
			household, fmt.Sprintf("gmail_relink:%d:%%", id))
		return err
	})
	if err != nil {
		return Mailbox{}, err
	}
	if len(oldSealed) > 0 {
		if old, err := secrets.OpenBytes(l.Key, tokenLabel(id), oldSealed); err == nil && string(old) != refresh {
			l.Google.Revoke(ctx, string(old)) // best effort: the new grant replaces it
		}
	}
	return l.Get(ctx, household, id)
}

func tokenLabel(id int64) string { return fmt.Sprintf("gmail_connection:%d", id) }

// List returns the household's mailboxes with their aliases.
func (l *Linker) List(ctx context.Context, household int64) ([]Mailbox, error) {
	return l.load(ctx, `household_id = $1`, household)
}

// Get returns one mailbox of the household.
func (l *Linker) Get(ctx context.Context, household, id int64) (Mailbox, error) {
	ms, err := l.load(ctx, `household_id = $1 AND id = $2`, household, id)
	if err != nil {
		return Mailbox{}, err
	}
	if len(ms) == 0 {
		return Mailbox{}, ErrNotFound
	}
	return ms[0], nil
}

func (l *Linker) load(ctx context.Context, where string, args ...any) ([]Mailbox, error) {
	rows, err := l.Sys.Query(ctx, `SELECT id, address, label, member_id, shared, linked_by, status, COALESCE(status_reason, ''),
		linked_at, last_synced_at FROM gmail_connection WHERE `+where+` ORDER BY status = 'revoked', id`, args...)
	if err != nil {
		return nil, err
	}
	ms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Mailbox, error) {
		var m Mailbox
		err := r.Scan(&m.ID, &m.Address, &m.Label, &m.MemberID, &m.Shared, &m.LinkedBy, &m.Status, &m.Reason, &m.LinkedAt, &m.LastSyncedAt)
		m.Aliases = []Alias{}
		return m, err
	})
	if err != nil || len(ms) == 0 {
		return ms, err
	}
	byID := map[int64]*Mailbox{}
	ids := make([]int64, len(ms))
	for i := range ms {
		byID[ms[i].ID] = &ms[i]
		ids[i] = ms[i].ID
	}
	rows, err = l.Sys.Query(ctx, `SELECT connection_id, address, COALESCE(member_id, 0), skip FROM gmail_alias WHERE connection_id = ANY($1) ORDER BY address`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int64
		var a Alias
		if err := rows.Scan(&cid, &a.Address, &a.MemberID, &a.Skip); err != nil {
			return nil, err
		}
		byID[cid].Aliases = append(byID[cid].Aliases, a)
	}
	return ms, rows.Err()
}

// Update is a change to a mailbox's settings; nil fields stay as they are.
type Update struct {
	Label    *string `json:"label,omitempty"`
	MemberID *int64  `json:"member_id,omitempty"`
	Shared   *bool   `json:"shared,omitempty"`
	// Aliases, when set, replaces the alias list.
	Aliases *[]Alias `json:"aliases,omitempty"`
}

// Edit relabels a mailbox, changes whose mail it is, and/or replaces its aliases.
func (l *Linker) Edit(ctx context.Context, household, id int64, u Update) (Mailbox, error) {
	err := db.InTx(ctx, l.Sys, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gmail_connection WHERE id = $1 AND household_id = $2)`, id, household).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		if u.MemberID != nil {
			if err := inHousehold(ctx, tx, household, *u.MemberID); err != nil {
				return err
			}
		}
		if u.Label != nil {
			if _, err := tx.Exec(ctx, `UPDATE gmail_connection SET label = $2 WHERE id = $1`, id, strings.TrimSpace(*u.Label)); err != nil {
				return err
			}
		}
		if u.MemberID != nil || u.Shared != nil {
			// Shared without a member: the household's. A member without shared: theirs alone.
			if _, err := tx.Exec(ctx, `UPDATE gmail_connection SET
					shared = COALESCE($3, shared),
					member_id = CASE WHEN $2::bigint IS NOT NULL THEN $2 WHEN COALESCE($3, shared) THEN NULL ELSE member_id END
				WHERE id = $1`, id, u.MemberID, u.Shared); err != nil {
				return err
			}
			var shared bool
			var owner *int64
			if err := tx.QueryRow(ctx, `SELECT shared, member_id FROM gmail_connection WHERE id = $1`, id).Scan(&shared, &owner); err != nil {
				return err
			}
			if !shared && owner == nil {
				return fmt.Errorf("%w: a mailbox that isn't shared needs a member", ErrInvalid)
			}
		}
		if u.Aliases != nil {
			if _, err := tx.Exec(ctx, `DELETE FROM gmail_alias WHERE connection_id = $1`, id); err != nil {
				return err
			}
			// Mail already stored follows the new aliases on the next read (Syncer.reattribute).
			if _, err := tx.Exec(ctx, `UPDATE gmail_connection SET reattribute = true WHERE id = $1`, id); err != nil {
				return err
			}
			for _, a := range *u.Aliases {
				addr := strings.ToLower(strings.TrimSpace(a.Address))
				if !strings.Contains(addr, "@") || strings.HasPrefix(addr, "@") || strings.HasSuffix(addr, "@") {
					return fmt.Errorf("%w: %q is not an email address", ErrInvalid, a.Address)
				}
				var member *int64
				if !a.Skip {
					if err := inHousehold(ctx, tx, household, a.MemberID); err != nil {
						return err
					}
					member = &a.MemberID
				}
				if _, err := tx.Exec(ctx, `INSERT INTO gmail_alias (household_id, connection_id, address, member_id, skip) VALUES ($1, $2, $3, $4, $5)
					ON CONFLICT (connection_id, address) DO UPDATE SET member_id = EXCLUDED.member_id, skip = EXCLUDED.skip`,
					household, id, addr, member, a.Skip); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return Mailbox{}, err
	}
	return l.Get(ctx, household, id)
}

// Remove stops reading a mailbox and tells Google to forget the grant. Mail already stored stays
// (raw events are append-only); signing it in again resumes it with its settings.
func (l *Linker) Remove(ctx context.Context, household, id int64) (Mailbox, error) {
	var sealed []byte
	err := l.Sys.QueryRow(ctx, `SELECT refresh_token_sealed FROM gmail_connection WHERE id = $1 AND household_id = $2`, id, household).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Mailbox{}, ErrNotFound
	}
	if err != nil {
		return Mailbox{}, err
	}
	if len(sealed) > 0 && l.Configured() {
		if tok, err := secrets.OpenBytes(l.Key, tokenLabel(id), sealed); err == nil {
			l.Google.Revoke(ctx, string(tok)) // best effort
		}
	}
	err = db.InTx(ctx, l.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE gmail_connection SET status = 'revoked', refresh_token_sealed = NULL, queue = '{}',
			status_reason = NULL, unlinked_at = $2 WHERE id = $1`, id, l.now()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND kind = 'gmail_relink' AND status = 'open' AND dedupe_key LIKE $2`,
			household, fmt.Sprintf("gmail_relink:%d:%%", id))
		return err
	})
	if err != nil {
		return Mailbox{}, err
	}
	return l.Get(ctx, household, id)
}

// SenderRule always or never reads a sender's mail.
type SenderRule struct {
	ID      int64  `json:"id"`
	Pattern string `json:"pattern"` // an address, or a domain (its subdomains too)
	Action  string `json:"action"`  // always or never
}

func ListSenders(ctx context.Context, q db.Q, household int64) ([]SenderRule, error) {
	rows, err := q.Query(ctx, `SELECT id, pattern, action FROM email_sender_rule WHERE household_id = $1 ORDER BY action, pattern`, household)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SenderRule, error) {
		var s SenderRule
		err := r.Scan(&s.ID, &s.Pattern, &s.Action)
		return s, err
	})
	if out == nil {
		out = []SenderRule{}
	}
	return out, err
}

// PutSender adds a rule or changes the action of an existing one.
func PutSender(ctx context.Context, q db.Q, household, member int64, pattern, action string) (SenderRule, error) {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if strings.Contains(p, "<") {
		p = Address(p)
	}
	p = strings.TrimPrefix(p, "@")
	if p == "" || strings.ContainsAny(p, " ,;") || (!strings.Contains(p, ".") && !strings.Contains(p, "@")) {
		return SenderRule{}, fmt.Errorf("%w: %q is not an address or domain", ErrInvalid, pattern)
	}
	if action != "always" && action != "never" {
		return SenderRule{}, fmt.Errorf("%w: action must be always or never", ErrInvalid)
	}
	s := SenderRule{Pattern: p, Action: action}
	err := q.QueryRow(ctx, `INSERT INTO email_sender_rule (household_id, pattern, action, created_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (household_id, pattern) DO UPDATE SET action = EXCLUDED.action RETURNING id`, household, p, action, member).Scan(&s.ID)
	return s, err
}

func DeleteSender(ctx context.Context, q db.Q, household, id int64) error {
	tag, err := q.Exec(ctx, `DELETE FROM email_sender_rule WHERE id = $1 AND household_id = $2`, id, household)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
