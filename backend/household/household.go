// Package household manages the household, its members and phones, and the account registry.
package household

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/kin"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

var (
	ErrInvalidInvite = errors.New("invite code is invalid, used or expired")
	ErrForbidden     = errors.New("not allowed")
	// ErrInvalid wraps every validation error, so callers can answer 400.
	ErrInvalid = errors.New("invalid request")
)

const InviteTTL = 72 * time.Hour

// Create makes a household and its admin. It runs as the system (bootstrap only).
func Create(ctx context.Context, tx pgx.Tx, name, adminName string) (householdID, adminID int64, err error) {
	if err = tx.QueryRow(ctx, `INSERT INTO household (name) VALUES ($1) RETURNING id`, name).Scan(&householdID); err != nil {
		return
	}
	if err = tx.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, $2, 'admin') RETURNING id`,
		householdID, adminName).Scan(&adminID); err != nil {
		return
	}
	if _, err = ledger.SystemAccount(ctx, tx, householdID, ledger.KeyFamilyPool); err != nil {
		return
	}
	err = ledger.EnsureStarterCategories(ctx, tx, householdID)
	return
}

func hashCode(code string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	s := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(s[:])
}

func newCode() string {
	b := make([]byte, 10)
	rand.Read(b)
	c := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b) // 16 chars
	return c[:4] + "-" + c[4:8] + "-" + c[8:12] + "-" + c[12:16]
}

// InviteRequest either names a new member (DisplayName, Role) or an existing member who is adding a phone.
type InviteRequest struct {
	DisplayName string `json:"display_name,omitempty"`
	Role        string `json:"role,omitempty"`
	MemberID    *int64 `json:"member_id,omitempty"`
	// Relation: who the new member is to the inviter ("dad"), set on both sides when they join.
	Relation string `json:"relation,omitempty"`
}

// CreateInvite returns a one-time code. Under RLS only the admin may invite new members; any
// member may create a code to add another phone of their own.
func CreateInvite(ctx context.Context, q db.Q, householdID int64, createdBy *int64, req InviteRequest) (string, error) {
	if req.MemberID == nil {
		if strings.TrimSpace(req.DisplayName) == "" {
			return "", fmt.Errorf("%w: display_name is required for a new member", ErrInvalid)
		}
		if req.Role == "" {
			req.Role = "member"
		}
		if req.Role != "member" && req.Role != "admin" {
			return "", fmt.Errorf("%w: role must be member or admin", ErrInvalid)
		}
	}
	var rel *string
	if r := strings.TrimSpace(req.Relation); r != "" && req.MemberID == nil {
		k := kin.RelationOf(r)
		if k == "" {
			return "", fmt.Errorf("%w: unknown relation %q", ErrInvalid, r)
		}
		if createdBy == nil {
			return "", fmt.Errorf("%w: a relation needs the member it is relative to", ErrInvalid)
		}
		rel = &k
	}
	code := newCode()
	var name, role *string
	if req.MemberID == nil {
		n := strings.TrimSpace(req.DisplayName)
		name, role = &n, &req.Role
	}
	tag, err := q.Exec(ctx, `INSERT INTO invite (household_id, code_sha256, member_id, display_name, role, created_by_member_id, expires_at, relation)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		householdID, hashCode(code), req.MemberID, name, role, createdBy, time.Now().Add(InviteTTL), rel)
	if err != nil {
		return "", rlsErr(err)
	}
	if tag.RowsAffected() != 1 {
		return "", ErrForbidden
	}
	return code, nil
}

type Device struct {
	DeviceID    int64 `json:"device_id"`
	MemberID    int64 `json:"member_id"`
	HouseholdID int64 `json:"household_id"`
}

// RegisterDevice redeems an invite code and binds a phone's Ed25519 public key to one member.
// It runs as the system: the phone has no identity yet.
func RegisterDevice(ctx context.Context, tx pgx.Tx, code string, publicKey []byte, label string, fcmToken *string) (Device, error) {
	return RegisterDeviceKey(ctx, tx, code, "ed25519", publicKey, label, fcmToken)
}

// RegisterDeviceKey is RegisterDevice for either key type: "ed25519" (32 raw bytes) or "p256" (the
// 65-byte uncompressed point of an Android Keystore key).
func RegisterDeviceKey(ctx context.Context, tx pgx.Tx, code, alg string, publicKey []byte, label string, fcmToken *string) (Device, error) {
	if err := auth.CheckKey(alg, publicKey); err != nil {
		return Device{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var (
		inviteID, hh int64
		memberID     *int64
		name, role   *string
		relation     *string
		inviter      *int64
	)
	err := tx.QueryRow(ctx, `SELECT id, household_id, member_id, display_name, role, relation, created_by_member_id FROM invite
		WHERE code_sha256 = $1 AND used_at IS NULL AND expires_at > now() FOR UPDATE`, hashCode(code)).
		Scan(&inviteID, &hh, &memberID, &name, &role, &relation, &inviter)
	if errors.Is(err, pgx.ErrNoRows) {
		return Device{}, ErrInvalidInvite
	}
	if err != nil {
		return Device{}, err
	}
	d := Device{HouseholdID: hh}
	if memberID != nil {
		d.MemberID = *memberID
	} else if err := tx.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, $2, $3) RETURNING id`,
		hh, *name, *role).Scan(&d.MemberID); err != nil {
		return Device{}, err
	} else if relation != nil && inviter != nil {
		// "Inviting my dad": the inviter's side is said, the new member's side is worked out (and
		// asked on their first home screen to confirm).
		if err := kin.Set(ctx, tx, hh, *inviter, d.MemberID, *relation, "", "member"); err != nil {
			return Device{}, err
		}
	}
	if err := tx.QueryRow(ctx, `INSERT INTO member_device (household_id, member_id, label, public_key, fcm_token, key_alg)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`, hh, d.MemberID, label, publicKey, fcmToken, alg).Scan(&d.DeviceID); err != nil {
		return Device{}, err
	}
	_, err = tx.Exec(ctx, `UPDATE invite SET used_at = now(), used_by_device_id = $2 WHERE id = $1`, inviteID, d.DeviceID)
	return d, err
}
