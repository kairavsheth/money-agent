package books_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/books"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// checker uses BEANCHECK_PYTHON (a Python with beancount installed), or skips.
func checker(t *testing.T) books.Checker {
	py := os.Getenv("BEANCHECK_PYTHON")
	if py == "" {
		py = "python3"
	}
	if err := exec.Command(py, "-c", "import beancount").Run(); err != nil {
		t.Skip("beancount not installed; set BEANCHECK_PYTHON")
	}
	return books.Checker{Command: []string{py, "beancheck.py"}}
}

type memStore map[string][]byte

func (m memStore) Put(_ context.Context, k string, b []byte) error { m[k] = b; return nil }

func TestNightly(t *testing.T) {
	chk := checker(t)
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
		hh, dad, err = household.Create(ctx, tx, "Sheth", "Dad")
		if err != nil {
			return err
		}
		code, err := household.CreateInvite(ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		k := make([]byte, 32)
		k[0] = 9
		dev, err := household.RegisterDevice(ctx, tx, code, k, "phone", nil)
		kairav = dev.MemberID
		return err
	}))
	l4 := "2210"
	var bank household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &l4})
		return
	}))
	imp := func(file string) {
		data, err := os.ReadFile("../../testdata/statements/" + file)
		must(err)
		must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
			_, err := ingest.ImportStatement(ctx, tx, ingest.ImportRequest{HouseholdID: hh, MemberID: kairav,
				RegistryID: bank.ID, Profile: "generic", FileName: file, Data: data})
			return err
		}))
	}
	imp("bank_nov.csv")
	imp("bank_nov_dec.csv")

	views := func(check func(string, db.Q) error) error {
		for _, m := range []int64{dad, kairav} {
			if err := db.AsMember(ctx, d.App, hh, m, func(tx pgx.Tx) error {
				return check(fmt.Sprintf("member:%d", m), tx)
			}); err != nil {
				return err
			}
		}
		return nil
	}
	store := memStore{}
	now := time.Date(2026, 12, 3, 2, 30, 0, 0, time.UTC)
	var reps []books.Report
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		reps, err = books.Nightly(ctx, tx, hh, chk, store, now, views)
		return
	}))
	if len(reps) != 3 {
		t.Fatalf("reports: %d", len(reps))
	}
	for _, r := range reps {
		if !r.OK() {
			t.Fatalf("%s not OK: %+v", r.Scope, r)
		}
	}
	file := string(store[fmt.Sprintf("books/%d/2026-12-03/household.beancount", hh)])
	if !strings.Contains(file, "2026-11-03 balance Assets:Bank:Synthetic-Bank-2210 134100.00 INR") {
		t.Fatalf("household file:\n%s", file)
	}
	// Dad's view is empty of Kairav's private account.
	if dadFile := string(store[fmt.Sprintf("books/%d/2026-12-03/member-%d.beancount", hh, dad)]); strings.Contains(dadFile, "Synthetic-Bank") {
		t.Fatalf("Dad's export shows Kairav's account:\n%s", dadFile)
	}
	// Export is deterministic.
	var again []byte
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		again, _, err = books.Export(ctx, tx, hh, "Sheth")
		return
	}))
	if string(again) != file {
		t.Fatal("export is not deterministic")
	}

	// A missing transaction fails bean-check's balance too, but is explained by Postgres: no books item.
	imp("bank_gap.csv")
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		reps, err = books.Nightly(ctx, tx, hh, chk, store, now, nil)
		return
	}))
	if len(reps[0].BeanErrors) != 1 || reps[0].BeanErrors[0].Kind != "BalanceError" {
		t.Fatalf("expected one balance error: %+v", reps[0])
	}
	var n int
	must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'books_mismatch'`).Scan(&n))
	if n != 0 {
		t.Fatalf("books_mismatch items: %d", n)
	}

	// A disagreement between the engines is reported.
	f, bal, err := func() ([]byte, map[string]int64, error) {
		var f []byte
		var b map[string]int64
		err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) { f, b, err = books.Export(ctx, tx, hh, "Sheth"); return })
		return f, b, err
	}()
	must(err)
	bal["Expenses:Uncategorized"] += 1
	rep, err := chk.Run(ctx, "household", f, bal)
	must(err)
	if len(rep.Diffs) != 1 || rep.Diffs[0].Account != "Expenses:Uncategorized" {
		t.Fatalf("diffs: %+v", rep.Diffs)
	}
}
