// Command backfillworker is the backfill processor's client: it signs in as a device of the
// household admin and calls the /external endpoints with signed requests, like a phone. It needs
// no database access and no secrets beyond its own device key (docs/backfill-processor.md).
//
//	backfillworker pair  -url https://money.example -code <invite code> [-label "Claude backfill"]
//	backfillworker get   /external/status
//	backfillworker get   "/external/items?kind=sms_parse&limit=50"
//	backfillworker post  /external/answers answers.json     (or - for stdin)
//	backfillworker post  /external/release
//	backfillworker post  /admin/jobs/settlements/run       (run a job now; its schedule stays)
//
// The key file (-key, default $BACKFILL_WORKER_KEY or ~/.config/money-agent/backfill-worker.json)
// holds the URL, the device id and the private key. Revoking the device in the app ends its access.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/auth"
)

type keyFile struct {
	URL        string `json:"url"`
	DeviceID   int64  `json:"device_id"`
	MemberID   int64  `json:"member_id"`
	PrivateKey string `json:"private_key"` // base64 Ed25519 private key
}

func defaultKeyPath() string {
	if p := os.Getenv("BACKFILL_WORKER_KEY"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "money-agent", "backfill-worker.json")
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "backfillworker:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: backfillworker pair|get|post ...")
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	keyPath := fs.String("key", defaultKeyPath(), "the device key file")
	switch cmd {
	case "pair":
		url := fs.String("url", "", "the backend's base URL")
		code := fs.String("code", "", "an invite code for the admin's member (Add a device)")
		label := fs.String("label", "Claude backfill", "the device's name in the app")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *url == "" || *code == "" {
			return errors.New("pair needs -url and -code")
		}
		return pair(strings.TrimRight(*url, "/"), *code, *label, *keyPath, stdout)
	case "get", "post":
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("%s needs a path", cmd)
		}
		k, err := load(*keyPath)
		if err != nil {
			return err
		}
		var body []byte
		if cmd == "post" {
			body = []byte("{}")
			if fs.NArg() > 1 {
				if fs.Arg(1) == "-" {
					body, err = io.ReadAll(stdin)
				} else {
					body, err = os.ReadFile(fs.Arg(1))
				}
				if err != nil {
					return err
				}
			}
		}
		return call(k, strings.ToUpper(cmd), fs.Arg(0), body, stdout)
	}
	return fmt.Errorf("unknown command %q", cmd)
}

func pair(url, code, label, path string, stdout io.Writer) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"invite_code": code, "public_key": base64.StdEncoding.EncodeToString(pub),
		"key_alg": "ed25519", "label": label})
	resp, err := http.Post(url+"/devices/register", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 {
		return fmt.Errorf("register: %s: %s", resp.Status, b)
	}
	var d struct {
		DeviceID int64 `json:"device_id"`
		MemberID int64 `json:"member_id"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return err
	}
	k := keyFile{URL: url, DeviceID: d.DeviceID, MemberID: d.MemberID, PrivateKey: base64.StdEncoding.EncodeToString(priv)}
	out, _ := json.MarshalIndent(k, "", "  ")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "paired as device %d (member %d); key saved to %s\n", d.DeviceID, d.MemberID, path)
	return nil
}

func load(path string) (keyFile, error) {
	var k keyFile
	b, err := os.ReadFile(path)
	if err != nil {
		return k, fmt.Errorf("no device key (run pair first): %w", err)
	}
	if err := json.Unmarshal(b, &k); err != nil {
		return k, err
	}
	return k, nil
}

func call(k keyFile, method, path string, body []byte, stdout io.Writer) error {
	priv, err := base64.StdEncoding.DecodeString(k.PrivateKey)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return errors.New("the key file's private key is not an Ed25519 key")
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, k.URL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.HeaderDevice, strconv.FormatInt(k.DeviceID, 10))
	auth.Sign(ed25519.PrivateKey(priv), req, body, time.Now())
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	stdout.Write(b)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	return nil
}
