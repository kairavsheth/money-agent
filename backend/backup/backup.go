// Package backup takes the nightly encrypted pg_dump. The owner's home machine pulls a copy from R2.
package backup

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/storage"
)

// Magic prefix of an encrypted dump: "MABK1" + 12-byte nonce + AES-256-GCM ciphertext.
const magic = "MABK1"

// ParseKey reads BACKUP_KEY: 32 bytes, base64.
func ParseKey(s string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(k) != 32 {
		return nil, fmt.Errorf("BACKUP_KEY must be 32 bytes, base64-encoded (openssl rand -base64 32)")
	}
	return k, nil
}

func Encrypt(key, plain []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte(magic), nonce...)
	return gcm.Seal(out, nonce, plain, []byte(magic)), nil
}

func Decrypt(key, data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, []byte(magic)) {
		return nil, fmt.Errorf("not a money-agent backup")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	data = data[len(magic):]
	n := gcm.NonceSize()
	if len(data) < n {
		return nil, fmt.Errorf("truncated backup")
	}
	return gcm.Open(nil, data[:n], data[n:], []byte(magic))
}

// Run dumps the database (custom format), encrypts it and stores it as backups/YYYY-MM-DD.dump.enc.
func Run(ctx context.Context, dsn string, key []byte, store storage.Store, now time.Time) (string, int, error) {
	cmd := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--no-owner", "--no-privileges", "--dbname", dsn)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	dump, err := cmd.Output()
	if err != nil {
		return "", 0, fmt.Errorf("pg_dump: %w: %s", err, stderr.String())
	}
	enc, err := Encrypt(key, dump)
	if err != nil {
		return "", 0, err
	}
	k := "backups/" + now.UTC().Format("2006-01-02") + ".dump.enc"
	return k, len(enc), store.Put(ctx, k, enc)
}
