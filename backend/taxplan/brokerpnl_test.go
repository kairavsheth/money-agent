package taxplan_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/invest/pnlreport"
	"github.com/kairavsheth/money-agent/backend/taxplan"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// The broker's report, in rupees. AAA leaves buying charges out of cost and its profit is before
// all charges; BBB is worked out the same way as here; CCC is a sale with no contract note here.
// Synthetic data.
const brokerReport = `Symbol,ISIN,Entry Date,Exit Date,Quantity,Buy Value,Sell Value,Profit
AAA,INE000Z01017,2023-06-01,2025-08-01,20,20000.00,30000.00,10000.00
BBB,INE000Z01025,2025-10-01,2026-01-05,10,10020.00,12000.00,1960.00
CCC,INE000Z01033,2025-05-01,2025-12-01,5,500.00,600.00,100.00
DDD,INE000Z01041,2024-05-01,2024-12-01,5,500.00,600.00,100.00
`

const correctedReport = `Symbol,ISIN,Entry Date,Exit Date,Quantity,Buy Value,Sell Value,Profit
AAA,INE000Z01017,2023-06-01,2025-08-01,20,20000.00,30000.00,10000.00
BBB,INE000Z01025,2025-10-01,2026-01-05,10,10020.00,12000.00,1960.00
`

func TestBrokerPnL(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, asha int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		hh, asha, err = household.Create(ctx, tx, "Testers", "Asha")
		return
	}))
	last4 := "1234"
	var demat household.Account
	must(db.AsMember(ctx, d.App, hh, asha, func(tx pgx.Tx) (err error) {
		demat, err = household.CreateAccount(ctx, tx, hh, asha, household.Account{Kind: "demat", Institution: "Synth Broker", Last4: &last4})
		return
	}))
	const aaa, bbb = "INE000Z01017", "INE000Z01025"
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportContractNotes(ctx, tx, invest.ContractNoteRequest{HouseholdID: hh, ImporterID: asha,
			RegistryID: demat.ID, FileName: "notes.xml", Data: []byte("notes"), File: &contractnote.File{Broker: "synthbroker",
				Notes: []contractnote.Note{
					note("CN-1", "2023-06-01", aaa, "AAA", "buy", 100, 100000),
					note("CN-2", "2025-08-01", aaa, "AAA", "sell", 20, 150000),
					note("CN-3", "2025-10-01", bbb, "BBB", "buy", 10, 100000),
					note("CN-4", "2026-01-05", bbb, "BBB", "sell", 10, 120000),
				}}})
		return err
	}))
	check := func(report string) *taxplan.BrokerRecon {
		t.Helper()
		rep, err := pnlreport.Parse("pnl.csv", []byte(report))
		must(err)
		var r *taxplan.BrokerRecon
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
			r, err = taxplan.ReconcileBroker(ctx, tx, hh, asha, demat.ID, "2025-26", rep)
			return
		}))
		return r
	}
	open := func() int {
		var n int
		must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'broker_pnl_mismatch' AND status = 'open'`).Scan(&n))
		return n
	}

	r := check(brokerReport)
	if r.Matched != 1 || r.Explained != 1 || r.Unexplained != 1 || r.ItemsOpened != 1 || len(r.Groups) != 3 {
		t.Fatalf("%+v", r)
	}
	if len(r.Warnings) != 2 { // DDD is outside the year; the rules aren't approved
		t.Fatalf("warnings %q", r.Warnings)
	}
	a := r.Groups[0]
	// Ours: cost ₹20,004 (₹20 brokerage folded in), profit ₹9,976 after ₹20 selling brokerage.
	if a.Instrument != "AAA" || a.Status != "explained" || a.SaleValue.DiffPaise != 0 ||
		a.Cost.OursPaise != 2000400 || a.Cost.Explanation != "the broker's cost leaves out buying charges" ||
		a.Profit.OursPaise != 997600 || a.Profit.Explanation != "the broker's profit is before all charges" {
		t.Fatalf("AAA %+v %+v %+v", a, a.Cost, a.Profit)
	}
	if c := r.Groups[1]; c.ISIN != "INE000Z01033" || c.Status != "unexplained" || c.BrokerQty != "5" || c.OurQty != "0" {
		t.Fatalf("CCC %+v", c)
	}
	if b := r.Groups[2]; b.Instrument != "BBB" || b.Status != "match" {
		t.Fatalf("BBB %+v", b)
	}
	if open() != 1 {
		t.Fatal("one item")
	}
	if r := check(brokerReport); r.ItemsOpened != 0 || open() != 1 {
		t.Fatalf("again %+v", r)
	}
	if r := check(correctedReport); r.Unexplained != 0 || r.Resolved != 1 || open() != 0 {
		t.Fatalf("corrected %+v", r)
	}

	// With the rules approved the engine's cost is tried too, and nothing changes here (no lot is
	// from before 2018).
	approve(t, ctx, d)
	if r := check(correctedReport); r.Matched != 1 || r.Explained != 1 || len(r.Warnings) != 0 {
		t.Fatalf("approved %+v", r)
	}

	// A quantity that disagrees can't be explained by method.
	short := `Symbol,ISIN,Exit Date,Quantity,Sell Value,Profit
AAA,INE000Z01017,2025-08-01,19,28500,9500
`
	if r := check(short); r.Unexplained != 2 || r.Groups[0].Problem != "the broker reports 19 units sold, here 20" {
		t.Fatalf("short %+v", r.Groups)
	}
}
