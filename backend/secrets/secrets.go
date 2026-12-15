// Package secrets keeps the personal details that open members' password-protected statements (date
// of birth, PAN, legal name, mobile number), sealed with AES-256-GCM under SECRETS_KEY, and builds
// the passwords banks derive from them.
//
// The sealed row is in member_secret, which only the owner role can read (see
// migrations/002_member_secret.sql). Nothing here is ever logged or written to the ledger.
package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Identity is what banks build statement passwords from.
type Identity struct {
	LegalName string `json:"legal_name,omitempty"` // as printed on bank records
	DOB       string `json:"dob,omitempty"`        // YYYY-MM-DD
	PAN       string `json:"pan,omitempty"`
	Mobile    string `json:"mobile,omitempty"` // digits
	// CustomerIDs: a bank's customer ID (HDFC locks its account statements with it), one per bank.
	CustomerIDs []CustomerID `json:"customer_ids,omitempty"`
}

// CustomerID is the ID a bank knows its customer by ("Customer ID", "CRN", "CIF").
type CustomerID struct {
	Bank string `json:"bank"` // as the member named it: "HDFC Bank"
	ID   string `json:"id"`
}

// SetCustomerID adds or replaces the bank's ID; an empty id removes it. Banks match without case.
func (id *Identity) SetCustomerID(bank, cid string) {
	bank = strings.Join(strings.Fields(bank), " ")
	var out []CustomerID
	for _, c := range id.CustomerIDs {
		if !strings.EqualFold(c.Bank, bank) {
			out = append(out, c)
		}
	}
	if cid != "" {
		out = append(out, CustomerID{Bank: bank, ID: cid})
	}
	id.CustomerIDs = out
}

var panShape = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)

// Normalize checks and tidies the fields that are set.
func (id Identity) Normalize() (Identity, error) {
	id.LegalName = strings.Join(strings.Fields(id.LegalName), " ")
	id.PAN = strings.ToUpper(strings.TrimSpace(id.PAN))
	if id.DOB = strings.TrimSpace(id.DOB); id.DOB != "" {
		if _, err := time.Parse("2006-01-02", id.DOB); err != nil {
			return id, fmt.Errorf("date of birth must be YYYY-MM-DD")
		}
	}
	if id.PAN != "" && !panShape.MatchString(id.PAN) {
		return id, fmt.Errorf("PAN must look like ABCDE1234F")
	}
	id.Mobile = digits(id.Mobile)
	if len(id.Mobile) > 10 {
		id.Mobile = id.Mobile[len(id.Mobile)-10:] // drop a country code
	}
	ids := id.CustomerIDs
	id.CustomerIDs = nil
	for _, c := range ids {
		bank := strings.Join(strings.Fields(c.Bank), " ")
		cid := strings.Join(strings.Fields(c.ID), "")
		if cid == "" {
			continue
		}
		if bank == "" {
			return id, fmt.Errorf("say which bank the customer ID is for")
		}
		if len(cid) > 40 {
			return id, fmt.Errorf("a customer ID is at most 40 characters")
		}
		id.SetCustomerID(bank, cid)
	}
	return id, nil
}

func digits(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// ParseKey reads SECRETS_KEY: 32 bytes, base64-encoded.
func ParseKey(s string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(k) != 32 {
		return nil, errors.New("SECRETS_KEY must be 32 bytes, base64-encoded (openssl rand -base64 32)")
	}
	return k, nil
}

func aad(memberID int64) []byte { return fmt.Appendf(nil, "member_secret:%d", memberID) }

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts an identity for one member; the member id is bound in as additional data, so a row
// copied to another member does not open.
func Seal(key []byte, memberID int64, id Identity) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, aad(memberID)), nil
}

func Open(key []byte, memberID int64, sealed []byte) (Identity, error) {
	var id Identity
	g, err := gcm(key)
	if err != nil {
		return id, err
	}
	if len(sealed) < g.NonceSize() {
		return id, errors.New("member secret: too short")
	}
	plain, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], aad(memberID))
	if err != nil {
		return id, errors.New("member secret: cannot decrypt (wrong SECRETS_KEY?)")
	}
	err = json.Unmarshal(plain, &id)
	return id, err
}

// Save stores a member's identity, replacing any earlier one. q must be the owner role.
func Save(ctx context.Context, q db.Q, key []byte, memberID int64, id Identity) error {
	id, err := id.Normalize()
	if err != nil {
		return err
	}
	sealed, err := Seal(key, memberID, id)
	if err != nil {
		return err
	}
	tag, err := q.Exec(ctx, `INSERT INTO member_secret (member_id, household_id, sealed)
		SELECT id, household_id, $2 FROM member WHERE id = $1
		ON CONFLICT (member_id) DO UPDATE SET sealed = EXCLUDED.sealed, updated_at = now()`, memberID, sealed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("member %d not found", memberID)
	}
	return nil
}

// Household returns the identities of a household's members, the given member first. q must be the
// owner role. Members with nothing stored are left out.
func Household(ctx context.Context, q db.Q, key []byte, householdID, firstMember int64) ([]Identity, error) {
	rows, err := q.Query(ctx, `SELECT member_id, sealed FROM member_secret WHERE household_id = $1
		ORDER BY member_id = $2 DESC, member_id`, householdID, firstMember)
	if err != nil {
		return nil, err
	}
	type row struct {
		id     int64
		sealed []byte
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.id, &x.sealed)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	var out []Identity
	for _, r := range got {
		id, err := Open(key, r.id, r.sealed)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	// Then the account holders who don't use the app (an HUF, a grandparent), after every member.
	holders, err := Holders(ctx, q, key, householdID)
	if err != nil {
		return nil, err
	}
	for _, h := range holders {
		out = append(out, h.Identity)
	}
	return out, nil
}

// SealBytes encrypts any secret (an OAuth refresh token) under SECRETS_KEY, bound to label (e.g.
// "gmail_connection:7") so a value copied to another row does not open.
func SealBytes(key []byte, label string, plain []byte) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, []byte(label)), nil
}

// OpenBytes reverses SealBytes.
func OpenBytes(key []byte, label string, sealed []byte) ([]byte, error) {
	g, err := gcm(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize() {
		return nil, errors.New("sealed value: too short")
	}
	plain, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], []byte(label))
	if err != nil {
		return nil, errors.New("sealed value: cannot decrypt (wrong SECRETS_KEY?)")
	}
	return plain, nil
}

// Get returns one member's stored identity; ok is false when nothing is stored. q must be the owner role.
func Get(ctx context.Context, q db.Q, key []byte, memberID int64) (id Identity, ok bool, err error) {
	var sealed []byte
	err = q.QueryRow(ctx, `SELECT sealed FROM member_secret WHERE member_id = $1`, memberID).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, false, nil
	}
	if err != nil {
		return id, false, err
	}
	id, err = Open(key, memberID, sealed)
	return id, err == nil, err
}
