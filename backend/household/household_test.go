package household_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func pub(t *testing.T) []byte {
	p, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Family: Dad (admin) invites Kairav; each registers accounts.
func setup(t *testing.T) (d *testdb.DB, hh, dad, kairav int64) {
	d = testdb.New(t)
	ctx := context.Background()
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad")
		return
	}); err != nil {
		t.Fatal(err)
	}
	var code string
	if err := db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) (err error) {
		code, err = household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		return
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		dev, err := household.RegisterDevice(ctx, tx, code, pub(t), "Pixel", nil)
		kairav = dev.MemberID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A code works once.
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		_, err := household.RegisterDevice(ctx, tx, code, pub(t), "Other", nil)
		return err
	})
	if !errors.Is(err, household.ErrInvalidInvite) {
		t.Fatalf("reused invite: got %v", err)
	}
	return
}

func str(s string) *string { return &s }

func TestInvitesAreAdminOnly(t *testing.T) {
	d, hh, _, kairav := setup(t)
	ctx := context.Background()
	err := db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		_, err := household.CreateInvite(ctx, tx, hh, &kairav, household.InviteRequest{DisplayName: "Stranger"})
		return err
	})
	if err == nil {
		t.Fatal("a non-admin member created an invite for a new member")
	}
	// Adding one's own phone is fine.
	err = db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		_, err := household.CreateInvite(ctx, tx, hh, &kairav, household.InviteRequest{MemberID: &kairav})
		return err
	})
	if err != nil {
		t.Fatalf("own-phone invite: %v", err)
	}
}

func TestRegistryVisibility(t *testing.T) {
	d, hh, dad, kairav := setup(t)
	ctx := context.Background()
	var kairavCard, familyAcct household.Account
	// Kairav registers a private card.
	if err := db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		kairavCard, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{
			Kind: "card", Institution: "ICICI Bank", Last4: str("4417")})
		return
	}); err != nil {
		t.Fatal(err)
	}
	if kairavCard.LedgerAccount != "Liabilities:Card:ICICI-Bank-4417" {
		t.Fatalf("ledger name %s", kairavCard.LedgerAccount)
	}
	// Kairav cannot register an account in Dad's name.
	err := db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		_, err := household.CreateAccount(ctx, tx, hh, kairav, household.Account{
			Kind: "bank", Institution: "HDFC", Last4: str("1111"), LegalOwnerMemberID: dad})
		return err
	})
	if err == nil {
		t.Fatal("member registered an account for someone else")
	}
	// Dad (admin) registers a family account visible to the household, and lets Kairav use it.
	if err := db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) (err error) {
		familyAcct, err = household.CreateAccount(ctx, tx, hh, dad, household.Account{
			Kind: "bank", Institution: "HDFC", Last4: str("2210"), Visibility: "household",
			Purpose: "family", IsFamilyAccount: true,
			Policies: []household.Policy{{MemberID: kairav, Mode: "family"}}})
		return
	}); err != nil {
		t.Fatal(err)
	}
	// Dad's private card.
	if err := db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		_, err := household.CreateAccount(ctx, tx, hh, dad, household.Account{
			Kind: "card", Institution: "HDFC", Last4: str("9999"),
			Access: []household.Access{{MemberID: kairav, Role: "user"}}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		_, err := household.CreateAccount(ctx, tx, hh, dad, household.Account{Kind: "bank", Institution: "SBI", Last4: str("5555")})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	see := func(m int64) map[string]bool {
		out := map[string]bool{}
		if err := db.AsMember(ctx, d.App, hh, m, func(tx pgx.Tx) error {
			list, err := household.ListAccounts(ctx, tx)
			for _, a := range list {
				out[a.LedgerAccount] = true
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	k := see(kairav)
	if !k["Liabilities:Card:ICICI-Bank-4417"] || !k["Assets:Bank:HDFC-2210"] || !k["Liabilities:Card:HDFC-9999"] || k["Assets:Bank:SBI-5555"] || len(k) != 3 {
		t.Fatalf("Kairav sees %v", k)
	}
	dd := see(dad)
	// The admin has no implicit access to Kairav's private card.
	if dd["Liabilities:Card:ICICI-Bank-4417"] || len(dd) != 3 {
		t.Fatalf("Dad sees %v", dd)
	}
	_ = familyAcct
}
