package ingest_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func monthCSV(from, to, opening, date, narr, amt, closing string) []byte {
	return []byte(strings.Join([]string{
		"Synthetic Bank Ltd",
		"Statement of account for XXXXXXXX2210",
		fmt.Sprintf("Period: %s to %s", from, to),
		"",
		"Date,Narration,Chq./Ref.No.,Value Dt,Withdrawal Amt.,Deposit Amt.,Closing Balance",
		fmt.Sprintf("%s,%s,,%s,\"%s\",,\"%s\"", date, narr, date, amt, closing),
		"",
		"Opening Balance,Dr Count,Cr Count,Debits,Credits,Closing Bal",
		fmt.Sprintf("\"%s\",1,0,\"%s\",0.00,\"%s\"", opening, amt, closing),
		"",
	}, "\n"))
}

// Statements read newest first, with alerts in the books from before any of them: the opening
// balance follows the earliest statement, and no balance is left off.
func TestSyncOpeningsAndVoids(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, dad, kairav int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad"); err != nil {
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
	var bank household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")})
		return
	}))
	sys := func(f func(tx pgx.Tx) error) { t.Helper(); must(db.InTx(ctx, d.Sys, f)) }
	var acc int64
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&acc)
	})
	// An alert from October, before any statement.
	sys(func(tx pgx.Tx) error {
		exp, err := ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedExpense)
		if err != nil {
			return err
		}
		_, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
			Narration: "alert", CreatedBy: "system", Postings: []ledger.Posting{{AccountID: acc, Paise: -100000}, {AccountID: exp, Paise: 100000}}})
		return err
	})
	imp := func(name string, data []byte) ingest.ImportResult {
		t.Helper()
		var res ingest.ImportResult
		must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
			res, err = ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: kairav,
				RegistryID: bank.ID, FileName: name, Data: data})
			return
		}))
		return res
	}
	check := func(wantGaps int) {
		t.Helper()
		sys(func(tx pgx.Tx) error {
			if _, err := ingest.SyncOpenings(ctx, tx, hh); err != nil {
				return err
			}
			gaps, err := ledger.CheckAssertions(ctx, tx, hh)
			if err != nil {
				return err
			}
			if len(gaps) != wantGaps {
				rows, _ := tx.Query(ctx, `SELECT e.id, e.entry_date::text, e.narration, p.amount_paise, coalesce(e.reverses_id,0) FROM journal_entry e JOIN posting p ON p.entry_id = e.id AND p.account_id = $1 ORDER BY e.entry_date, e.id`, acc)
				for rows.Next() {
					var id, a, rv int64
					var dt, n string
					rows.Scan(&id, &dt, &n, &a, &rv)
					t.Log(id, dt, n, a, rv)
				}
				rows.Close()
				t.Fatalf("gaps: %+v", gaps)
			}
			return nil
		})
	}
	dec := monthCSV("01/12/2026", "31/12/2026", "50,000.00", "05/12/2026", "UPI/Swiggy", "450.00", "49,550.00")
	if r := imp("dec.csv", dec); r.RowsNew != 1 {
		t.Fatalf("december: %+v", r)
	}
	check(0)
	nov := monthCSV("01/11/2026", "30/11/2026", "60,000.00", "10/11/2026", "NEFT rent", "10,000.00", "50,000.00")
	if r := imp("nov.csv", nov); r.RowsNew != 1 {
		t.Fatalf("november: %+v", r)
	}
	check(0)
	var bal int64
	sys(func(tx pgx.Tx) (err error) { bal, err = ledger.Balance(ctx, tx, acc, time.Time{}); return })
	if bal != 4955000 {
		t.Fatalf("bank: %d", bal)
	}
	// Running again changes nothing.
	sys(func(tx pgx.Tx) error {
		n, err := ingest.SyncOpenings(ctx, tx, hh)
		if n != 0 {
			t.Fatalf("second sync posted %d", n)
		}
		return err
	})

	// December's reading is taken back and read again: the line comes back on its own raw event,
	// counted once.
	sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO statement_void (raw_event_id, household_id, why)
			SELECT r.id, r.household_id, 'test' FROM raw_event r JOIN journal_entry e ON e.raw_event_id = r.id
			WHERE r.source_ref LIKE 'stmt:%' AND e.entry_date = '2026-12-05'`)
		return err
	})
	sys(func(tx pgx.Tx) error {
		n, err := ingest.ReverseVoided(ctx, tx, hh)
		if n != 1 {
			t.Fatalf("reversed %d", n)
		}
		return err
	})
	sys(func(tx pgx.Tx) (err error) { bal, err = ledger.Balance(ctx, tx, acc, time.Time{}); return })
	if bal != 5000000 {
		t.Fatalf("bank after taking the line back: %d", bal)
	}
	if r := imp("dec2.csv", append(dec, '\n')); r.RowsNew != 1 {
		t.Fatalf("december again: %+v", r)
	}
	sys(func(tx pgx.Tx) (err error) { bal, err = ledger.Balance(ctx, tx, acc, time.Time{}); return })
	if bal != 4955000 {
		t.Fatalf("bank after reading again: %d", bal)
	}
	check(0)
}

func creditCSV(from, to, opening, date, narr, amt, closing string) []byte {
	return []byte(strings.Join([]string{
		"Synthetic Bank Ltd",
		"Statement of account for XXXXXXXX2210",
		fmt.Sprintf("Period: %s to %s", from, to),
		"",
		"Date,Narration,Chq./Ref.No.,Value Dt,Withdrawal Amt.,Deposit Amt.,Closing Balance",
		fmt.Sprintf("%s,%s,,%s,,\"%s\",\"%s\"", date, narr, date, amt, closing),
		"",
		"Opening Balance,Dr Count,Cr Count,Debits,Credits,Closing Bal",
		fmt.Sprintf("\"%s\",0,1,0.00,\"%s\",\"%s\"", opening, amt, closing),
		"",
	}, "\n"))
}

// July's statement came first (its opening, ₹4,849, already counts June's interest valued 30 Jun),
// then June's, whose interest line is dated 1 Jul. July's opening sits inside June's period, so
// June's own balances decide that day: no gap.
func TestOpeningInsideOlderStatement(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, dad, kairav int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad"); err != nil {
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
	var bank household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")})
		return
	}))
	imp := func(name string, data []byte) {
		t.Helper()
		must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
			_, err := ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: kairav,
				RegistryID: bank.ID, FileName: name, Data: data})
			return err
		}))
	}
	imp("jul.csv", creditCSV("01/07/2026", "31/07/2026", "4,849.00", "25/07/2026", "UPI/Nimesh", "500.00", "5,349.00"))
	imp("jun.csv", creditCSV("01/06/2026", "01/07/2026", "4,823.00", "01/07/2026", "Interest paid till 30-JUN-2026", "26.00", "4,849.00"))
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		if _, err := ingest.SyncOpenings(ctx, tx, hh); err != nil {
			return err
		}
		gaps, err := ledger.CheckAssertions(ctx, tx, hh)
		if err != nil {
			return err
		}
		if len(gaps) != 0 {
			t.Fatalf("gaps: %+v", gaps)
		}
		return nil
	}))
}
