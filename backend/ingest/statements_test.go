package ingest_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func read(t *testing.T, name string) []byte {
	b, err := os.ReadFile("../../testdata/statements/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseStatement(t *testing.T) {
	st, rows, err := ingest.ParseStatement(read(t, "bank_nov.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 {
		t.Fatalf("got %d rows", len(rows))
	}
	if rows[0].Paise != 8500000 || rows[1].Paise != -45000 || *rows[5].Balance != 12830050 {
		t.Fatalf("rows parsed wrong: %+v", rows)
	}
	if st.Entity != "XXXXXXXX2210" {
		t.Fatalf("entity %q", st.Entity)
	}
	_, crows, err := ingest.ParseStatement(read(t, "card_nov.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if len(crows) != 4 || crows[0].Paise != -149900 || crows[2].Paise != 1000000 {
		t.Fatalf("card rows: %+v", crows)
	}
}

func str(s string) *string { return &s }

func TestImportStatement(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dad, kairav int64
	var code string
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		dev, err := household.RegisterDevice(ctx, tx, code, make32(), "phone", nil)
		kairav = dev.MemberID
		return err
	}))
	var bank, card household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		if bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")}); err != nil {
			return err
		}
		card, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "card", Institution: "Synthetic Card", Last4: str("4417")})
		return
	}))

	imp := func(reg int64, file string, closing *int64) ingest.ImportResult {
		t.Helper()
		var res ingest.ImportResult
		must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
			res, err = ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: kairav,
				RegistryID: reg, FileName: file, Data: read(t, file), ClosingBalance: closing})
			return
		}))
		return res
	}
	r := imp(bank.ID, "bank_nov.csv", nil)
	if r.RowsNew != 6 || r.Assertions != 6 || *r.OpeningPaise != 5000000 {
		t.Fatalf("nov: %+v", r)
	}
	if again := imp(bank.ID, "bank_nov.csv", nil); !again.AlreadyDone {
		t.Fatal("same file imported twice")
	}
	r = imp(bank.ID, "bank_nov_dec.csv", nil)
	if r.RowsNew != 2 || r.RowsTotal != 3 {
		t.Fatalf("overlap: %+v", r)
	}
	closing := int64(249750)
	r = imp(card.ID, "card_nov.csv", &closing)
	if r.RowsNew != 4 || *r.OpeningPaise != -1000000 {
		t.Fatalf("card: %+v", r)
	}

	var gaps []ledger.Gap
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		gaps, err = ledger.CheckAssertions(ctx, tx, hh)
		return
	}))
	if len(gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", gaps)
	}
	bals := map[string]int64{}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		bals, err = ledger.Balances(ctx, tx, hh)
		return
	}))
	if bals["Assets:Bank:Synthetic-Bank-2210"] != 21130150 || bals["Liabilities:Card:Synthetic-Card-4417"] != -249750 {
		t.Fatalf("balances: %v", bals)
	}
	// The card's "PAYMENT RECEIVED - THANK YOU" is a transfer waiting for the bank's debit, not income.
	if bals["Assets:Clearing:Household-Transfers"] != -1000000 {
		t.Fatalf("card payment booked as income: %v", bals)
	}

	// A statement whose balance skips a transaction opens a missing-transaction item for Kairav.
	imp(bank.ID, "bank_gap.csv", nil)
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		gaps, err = ledger.CheckAssertions(ctx, tx, hh)
		return
	}))
	if len(gaps) != 1 || gaps[0].Diff() != -50000 {
		t.Fatalf("gaps: %+v", gaps)
	}
	var items int
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'missing_transaction'`).Scan(&items)
	}))
	if items != 1 {
		t.Fatalf("Kairav sees %d missing-transaction items", items)
	}

	// Dad (the admin) sees none of Kairav's private entries, postings or items.
	must(db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		var n int
		for _, q := range []string{`SELECT count(*) FROM journal_entry`, `SELECT count(*) FROM posting`,
			`SELECT count(*) FROM raw_event`, `SELECT count(*) FROM balance_assertion`, `SELECT count(*) FROM inbox_item`} {
			if err := tx.QueryRow(ctx, q).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				t.Errorf("Dad: %s = %d", q, n)
			}
		}
		return nil
	}))
	// A statement printed for another account is refused.
	err := db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		_, err := ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: kairav,
			RegistryID: card.ID, FileName: "bank_nov.csv", Data: read(t, "bank_nov.csv")})
		return err
	})
	if !errors.Is(err, ingest.ErrBadStatement) || !strings.Contains(err.Error(), "ending 2210, not 4417") {
		t.Fatalf("wrong account: %v", err)
	}
	// Dad cannot import into Kairav's account.
	err = db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		_, err := ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: dad,
			RegistryID: bank.ID, FileName: "x.csv", Data: read(t, "bank_gap.csv")})
		return err
	})
	if err != ingest.ErrNotVisible {
		t.Fatalf("Dad importing into Kairav's account: %v", err)
	}
}

func make32() []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i + 1)
	}
	return b
}

// A locked PDF is read before the transaction, with passwords built from the email's hint and the
// member's stored details, then imported like any export.
func TestImportLockedPDF(t *testing.T) {
	for _, c := range []string{"pdftotext", "pdftocairo"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not installed", c)
		}
	}
	d := testdb.New(t)
	ctx := context.Background()
	key := bytes.Repeat([]byte{9}, 32)
	var hh, dad int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad"); err != nil {
			return err
		}
		return secrets.Save(ctx, tx, key, dad, secrets.Identity{LegalName: "Dad Test", DOB: "1990-01-01", PAN: "ABCDE1234F"})
	}); err != nil {
		t.Fatal(err)
	}
	var bank household.Account
	if err := db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")})
		return
	}); err != nil {
		t.Fatal(err)
	}
	data := read(t, "bank_nov_locked.pdf")
	if _, err := ingest.ReadStatement(ctx, data, statement.ReadOptions{}); !errors.Is(err, ingest.ErrBadStatement) || !errors.Is(err, statement.ErrLocked) {
		t.Fatalf("no passwords: %v", err)
	}
	ids, err := secrets.Household(ctx, d.Sys, key, hh, dad)
	if err != nil {
		t.Fatal(err)
	}
	pws := secrets.Passwords("The password is your date of birth (DDMMYYYY).", ids...)
	st, err := ingest.ReadStatement(ctx, data, statement.ReadOptions{Passwords: pws})
	if err != nil {
		t.Fatal(err)
	}
	var res ingest.ImportResult
	if err := db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) (err error) {
		res, err = ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: dad,
			RegistryID: bank.ID, FileName: "bank_nov_locked.pdf", Data: data, Statement: st})
		return
	}); err != nil {
		t.Fatal(err)
	}
	if res.RowsNew != 6 || res.Source != "pdf-text" || *res.OpeningPaise != 5000000 || len(res.Warnings) != 0 {
		t.Fatalf("pdf import: %+v", res)
	}
	var gaps []ledger.Gap
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		gaps, err = ledger.CheckAssertions(ctx, tx, hh)
		return
	}); err != nil || len(gaps) != 0 {
		t.Fatalf("gaps: %v %+v", err, gaps)
	}
}

// An add-on card's lines on the primary holder's statement are billed on that card but spent by the
// add-on holder, and pick up the capture their phone filed against their own card.
func TestAddOnCardLines(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dad, kairav int64
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dad, err = household.Create(ctx, tx, "Sheth", "Nitin"); err != nil {
			return err
		}
		code, err := household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		dev, err := household.RegisterDevice(ctx, tx, code, make32(), "phone", nil)
		kairav = dev.MemberID
		return err
	}))
	var primary, addOnCard household.Account
	must(db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) (err error) {
		primary, err = household.CreateAccount(ctx, tx, hh, dad, household.Account{Kind: "card", Institution: "HDFC", Last4: str("5774")})
		return
	}))
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		addOnCard, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "card", Institution: "HDFC", Last4: str("1102")})
		return
	}))
	var raw int64
	must(d.Sys.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'sms', 'gp-1', now(), 'HDFCBK', 'x', 'x') RETURNING id`, hh, kairav).Scan(&raw))
	_, err := d.Sys.Exec(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
		direction, confidence, counterparty, merchant_key, registry_id, status) VALUES ($1, $2, $3, 'gp-1', '2026-11-12', 180400, 'debit', 0.9,
		'GOOGLE PLAY', 'googleplay', $4, 'pending')`, hh, kairav, raw, addOnCard.ID)
	must(err)

	md := "Credit Card No. : 437546XX5774\nStatement Date : 16/11/2026\nStatement Period : 17/10/2026 to 16/11/2026\n" +
		"Total Amount Due : 2,304.00\nMinimum Amount Due : 200.00\nPayment Due Date : 06/12/2026\n\n" +
		"| Date | Transaction Description | Card Holder | Amount | Dr/Cr |\n|---|---|---|---|---|\n" +
		"| 10/11/2026 | HP SERVICE CENTER SIONMUMBAI | NITIN JAYANTILAL SHETH | 500.00 | Dr |\n" +
		"| 12/11/2026 | GOOGLE PLAYMUMBAI | Kairav Nitin Sheth | 1,804.00 | Dr |\n"
	st, err := statement.Parse([]byte(md))
	must(err)
	must(db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		_, err := ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: dad,
			RegistryID: primary.ID, FileName: "infinia.pdf", Data: []byte(md), Statement: st})
		return err
	}))
	n, err := ingest.LinkAddOnCaptures(ctx, d.Sys)
	must(err)
	if n != 1 {
		t.Fatalf("linked %d captures", n)
	}
	var spentBy *int64
	var narr string
	must(d.Sys.QueryRow(ctx, `SELECT a.spent_by_member_id, e.narration FROM journal_entry e
		JOIN txn_attribution a ON a.entry_id = e.id WHERE e.household_id = $1 AND a.inferred->>'spent_by' = 'addon_holder'`, hh).Scan(&spentBy, &narr))
	if spentBy == nil || *spentBy != kairav || !strings.Contains(narr, "GOOGLE") {
		t.Fatalf("add-on line spent by %v (%s)", spentBy, narr)
	}
	var linked int
	must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM txn_proposal WHERE dedupe_key = 'gp-1' AND entry_id IS NOT NULL`).Scan(&linked))
	if linked != 1 {
		t.Fatal("the add-on holder's capture should wait on the statement's entry")
	}
	var dadLines int
	must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM txn_attribution WHERE household_id = $1 AND inferred->>'spent_by' = 'addon_holder'`, hh).Scan(&dadLines))
	if dadLines != 1 {
		t.Fatalf("only the add-on line is the holder's: %d", dadLines)
	}
}
