package secrets_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Synthetic identities only.
var kairav = secrets.Identity{LegalName: "Kairav Test", DOB: "1990-01-01", PAN: "ABCDE1234F", Mobile: "+91 98765 43210"}

func index(pws []string, pw string) int { return slices.Index(pws, pw) }

func TestPasswords(t *testing.T) {
	id, err := kairav.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if id.Mobile != "9876543210" {
		t.Fatalf("mobile %q", id.Mobile)
	}
	for _, c := range []struct{ hint, want string }{
		{"Your statement is password protected. The password is your date of birth in DDMMYYYY format.", "01011990"},
		{"Password: first 4 letters of your name (in capitals) followed by your date of birth in DDMM format", "KAIR0101"},
		{"Use the first four letters of your name in small letters and DDMM of your birth date.", "kair0101"},
		{"The password is your PAN in capital letters", "ABCDE1234F"},
		{"Password is the last 5 digits of your registered mobile number followed by your DOB (DDMMYY)", "43210010190"},
		{"", "01011990"},
	} {
		pws := secrets.Passwords(c.hint, id)
		if len(pws) == 0 || pws[0] != c.want {
			t.Errorf("hint %q: first %q, want %q (all %v)", c.hint, pws[0], c.want, pws)
		}
	}
	// Without a hint every pattern is still tried, the importing member's first.
	other := secrets.Identity{LegalName: "Dad Test", DOB: "1960-05-17", PAN: "ZYXWV9876K"}
	pws := secrets.Passwords("", id, other)
	if index(pws, "kair0101") < 0 || index(pws, "zyxwv9876k") < 0 || index(pws, "01011990") > index(pws, "17051960") {
		t.Fatalf("all: %v", pws)
	}
	// A bank's customer ID: first when the hint asks for it, and when the sender is that bank.
	withIDs := id
	withIDs.CustomerIDs = []secrets.CustomerID{{Bank: "HDFC Bank", ID: "12345678"}, {Bank: "ICICI Bank", ID: "99887766"}}
	if pws := secrets.Passwords("The password is your Customer ID.\nalerts@hdfcbank.net", withIDs); pws[0] != "12345678" {
		t.Fatalf("customer id: %v", pws)
	}
	if pws := secrets.Passwords("The password is your customer id", withIDs); index(pws, "99887766") < 0 {
		t.Fatalf("other bank's id: %v", pws)
	}
	n, err := (secrets.Identity{CustomerIDs: []secrets.CustomerID{{Bank: " hdfc  bank", ID: " 1234 5678 "}, {Bank: "HDFC Bank", ID: "555"}}}).Normalize()
	if err != nil || len(n.CustomerIDs) != 1 || n.CustomerIDs[0] != (secrets.CustomerID{Bank: "HDFC Bank", ID: "555"}) {
		t.Fatalf("normalize ids: %v %+v", err, n.CustomerIDs)
	}
	if _, err := (secrets.Identity{CustomerIDs: []secrets.CustomerID{{ID: "1"}}}).Normalize(); err == nil {
		t.Fatal("customer id without a bank accepted")
	}
	if _, err := (secrets.Identity{PAN: "12345"}).Normalize(); err == nil {
		t.Fatal("bad PAN accepted")
	}
	if _, err := (secrets.Identity{DOB: "01/01/1990"}).Normalize(); err == nil {
		t.Fatal("bad DOB accepted")
	}
}

func TestSealAndStore(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	sealed, err := secrets.Seal(key, 1, kairav)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("ABCDE1234F")) {
		t.Fatal("sealed in the clear")
	}
	if got, err := secrets.Open(key, 1, sealed); err != nil || !reflect.DeepEqual(got, kairav) {
		t.Fatalf("open: %v %+v", err, got)
	}
	if _, err := secrets.Open(key, 2, sealed); err == nil {
		t.Fatal("opened under another member")
	}

	d := testdb.New(t)
	ctx := context.Background()
	var hh, dad int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		return secrets.Save(ctx, tx, key, dad, kairav)
	}); err != nil {
		t.Fatal(err)
	}
	ids, err := secrets.Household(ctx, d.Sys, key, hh, dad)
	if err != nil || len(ids) != 1 || ids[0].PAN != "ABCDE1234F" || ids[0].Mobile != "9876543210" {
		t.Fatalf("household: %v %+v", err, ids)
	}
	// Member requests cannot read the table at all.
	err = db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT 1 FROM member_secret`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("member read member_secret: %v", err)
	}

	// Account holders who don't use the app come after the members, and are sealed too.
	hid, err := secrets.SaveHolder(ctx, d.Sys, key, hh, dad, secrets.Holder{Name: " Dad  HUF ",
		Identity: secrets.Identity{PAN: "aaaph1234q", CustomerIDs: []secrets.CustomerID{{Bank: "HDFC", ID: "7654321"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.SaveHolder(ctx, d.Sys, key, hh, dad, secrets.Holder{Name: "dad huf"}); !errors.Is(err, secrets.ErrHolderExists) {
		t.Fatalf("same name: %v", err)
	}
	var sealedHolder []byte
	if err := d.Sys.QueryRow(ctx, `SELECT sealed FROM account_holder WHERE id = $1`, hid).Scan(&sealedHolder); err != nil || bytes.Contains(sealedHolder, []byte("7654321")) {
		t.Fatalf("holder sealed: %v", err)
	}
	ids, err = secrets.Household(ctx, d.Sys, key, hh, dad)
	if err != nil || len(ids) != 2 || ids[1].PAN != "AAAPH1234Q" || ids[1].CustomerIDs[0].ID != "7654321" {
		t.Fatalf("household with holder: %v %+v", err, ids)
	}
	if _, err := secrets.SaveHolder(ctx, d.Sys, key, hh, dad, secrets.Holder{ID: hid, Name: "Dad HUF"}); err != nil {
		t.Fatal(err)
	}
	if hs, err := secrets.Holders(ctx, d.Sys, key, hh); err != nil || len(hs) != 1 || hs[0].Identity.PAN != "" {
		t.Fatalf("replaced: %v %+v", err, hs)
	}
	if err := secrets.DeleteHolder(ctx, d.Sys, hh, hid); err != nil {
		t.Fatal(err)
	}
	// Remembered passwords: the member's own first, then other members'.
	reg := (*int64)(nil)
	if err := secrets.Remember(ctx, d.Sys, key, hh, dad, "a@bank.example", reg, "pw-dad"); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Remember(ctx, d.Sys, key, hh, dad, "a@bank.example", reg, "pw-dad-2"); err != nil {
		t.Fatal(err)
	}
	if pws, err := secrets.RememberedFor(ctx, d.Sys, key, hh, dad, "a@bank.example"); err != nil || len(pws) != 1 || pws[0] != "pw-dad-2" {
		t.Fatalf("remembered: %v %v", err, pws)
	}
	if secrets.SenderKey("HDFC Bank <Alerts@HDFCBank.net>") != "alerts@hdfcbank.net" {
		t.Fatal("sender key")
	}
	for _, table := range []string{"account_holder", "statement_password"} {
		err = db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT 1 FROM `+table)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("member read %s: %v", table, err)
		}
	}
}
