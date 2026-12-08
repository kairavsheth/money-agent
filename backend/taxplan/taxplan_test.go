package taxplan_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/rules"
	"github.com/kairavsheth/money-agent/backend/taxplan"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func p64(v int64) *int64 { return &v }

// note is one synthetic contract note with one trade.
func note(no, on, isin, symbol, side string, qty, ratePaise int64) contractnote.Note {
	amount := qty * ratePaise
	obligation := amount
	if side == "buy" {
		obligation = -amount
	}
	const brokerage, stt = 2000, 1000
	n := contractnote.Note{Investor: "ASHA TESTER", ClientCode: "ZZ1234", TradeDate: day(on), ContractNo: no,
		Trades: []contractnote.Trade{{ISIN: isin, Symbol: symbol, SecurityName: symbol + " Ltd", Side: side, Qty: qty,
			Rate: ratePaise * 100, Amount: amount, Exchange: "NSE"}},
		Charges: []contractnote.Charge{
			{Kind: "brokerage", Name: "Brokerage", Paise: brokerage, Deductible: true, Split: contractnote.SplitEvenly},
			{Kind: "stt", Name: "Securities Transaction Tax", Paise: stt, Split: contractnote.SplitProportional},
		},
		Obligation: p64(obligation), NetObligation: p64(obligation - brokerage - stt)}
	contractnote.AssignDedupeKeys("synthbroker", &n)
	return n
}

// at is 09:00 IST on a day.
func at(s string) time.Time { return day(s).Add(-5*time.Hour - 30*time.Minute + 9*time.Hour) }

func TestRemindersAndFilingPack(t *testing.T) {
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
					note("CN-1", "2023-06-01", aaa, "AAA", "buy", 100, 100000), // 100 @ ₹1,000
					note("CN-2", "2025-08-01", aaa, "AAA", "sell", 20, 150000), // long-term gain ~₹10,000
					note("CN-3", "2025-10-01", bbb, "BBB", "buy", 10, 100000),
					note("CN-4", "2026-01-05", bbb, "BBB", "sell", 10, 120000), // short-term gain ~₹2,000
				}}})
		return err
	}))
	taxplan.HarvestNudges = true
	defer func() { taxplan.HarvestNudges = false }()
	remind := func(on string) *taxplan.RemindResult {
		t.Helper()
		var r *taxplan.RemindResult
		must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
			r, err = taxplan.Remind(ctx, tx, hh, at(on))
			return
		}))
		return r
	}
	count := func(kind string) int {
		var n int
		must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = $1`, kind).Scan(&n))
		return n
	}

	// Outside the harvesting window and away from an instalment: nothing.
	if r := remind("2025-11-20"); r.HarvestItems+r.AdvanceItems != 0 {
		t.Fatalf("November: %+v", r)
	}
	// Before the rules are approved the plan is blocked (said once a year), and advance tax waits for
	// its schedule.
	r := remind("2026-03-02")
	if r.HarvestItems != 1 || r.AdvanceItems != 0 || len(r.Notes) != 1 || !strings.Contains(r.Notes[0], "advance-tax") {
		t.Fatalf("unapproved: %+v", r)
	}
	if r := remind("2026-03-15"); r.HarvestItems != 0 {
		t.Fatalf("blocked twice: %+v", r)
	}

	approve(t, ctx, d)
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		if err := invest.SetPrice(ctx, tx, aaa, day("2026-03-01"), "150000"); err != nil {
			return err
		}
		return invest.SetPrice(ctx, tx, aaa, day("2026-03-01"), "150000") // replacing is fine
	}))

	// 80 units of AAA left, ₹500 of gain each; most of the ₹1.25 lakh exemption is unused.
	r = remind("2026-03-02")
	if r.HarvestItems != 1 {
		t.Fatalf("harvest: %+v", r)
	}
	var title string
	must(d.Sys.QueryRow(ctx, `SELECT title FROM inbox_item WHERE kind = 'tax_harvest' AND dedupe_key LIKE 'harvest:%'`).Scan(&title))
	if !strings.Contains(title, "tax-free") {
		t.Fatalf("harvest title %q", title)
	}
	var plan struct {
		Gains []struct {
			Qty string `json:"qty"`
		} `json:"gains"`
	}
	must(d.Sys.QueryRow(ctx, `SELECT payload FROM inbox_item WHERE kind = 'tax_harvest' AND dedupe_key LIKE 'harvest:%'`).Scan(&plan))
	if len(plan.Gains) != 1 || plan.Gains[0].Qty != "80" {
		t.Fatalf("plan %+v", plan)
	}
	if r := remind("2026-03-05"); r.HarvestItems != 0 {
		t.Fatalf("same checkpoint again: %+v", r)
	}

	// Five days before the 15 March instalment, with short-term tax owed: a reminder and a stored run.
	r = remind("2026-03-10")
	if r.AdvanceItems != 1 || len(r.AdvanceRunIDs) != 1 {
		t.Fatalf("advance tax: %+v", r)
	}
	must(d.Sys.QueryRow(ctx, `SELECT title FROM inbox_item WHERE kind = 'advance_tax'`).Scan(&title))
	if !strings.Contains(title, "100% of this year's tax is due by 15 Mar") || !strings.Contains(title, "realised so far") {
		t.Fatalf("advance title %q", title)
	}
	if r := remind("2026-03-11"); r.AdvanceItems != 0 {
		t.Fatalf("advance twice: %+v", r)
	}
	if count("advance_tax") != 1 {
		t.Fatal("one advance-tax item")
	}

	var p *taxplan.Pack
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		p, err = taxplan.FilingPack(ctx, tx, hh, asha, "2025-26")
		return
	}))
	// STT of the three notes inside the year.
	if p.RunID == 0 || len(p.Schedule) != 2 || p.STTPaise != 3000 || len(p.Dividends) != 5 || p.Owner != "Asha" {
		t.Fatalf("pack %+v", p)
	}
	for _, row := range p.Schedule {
		if row.Section != "Section" || row.Term == "blocked" {
			t.Fatalf("row %+v", row)
		}
	}
	if p.CapitalGains.TotalTaxPaise == nil || *p.CapitalGains.TotalTaxPaise <= 0 {
		t.Fatalf("tax %+v", p.CapitalGains)
	}
	if !p.Dividends[0].From.Equal(day("2025-04-01")) || !p.Dividends[0].To.Equal(day("2025-06-15")) ||
		!p.Dividends[4].From.Equal(day("2026-03-16")) {
		t.Fatalf("periods %+v", p.Dividends)
	}
	var kind string
	must(d.Sys.QueryRow(ctx, `SELECT kind FROM tax_run WHERE id = $1`, p.RunID).Scan(&kind))
	if kind != "itr_summary" {
		t.Fatalf("run kind %q", kind)
	}
	var buf bytes.Buffer
	must(p.WriteScheduleCSV(&buf))
	if lines := strings.Count(buf.String(), "\n"); lines != 3 || !strings.Contains(buf.String(), aaa) {
		t.Fatalf("csv:\n%s", buf.String())
	}
}

func TestAMFIPrices(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	if _, err := d.Sys.Exec(ctx, `INSERT INTO instrument (isin, name, asset_class, listed) VALUES ('INF000Z01AB1', 'Synthetic Fund', 'equity_mf', false)`); err != nil {
		t.Fatal(err)
	}
	file := "Scheme Code;ISIN Div Payout/ ISIN Growth;ISIN Div Reinvestment;Scheme Name;Net Asset Value;Date\n\n" +
		"Open Ended Schemes(Equity Scheme - Large Cap Fund)\n\nSynthetic Mutual Fund\n\n" +
		"100001;INF000Z01AB1;-;Synthetic Fund - Growth;45.1234;06-Mar-2026\n" +
		"100002;INF000Z01XX9;-;Other Fund;12.5;06-Mar-2026\n" +
		"100003;INF000Z01YY8;-;Closed Fund;N.A.;06-Mar-2026\n"
	var n int
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		n, err = invest.RecordAMFI(ctx, tx, []byte(file))
		return
	}); err != nil || n != 1 {
		t.Fatalf("recorded %d: %v", n, err)
	}
	var price string
	if err := d.Sys.QueryRow(ctx, `SELECT price_paise::text FROM instrument_price WHERE source = 'amfi'`).Scan(&price); err != nil || price != "4512.3400" {
		t.Fatalf("price %q %v", price, err)
	}
}

// approve cites every draft rule against a synthetic source and activates it, as the owner would
// with the real text. The listed-only fund-unit seeds give way to 031's drafts.
func approve(t *testing.T, ctx context.Context, d *testdb.DB) {
	t.Helper()
	text := "SYNTHETIC SOURCE TEXT FOR TESTS. Section A, B, C, D, E."
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		src, err := rules.AddSource(ctx, tx, "manual", "test source", "", text)
		if err != nil {
			return err
		}
		ds, err := rules.Drafts(ctx, tx)
		if err != nil {
			return err
		}
		for _, x := range ds {
			if x.Key == "cg.rate.equity_oriented_fund_unit" && !strings.Contains(string(x.Value), "unlisted") {
				continue
			}
			if err := rules.Cite(ctx, tx, x.ID, src, "Section", "Section"); err != nil {
				return err
			}
			if err := rules.Activate(ctx, tx, x.ID, "test owner"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
