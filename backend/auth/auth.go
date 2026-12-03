// Package auth checks who is calling: a registered phone (Ed25519 request signature) or
// Cloud Scheduler (Google OIDC token). Anything else is rejected.
package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/api/idtoken"

	"github.com/kairavsheth/money-agent/backend/db"
)

const (
	HeaderDevice    = "X-Device-Id"
	HeaderTimestamp = "X-Timestamp"
	HeaderSignature = "X-Signature"
	MaxSkew         = 5 * time.Minute
	MaxBody         = 8 << 20
)

// Caller is the member behind a signed phone request.
type Caller struct {
	DeviceID    int64
	MemberID    int64
	HouseholdID int64
	IsAdmin     bool
}

// SigningString is what a phone signs: METHOD \n PATH?QUERY \n UNIX-SECONDS \n hex(sha256(body)).
func SigningString(method, pathAndQuery, ts string, body []byte) []byte {
	h := sha256.Sum256(body)
	return []byte(method + "\n" + pathAndQuery + "\n" + ts + "\n" + hex.EncodeToString(h[:]))
}

// Sign is the phone side, used by tests and the CLI.
func Sign(priv ed25519.PrivateKey, r *http.Request, body []byte, now time.Time) {
	ts := strconv.FormatInt(now.Unix(), 10)
	r.Header.Set(HeaderTimestamp, ts)
	r.Header.Set(HeaderSignature, base64.StdEncoding.EncodeToString(
		ed25519.Sign(priv, SigningString(r.Method, r.URL.RequestURI(), ts, body))))
}

var ErrUnauthorized = errors.New("unauthorized")

// CheckKey validates a device public key: "ed25519" is the raw 32-byte key, "p256" the 65-byte
// uncompressed point (what an Android Keystore EC key exports, minus its X.509 wrapper).
func CheckKey(alg string, pub []byte) error {
	switch alg {
	case "ed25519":
		if len(pub) != ed25519.PublicKeySize {
			return errors.New("an ed25519 public key is 32 bytes")
		}
	case "p256":
		if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pub); err != nil {
			return errors.New("a p256 public key is the 65-byte uncompressed point")
		}
	default:
		return fmt.Errorf("unknown key_alg %q", alg)
	}
	return nil
}

// Verify checks a request signature: Ed25519 over the signing string, or ECDSA P-256 with SHA-256
// (ASN.1 DER, as Android's SHA256withECDSA produces).
func Verify(alg string, pub, msg, sig []byte) bool {
	switch alg {
	case "ed25519":
		return len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, msg, sig)
	case "p256":
		k, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pub)
		if err != nil {
			return false
		}
		h := sha256.Sum256(msg)
		return ecdsa.VerifyASN1(k, h[:], sig)
	}
	return false
}

// Device verifies a phone request and returns its member. The body is read and replaced so
// handlers can read it again.
func Device(ctx context.Context, q db.Q, r *http.Request, now time.Time) (Caller, error) {
	var c Caller
	id, err := strconv.ParseInt(r.Header.Get(HeaderDevice), 10, 64)
	if err != nil {
		return c, ErrUnauthorized
	}
	ts := r.Header.Get(HeaderTimestamp)
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return c, ErrUnauthorized
	}
	if d := now.Sub(time.Unix(sec, 0)); d > MaxSkew || d < -MaxSkew {
		return c, fmt.Errorf("%w: clock skew", ErrUnauthorized)
	}
	sig, err := base64.StdEncoding.DecodeString(r.Header.Get(HeaderSignature))
	if err != nil {
		return c, ErrUnauthorized
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	if err != nil || len(body) > MaxBody {
		return c, fmt.Errorf("%w: body too large", ErrUnauthorized)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var pub []byte
	var revoked *time.Time
	var role, alg string
	err = q.QueryRow(ctx, `SELECT d.public_key, d.key_alg, d.member_id, d.household_id, d.revoked_at, m.role
		FROM member_device d JOIN member m ON m.id = d.member_id WHERE d.id = $1`, id).
		Scan(&pub, &alg, &c.MemberID, &c.HouseholdID, &revoked, &role)
	if err != nil || revoked != nil {
		return Caller{}, ErrUnauthorized
	}
	if !Verify(alg, pub, SigningString(r.Method, r.URL.RequestURI(), ts, body), sig) {
		return Caller{}, ErrUnauthorized
	}
	c.DeviceID, c.IsAdmin = id, role == "admin"
	q.Exec(ctx, `UPDATE member_device SET last_sync_at = $2 WHERE id = $1`, id, now)
	return c, nil
}

// SchedulerVerifier checks the OIDC token Cloud Scheduler attaches to /tick.
type SchedulerVerifier struct {
	Audience       string // the /tick URL configured on the Scheduler job
	ServiceAccount string // the Scheduler job's service account email
}

func (v SchedulerVerifier) Verify(ctx context.Context, r *http.Request) error {
	if v.Audience == "" || v.ServiceAccount == "" {
		return fmt.Errorf("%w: scheduler auth not configured", ErrUnauthorized)
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ErrUnauthorized
	}
	p, err := idtoken.Validate(ctx, tok, v.Audience)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if email, _ := p.Claims["email"].(string); email != v.ServiceAccount {
		return fmt.Errorf("%w: unexpected caller %q", ErrUnauthorized, email)
	}
	if verified, _ := p.Claims["email_verified"].(bool); !verified {
		return ErrUnauthorized
	}
	return nil
}
