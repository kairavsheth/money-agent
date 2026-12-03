package backup

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	plain := []byte("PGDMP synthetic")
	enc, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decrypt(key, enc)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("round trip: %q %v", got, err)
	}
	enc[len(enc)-1] ^= 1
	if _, err := Decrypt(key, enc); err == nil {
		t.Fatal("tampered backup decrypted")
	}
}
