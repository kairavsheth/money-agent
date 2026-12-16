package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/settle"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Dad sends Kairav money: Home asks what it was with the likeliest answers, takes words, and the
// answer is kept with its purpose (Kairav 2026-12-16: more than loan, paying back and support).
func TestTransferPurposes(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		memberCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	send := func(n int, amount int64) {
		at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
		ev := func(id, dir, last4, cp string) map[string]any {
			return map[string]any{"client_id": id, "source": "sms", "sender": "AD-ICICIB-S", "received_at": at,
				"text_redacted": "Rs " + id + " " + dir,
				"parsed": map[string]any{"amount_paise": amount, "direction": dir, "account_last4": last4, "account_kind": "bank",
					"counterparty": cp, "reference": fmt.Sprintf("R%d%s", n, dir)}}
		}
		if st, out := dad.json("POST", "/events", map[string]any{"events": []any{ev(fmt.Sprintf("d%d", n), "debit", "1111", "KAIRAV")}}); st != 200 {
			t.Fatalf("dad sms: %d %v", st, out)
		}
		if st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev(fmt.Sprintf("k%d", n), "credit", "2222", "DAD")}}); st != 200 {
			t.Fatalf("kairav sms: %d %v", st, out)
		}
		if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
			_, err := settle.PairTransfers(ctx, tx, hh, time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	transferCard := func() map[string]any {
		st, out := kairav.json("GET", "/home", nil)
		if st != 200 {
			t.Fatalf("home: %d %v", st, out)
		}
		for _, c := range out["cards"].([]any) {
			if c := c.(map[string]any); c["kind"] == "transfer_counts" {
				return c
			}
		}
		return nil
	}
	labels := func(c map[string]any) []string {
		var out []string
		for _, a := range c["actions"].([]any) {
			out = append(out, a.(map[string]any)["label"].(string))
		}
		return out
	}

	send(1, 500000)
	c := transferCard()
	if c == nil {
		t.Fatal("no transfer card")
	}
	if got := fmt.Sprint(labels(c)); got != "[Loan Pocket money Gift Something else Not a transfer Later]" {
		t.Fatalf("chips: %s", got)
	}
	reply := c["reply"].(map[string]any)
	st, out := kairav.json("POST", reply["path"].(string), map[string]any{"text": "pocket money for December"})
	if st != 200 || out["filed"] != true || out["done"] != "Noted as pocket money, nobody owes it" {
		t.Fatalf("reply: %d %v", st, out)
	}
	var purpose, counts, note string
	if err := d.Sys.QueryRow(ctx, `SELECT purpose, counts, counts_note FROM household_transfer`).Scan(&purpose, &counts, &note); err != nil ||
		purpose != "pocket_money" || counts != "support" || note != "pocket money for December" {
		t.Fatalf("stored: %q %q %q %v", purpose, counts, note, err)
	}

	// The next one from Dad offers pocket money first; a tap on any answer works.
	send(2, 300000)
	c = transferCard()
	if got := labels(c); got[0] != "Pocket money" {
		t.Fatalf("chips after pocket money: %v", got)
	}
	path := c["reply"].(map[string]any)["path"].(string)
	path = path[:len(path)-len("/reply")]
	if st, out := kairav.json("POST", path, map[string]any{"counts": "family"}); st != 200 {
		t.Fatalf("tap: %d %v", st, out)
	}
	if st, out := kairav.json("POST", path, map[string]any{"counts": "bribe"}); st != 400 {
		t.Fatalf("bad answer: %d %v", st, out)
	}
	if transferCard() != nil {
		t.Fatal("card still asks")
	}
}
