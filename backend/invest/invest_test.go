package invest_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/rules"
	"github.com/kairavsheth/money-agent/backend/tax"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func date(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func p64(v int64) *int64 { return &v }

const isin = "INE000Z01017" // synthetic

// note builds a synthetic contract note that reconciles: obligation = sells - buys, net =
// obligation - charges.
func note(no, day string, side string, qty, ratePaise int64, brokerage, stt int64) contractnote.Note {
	amount := qty * ratePaise
	obligation := amount
	if side == "buy" {
		obligation = -amount
	}
	n := contractnote.Note{Investor: "ASHA TESTER", ClientCode: "ZZ1234", TradeDate: date(day), ContractNo: no,
		Trades: []contractnote.Trade{{ISIN: isin, Symbol: "SYNTHCO", SecurityName: "Synthetic Co Ltd", Side: side, Qty: qty,
			Rate: ratePaise * 100, Amount: amount, Exchange: "NSE"}},
		Charges: []contractnote.Charge{
			{Kind: "brokerage", Name: "Brokerage", Paise: brokerage, Deductible: true, Split: contractnote.SplitEvenly},
			{Kind: "stt", Name: "Securities Transaction Tax", Paise: stt, Deductible: false, Split: contractnote.SplitProportional},
		},
		Obligation: p64(obligation), NetObligation: p64(obligation - brokerage - stt)}
	contractnote.AssignDedupeKeys("synthbroker", &n)
	return n
}

type fixture struct {
	t      *testing.T
	d      *testdb.DB
	hh     int64
	asha   int64
	demat  household.Account
	ctx    context.Context
	gainAc string
}

func setup(t *testing.T) *fixture {
	d := testdb.New(t)
	f := &fixture{t: t, d: d, ctx: context.Background()}
	f.must(db.InTx(f.ctx, d.Sys, func(tx pgx.Tx) (err error) {
		f.hh, f.asha, err = household.Create(f.ctx, tx, "Testers", "Asha")
		return
	}))
	last4 := "1234"
	f.must(db.AsMember(f.ctx, d.App, f.hh, f.asha, func(tx pgx.Tx) (err error) {
		f.demat, err = household.CreateAccount(f.ctx, tx, f.hh, f.asha, household.Account{Kind: "demat", Institution: "Synth Broker", Last4: &last4})
		return
	}))
	return f
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) importNotes(name string, notes ...contractnote.Note) *invest.ContractNoteResult {
	f.t.Helper()
	var res *invest.ContractNoteResult
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
		res, err = invest.ImportContractNotes(f.ctx, tx, invest.ContractNoteRequest{HouseholdID: f.hh, ImporterID: f.asha,
			RegistryID: f.demat.ID, FileName: name, Data: []byte(name), File: &contractnote.File{Broker: "synthbroker", Notes: notes}})
		return
	}))
	return res
}

func (f *fixture) balances() map[string]int64 {
	var b map[string]int64
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
		b, err = ledger.Balances(f.ctx, tx, f.hh)
		return
	}))
	return b
}

func (f *fixture) scalar(sql string, args ...any) int64 {
	var v int64
	f.must(f.d.Sys.QueryRow(f.ctx, sql, args...).Scan(&v))
	return v
}

func TestContractNotesFIFOAndLateTrades(t *testing.T) {
	f := setup(t)
	buyJan := note("CN-001", "2024-01-10", "buy", 10, 10000, 2000, 1000) // 10 @ 100
	sellSep := note("CN-003", "2024-09-10", "sell", 15, 15000, 2000, 2250)

	r := f.importNotes("first.xml", buyJan, sellSep)
	if r.NotesNew != 2 || r.TradesNew != 2 {
		t.Fatalf("%+v", r)
	}
	// 15 sold, 10 known: the sale is short, so no gain is booked and the owner is asked.
	if n := f.scalar(`SELECT count(*) FROM inbox_item WHERE kind = 'missing_acquisition'`); n != 1 {
		t.Fatalf("missing acquisition items: %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM sale_booking`); n != 0 {
		t.Fatal("a short sale must not be booked")
	}
	if again := f.importNotes("first.xml", buyJan, sellSep); !again.AlreadyDone {
		t.Fatal("same file twice")
	}
	if dup := f.importNotes("other-copy.xml", buyJan); dup.NotesNew != 0 || len(dup.Duplicates) != 1 {
		t.Fatalf("same contract number in another file: %+v", dup)
	}

	// The missing March buy arrives late: FIFO is replayed and the sale is booked.
	f.importNotes("march.xml", note("CN-002", "2024-03-10", "buy", 5, 12000, 1000, 600))
	if n := f.scalar(`SELECT count(*) FROM disposal`); n != 2 {
		t.Fatalf("disposals: %d", n)
	}
	// Cost: 10 @ 100 + 20 brokerage, 5 @ 120 + 10 brokerage. Proceeds 2250 - 20 brokerage.
	gain := f.scalar(`SELECT gain_paise FROM sale_booking`)
	if gain != (225000-2000)-(102000+61000) {
		t.Fatalf("gain %d", gain)
	}
	b := f.balances()
	if b["Assets:Demat:Synth-Broker-1234"] != 0 {
		t.Fatalf("everything sold, holdings at cost should be 0: %v", b)
	}
	if b["Income:Capital-Gains:Asha"] != -gain {
		t.Fatalf("gains account %v", b)
	}
	if b["Expenses:Investments:Asha:STT"] != 1000+2250+600 {
		t.Fatalf("STT %v", b)
	}
	// The broker's funds account: what the three notes say is owed to and by the broker.
	if b["Assets:Broker:Synth-Broker:ZZ1234:Funds"] != -103000+220750-61600 {
		t.Fatalf("clearing %v", b)
	}

	// A re-costed sale reverses its entry and posts again, never edits.
	f.importNotes("feb.xml", note("CN-0015", "2024-02-10", "buy", 5, 8000, 0, 400))
	newGain := f.scalar(`SELECT gain_paise FROM sale_booking`)
	if newGain != (225000-2000)-(102000+40000) {
		t.Fatalf("re-costed gain %d", newGain)
	}
	if n := f.scalar(`SELECT count(*) FROM journal_entry WHERE reverses_id IS NOT NULL`); n != 1 {
		t.Fatalf("reversals: %d", n)
	}
	if b := f.balances(); b["Assets:Demat:Synth-Broker-1234"] != 61000 {
		t.Fatalf("5 March units left at cost: %v", b)
	}

	// Row-level security: the holdings are the owner's.
	var qty string
	f.must(db.AsMember(f.ctx, f.d.App, f.hh, f.asha, func(tx pgx.Tx) error {
		return tx.QueryRow(f.ctx, `SELECT qty::text FROM v_holdings`).Scan(&qty)
	}))
	if qty != "5.000000" {
		t.Fatalf("holdings %s", qty)
	}
}

func TestContractNoteChecks(t *testing.T) {
	f := setup(t)
	bad := note("CN-9", "2024-01-10", "buy", 10, 10000, 2000, 1000)
	bad.NetObligation = p64(*bad.NetObligation - 500)
	err := db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportContractNotes(f.ctx, tx, invest.ContractNoteRequest{HouseholdID: f.hh, ImporterID: f.asha,
			RegistryID: f.demat.ID, Data: []byte("x"), File: &contractnote.File{Broker: "synthbroker", Notes: []contractnote.Note{bad}}})
		return err
	})
	var ie *invest.IssuesError
	if !errors.As(err, &ie) || !errors.Is(err, invest.ErrBadDocument) {
		t.Fatalf("a note that does not reconcile must be refused: %v", err)
	}
	// A price printed to the paisa drifts with quantity: 24 units 8 paise off still imports, booked
	// at the note's own net.
	rounded := note("CN-11", "2024-01-10", "buy", 24, 128887, 2000, 1000)
	rounded.Obligation = p64(*rounded.Obligation + 8)
	rounded.NetObligation = p64(*rounded.NetObligation + 8)
	err = db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportContractNotes(f.ctx, tx, invest.ContractNoteRequest{HouseholdID: f.hh, ImporterID: f.asha,
			RegistryID: f.demat.ID, Data: []byte("r"), File: &contractnote.File{Broker: "synthbroker", Notes: []contractnote.Note{rounded}}})
		return err
	})
	if err != nil {
		t.Fatalf("rounding within the printed price's precision must import: %v", err)
	}
	other := note("CN-10", "2024-01-10", "buy", 10, 10000, 2000, 1000)
	other.ClientCode = "ZZ9999"
	err = db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportContractNotes(f.ctx, tx, invest.ContractNoteRequest{HouseholdID: f.hh, ImporterID: f.asha,
			RegistryID: f.demat.ID, Data: []byte("y"), File: &contractnote.File{Broker: "synthbroker", Notes: []contractnote.Note{other}}})
		return err
	})
	if !errors.Is(err, invest.ErrBadDocument) || !strings.Contains(err.Error(), "client code") {
		t.Fatalf("another account's note must be refused: %v", err)
	}
	// A demat account registered from a CAS carries its BO ID, not the client code: a masked PAN
	// that fits the owner's vouches for the note; one that doesn't still refuses it.
	other.PAN = "AB******9X"
	err = db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportContractNotes(f.ctx, tx, invest.ContractNoteRequest{HouseholdID: f.hh, ImporterID: f.asha,
			RegistryID: f.demat.ID, OwnerPAN: "ABQPS1239Z", Data: []byte("z"), File: &contractnote.File{Broker: "synthbroker", Notes: []contractnote.Note{other}}})
		return err
	})
	if !errors.Is(err, invest.ErrBadDocument) {
		t.Fatalf("a PAN that doesn't fit must not vouch: %v", err)
	}
	err = db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportContractNotes(f.ctx, tx, invest.ContractNoteRequest{HouseholdID: f.hh, ImporterID: f.asha,
			RegistryID: f.demat.ID, OwnerPAN: "ABQPS1239X", Data: []byte("z"), File: &contractnote.File{Broker: "synthbroker", Notes: []contractnote.Note{other}}})
		return err
	})
	if err != nil {
		t.Fatalf("the owner's PAN vouches for a note whose client code isn't the account's number: %v", err)
	}
}

// approveSeeds cites synthetic source text on the draft seeds a run needs and activates them, as
// the owner would through the rule workflow.
func approveSeeds(t *testing.T, f *fixture) {
	text := "SYNTHETIC SOURCE TEXT FOR TESTS. Section A: holding periods. Section B: rates. Section C: exemption. Section D: cess. Section E: classification."
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		src, err := rules.AddSource(f.ctx, tx, "manual", "test source", "", text)
		if err != nil {
			return err
		}
		if err := rules.Cite(f.ctx, tx, 1, src, "x", "not in the text"); !errors.Is(err, rules.ErrInvalid) {
			t.Fatalf("a quote outside the text must be refused: %v", err)
		}
		ds, err := rules.Drafts(f.ctx, tx)
		if err != nil {
			return err
		}
		for _, d := range ds {
			// The listed-only equity fund seeds of schema.sql are replaced by 031's drafts.
			if d.Key == "cg.rate.equity_oriented_fund_unit" && !strings.Contains(string(d.Value), "unlisted") {
				continue
			}
			if err := rules.Cite(f.ctx, tx, d.ID, src, "Section", "Section"); err != nil {
				return err
			}
			if err := rules.Activate(f.ctx, tx, d.ID, "test owner"); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestCapitalGainsRunFromImportedTrades(t *testing.T) {
	f := setup(t)
	// The schema's golden rows pass on the draft seeds before anything is approved.
	var ids []int64
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		ds, err := rules.Drafts(f.ctx, tx)
		for _, d := range ds {
			ids = append(ids, d.ID)
		}
		if err != nil {
			return err
		}
		res, err := rules.RunGolden(f.ctx, tx, rules.Proposed{Q: tx, Drafts: ids})
		if err != nil {
			return err
		}
		if len(res) != 2 {
			t.Fatalf("golden rows: %+v", res)
		}
		for _, g := range res {
			if !g.Passed {
				t.Errorf("golden %q: got %v want %v %s", g.Name, g.Got, g.Expected, g.Error)
			}
		}
		return nil
	}))

	f.importNotes("a.xml",
		note("CN-1", "2023-01-10", "buy", 100, 100000, 0, 0), // 100 @ 1000
		note("CN-2", "2024-07-22", "sell", 50, 300000, 0, 0), // LTCG 1L at 10%
		note("CN-3", "2024-09-02", "sell", 50, 300000, 0, 0), // LTCG 1L at 12.5%
		note("CN-4", "2024-10-01", "buy", 10, 100000, 0, 0),  // short-term lot
		note("CN-5", "2024-10-01", "sell", 5, 110000, 0, 0),  // intraday: speculative
	)
	// Without approved rules the run is blocked, never defaulted.
	var run *tax.Run
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
		run, err = tax.RunCapitalGains(f.ctx, tx, f.hh, f.asha, "2024-25")
		return
	}))
	if run.Result.Complete || run.Result.TaxPaise != nil || len(run.Result.Blocked) != 2 {
		t.Fatalf("no approved rules: %+v", run.Result)
	}
	approveSeeds(t, f)
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
		run, err = tax.RunCapitalGains(f.ctx, tx, f.hh, f.asha, "2024-25")
		return
	}))
	r := run.Result
	if !r.Complete || len(r.Excluded) != 1 {
		t.Fatalf("%+v", r)
	}
	// 1.25L exemption to the 12.5% gains first: 75k left at 10% = 7,500; cess 300.
	if *r.TaxPaise != 750000 || *r.CessPaise != 30000 {
		t.Fatalf("tax %d cess %d", *r.TaxPaise, *r.CessPaise)
	}
	if len(r.RuleVersionIDs) == 0 || f.scalar(`SELECT count(*) FROM tax_run WHERE member_id = $1`, f.asha) != 2 {
		t.Fatal("runs must be stored with their rule versions")
	}
}

func TestImportCAS(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("poppler not installed")
	}
	f := setup(t)
	read := func(name string) []byte {
		b, err := os.ReadFile("../../testdata/cas/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	imp := func(name string) *invest.CASResult {
		data := read(name)
		st, _, err := cas.Read(f.ctx, data, []string{"ABCDE1234F"}, statement.PDFTools{})
		f.must(err)
		var res *invest.CASResult
		f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
			res, err = invest.ImportCAS(f.ctx, tx, invest.CASRequest{HouseholdID: f.hh, ImporterID: f.asha, OwnerID: f.asha,
				OwnerPAN: "ABCDE1234F", FileName: name, Data: data, Statement: st})
			return
		}))
		return res
	}
	r1 := imp("cas_2025h1.pdf")
	if r1.RowsNew == 0 || r1.TradesNew == 0 || r1.Folios != 4 {
		t.Fatalf("%+v", r1)
	}
	if again := imp("cas_2025h1.pdf"); !again.AlreadyDone {
		t.Fatal("same CAS twice")
	}
	imp("cas_2025h2.pdf")
	// Every closing balance printed must match the units the trades leave, unless the statement
	// opened with units bought before it (then the owner is asked for an earlier CAS).
	var mismatches, openings int64
	mismatches = f.scalar(`SELECT count(*) FROM inbox_item WHERE kind = 'holdings_mismatch'`)
	openings = f.scalar(`SELECT count(*) FROM inbox_item WHERE kind = 'missing_acquisition'`)
	if mismatches != 0 || openings < 4 {
		var titles []string
		rows, _ := f.d.Sys.Query(f.ctx, `SELECT title FROM inbox_item`)
		for rows.Next() {
			var s string
			rows.Scan(&s)
			titles = append(titles, s)
		}
		rows.Close()
		t.Fatalf("holdings mismatches beyond unknown openings: %v", titles)
	}
	// The ledger balances: every entry sums to zero (enforced) and the fund holdings are at cost.
	b := f.balances()
	var holdings int64
	for name, v := range b {
		if strings.HasPrefix(name, "Assets:Investments:Asha:MF:") {
			holdings += v
		}
	}
	lotCost := f.scalar(`SELECT COALESCE(SUM(ROUND(cost_paise * qty_remaining / qty_original)), 0)::bigint FROM lot`)
	if d := holdings - lotCost; d < -5 || d > 5 {
		t.Fatalf("fund holdings %d vs remaining lot cost %d", holdings, lotCost)
	}
	// A CAS for another PAN is refused.
	data := read("cas_2025h1.pdf")
	st, _, _ := cas.Read(f.ctx, data, []string{"ABCDE1234F"}, statement.PDFTools{})
	err := db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportCAS(f.ctx, tx, invest.CASRequest{HouseholdID: f.hh, ImporterID: f.asha, OwnerID: f.asha,
			OwnerPAN: "ZZZZZ9999Z", Data: data, Statement: st})
		return err
	})
	if !errors.Is(err, invest.ErrBadDocument) {
		t.Fatalf("other PAN: %v", err)
	}
}

// The funds view lists every line of a funds account with the balance after it, and each balance
// the broker reported next to the books that day.
func TestFundsView(t *testing.T) {
	f := setup(t)
	f.importNotes("a.pdf", note("CN-020", "2024-09-10", "sell", 5, 15000, 2000, 2250), note("CN-021", "2024-09-20", "buy", 2, 10000, 2000, 1000))
	reg := f.scalar(`SELECT registry_id FROM broker_funds WHERE household_id = $1 LIMIT 1`, f.hh)
	var raw int64
	f.must(f.d.Sys.QueryRow(f.ctx, `INSERT INTO raw_event (household_id, source, source_ref, received_at, body_redacted, content_sha256)
		VALUES ($1, 'manual', 'fs1', now(), 'x', 'fs1') RETURNING id`, f.hh).Scan(&raw))
	_, err := f.d.Sys.Exec(f.ctx, `INSERT INTO funds_statement (household_id, funds_registry_id, raw_event_id, as_of, closing_paise)
		VALUES ($1, $2, $3, '2024-09-15', 100), ($1, $2, $3, '2024-09-01', 0)`, f.hh, reg, raw)
	f.must(err)
	v, err := invest.ViewFunds(f.ctx, f.d.Sys, reg)
	f.must(err)
	if len(v.Lines) != 2 || v.Lines[0].Date != "2024-09-20" || v.Lines[0].BalancePaise != v.BalancePaise ||
		v.Lines[1].BalancePaise != v.Lines[1].AmountPaise || v.Lines[0].BalancePaise != v.Lines[1].BalancePaise+v.Lines[0].AmountPaise {
		t.Fatalf("lines: %+v", v.Lines)
	}
	if len(v.Reports) != 2 || v.Reports[0].Date != "2024-09-15" || v.Reports[0].BooksPaise != v.Lines[1].BalancePaise ||
		v.Reports[0].GapPaise != 100-v.Lines[1].BalancePaise || v.Reports[1].BooksPaise != 0 {
		t.Fatalf("reports: %+v", v.Reports)
	}
	if _, err := invest.ViewFunds(f.ctx, f.d.Sys, 999999); !errors.Is(err, invest.ErrNoFunds) {
		t.Fatalf("missing: %v", err)
	}
}

// A note's separately billed DP charges move from the funds account to DP-Charges, once, even when
// the same file comes back later (an older reader skipped the page).
func TestContractNoteDPChargesPage(t *testing.T) {
	f := setup(t)
	sell := note("CN-010", "2024-09-10", "sell", 5, 15000, 2000, 2250)
	f.importNotes("plain.pdf", sell)
	funds := func() int64 {
		return f.scalar(`SELECT COALESCE(sum(p.amount_paise), 0) FROM posting p JOIN account a ON a.id = p.account_id
			WHERE a.household_id = $1 AND a.name LIKE 'Assets:Broker:%:Funds'`, f.hh)
	}
	before := funds()
	sell.Billed = []contractnote.Charge{{Kind: "dp", Name: "CDSL DP Charges", Paise: 826}, {Kind: "dp", Name: "Groww DP Charges", Paise: 3894}}
	for i := 0; i < 2; i++ {
		r := f.importNotes("plain.pdf", sell) // the same file, read again with its DP page
		if !r.AlreadyDone || r.BilledNew != 1-i {
			t.Fatalf("pass %d: %+v", i, r)
		}
	}
	if got := before - funds(); got != 4720 {
		t.Fatalf("funds moved by %d, want 4720", got)
	}
	if got := f.scalar(`SELECT COALESCE(sum(p.amount_paise), 0) FROM posting p JOIN account a ON a.id = p.account_id
		WHERE a.household_id = $1 AND a.name LIKE 'Expenses:Investments:%:DP-Charges'`, f.hh); got != 4720 {
		t.Fatalf("DP charges booked %d", got)
	}
}
