package ais_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/ais"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// A synthetic AIS text layer (made-up reporters, TANs and figures).
const sample = `Annual Information Statement (AIS)
Financial Year 2025-26  Assessment Year 2026-27
PAN ABCDE1234F   Name DAD SYNTHETIC
Part A General Information
Part B1 Information relating to tax deducted or collected at source
SR. NO. INFORMATION CODE INFORMATION DESCRIPTION INFORMATION SOURCE COUNT AMOUNT
1 TDS-192 Salary received (Section 192) ACME SOFTWARE PRIVATE LIMITED (BLRA12345B) 12 18,00,000.00 1,85,000.00
2 TDS-194 Dividend (Section 194) INFOSYS LIMITED (BLRI01234C) 1 1,370.00 137.00
Part B2 Information relating to specified financial transaction (SFT)
1 SFT-015 Dividend income INFOSYS LIMITED (AAACI1234C) 1 1,370.00
2 SFT-015 Dividend income ITC LIMITED (AAACI5678D) 1 850.00
3 SFT-016(IN) Interest from savings bank SYNTHETIC BANK
LIMITED (AAACS1234D) 4 2,150.00
4 SFT-017 Sale of securities and units of mutual fund SYNTHETIC BROKING LIMITED (AAACZ1234E) 2 2,45,000.00
`

func TestParse(t *testing.T) {
	st, err := ais.Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if st.FY != "2025-26" || st.PAN != "ABCDE1234F" || len(st.Lines) != 6 {
		t.Fatalf("%+v", st)
	}
	want := []struct {
		code, cat, src string
		paise, tds     int64
	}{
		{"TDS-192", ais.Salary, "ACME SOFTWARE PRIVATE LIMITED", 180000000, 18500000},
		{"TDS-194", ais.Dividend, "INFOSYS LIMITED", 137000, 13700},
		{"SFT-015", ais.Dividend, "INFOSYS LIMITED", 137000, 0},
		{"SFT-015", ais.Dividend, "ITC LIMITED", 85000, 0},
		{"SFT-016(IN)", ais.InterestSavings, "SYNTHETIC BANK LIMITED", 215000, 0},
		{"SFT-017", ais.SecuritiesSale, "SYNTHETIC BROKING LIMITED", 24500000, 0},
	}
	for i, w := range want {
		l := st.Lines[i]
		if l.Code != w.code || l.Category != w.cat || l.Source != w.src || l.AmountPaise != w.paise || l.TDSPaise != w.tds {
			t.Errorf("line %d: %+v, want %+v", i, l, w)
		}
	}
	if _, err := ais.Parse([]byte("Account statement for November")); err != ais.ErrNotAIS {
		t.Fatalf("not ais: %v", err)
	}
}

func TestReconcile(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dad, bankAcc int64
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) { hh, dad, err = household.Create(ctx, tx, "Test", "Dad"); return }))
	must(db.AsMember(ctx, d.App, hh, dad, func(tx pgx.Tx) error {
		last4 := "2210"
		a, err := household.CreateAccount(ctx, tx, hh, dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&bankAcc)
	}))
	// The books: Infosys's dividend found and booked; savings interest of ₹2,150 over the year.
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		inc, err := ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedIncome)
		if err != nil {
			return err
		}
		for _, x := range []struct {
			day  string
			amt  int64
			narr string
		}{{"2025-06-30", 100000, "INT.PD 01-04-25 TO 30-06-25"}, {"2025-09-30", 115000, "Credit Interest Capitalised"}} {
			dt, _ := time.Parse("2006-01-02", x.day)
			if _, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: dt, Narration: x.narr, CreatedBy: "system",
				Postings: []ledger.Posting{{AccountID: bankAcc, Paise: x.amt}, {AccountID: inc, Paise: -x.amt}}}); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO dividend (household_id, member_id, company, company_key, pay_date, gross_paise, tds_paise, net_paise,
			status, source, dedupe_key) VALUES ($1, $2, 'Infosys Ltd', 'infosys', '2025-10-28', 137000, 13700, 123300, 'received', 'message', 'x1')`, hh, dad)
		return err
	}))
	st, err := ais.Parse([]byte(sample))
	must(err)
	now := time.Date(2026, 6, 10, 9, 0, 0, 0, time.UTC)
	var res *ais.ImportResult
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		res, err = ais.Import(ctx, tx, hh, dad, []byte(sample), nil, st, now)
		return
	}))
	// Infosys and the savings interest match; ITC (₹850, never seen) and the ₹2.45 lakh of sales (none in the books) don't.
	if res.Checks.Matched != 2 || res.Checks.Mismatched != 2 || res.Checks.Cards != 2 {
		t.Fatalf("%+v", res.Checks)
	}
	var titles []string
	rows, err := d.Sys.Query(ctx, `SELECT title FROM inbox_item WHERE kind = 'ais_mismatch' AND status = 'open' ORDER BY id`)
	must(err)
	titles, err = pgx.CollectRows(rows, pgx.RowTo[string])
	must(err)
	if titles[0] != "AIS shows ₹850 of dividends from ITC LIMITED for 2025-26; your books have ₹0" {
		t.Fatalf("%v", titles)
	}
	// Re-importing the same file changes nothing.
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		res, err = ais.Import(ctx, tx, hh, dad, []byte(sample), nil, st, now)
		return
	}))
	if !res.AlreadyDone || res.Checks.Cards != 0 {
		t.Fatalf("again %+v", res)
	}
	// "AIS is right" settles it and the card goes.
	var id int64
	must(d.Sys.QueryRow(ctx, `SELECT id FROM ais_check WHERE source_key = 'itc'`).Scan(&id))
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error { _, err := ais.Answer(ctx, tx, hh, dad, id, "ais"); return err }))
	var sum *ais.Summary
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) { sum, err = ais.Load(ctx, tx, hh, dad, "2025-26"); return }))
	if sum.Open != 1 || sum.TDSPaise != 18500000+13700 || len(sum.Listed) != 1 {
		t.Fatalf("%+v", sum)
	}
	for _, c := range sum.Checks {
		if c.ID == id && (c.Status != "ais_right" || c.UsePaise != 85000) {
			t.Fatalf("%+v", c)
		}
	}
	// A rerun keeps the answer.
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) { _, err = ais.Reconcile(ctx, tx, hh, dad, "2025-26", now); return }))
	var status string
	must(d.Sys.QueryRow(ctx, `SELECT status FROM ais_check WHERE id = $1`, id).Scan(&status))
	if status != "ais_right" {
		t.Fatal(status)
	}
}
