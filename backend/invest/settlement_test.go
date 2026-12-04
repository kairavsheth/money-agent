package invest_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// bankEntry posts one bank line against an uncategorised account: + money in, - money out.
func (f *fixture) bankEntry(bank household.Account, day, narration string, paise int64) {
	f.t.Helper()
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		var acc int64
		if err := tx.QueryRow(f.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&acc); err != nil {
			return err
		}
		other, err := ledger.EnsureAccount(f.ctx, tx, f.hh, "Expenses:Uncategorised", "expense", nil)
		if err != nil {
			return err
		}
		_, err = ledger.Post(f.ctx, tx, ledger.Entry{HouseholdID: f.hh, Date: date(day), Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: paise}, {AccountID: other, Paise: -paise}}})
		return err
	}))
}

func (f *fixture) settle(on string) *invest.SettleResult {
	f.t.Helper()
	var r *invest.SettleResult
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
		r, err = invest.ReconcileSettlements(f.ctx, tx, f.hh, date(on).Add(6*time.Hour))
		return
	}))
	return r
}

func TestSettlements(t *testing.T) {
	f := setup(t)
	last4 := "2210"
	var bank household.Account
	f.must(db.AsMember(f.ctx, f.d.App, f.hh, f.asha, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(f.ctx, tx, f.hh, f.asha, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		return
	}))
	// Two notes on 2 Nov settle together; the sale on 10 Nov has no bank entry yet.
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 10, 100000, 2000, 1000))
	f.importNotes("b.xml", note("CN-2", "2026-11-02", "buy", 5, 100000, 2000, 500))
	f.importNotes("c.xml", note("CN-3", "2026-11-10", "sell", 5, 120000, 2000, 600))
	day := -(1000000 + 2000 + 1000) - (500000 + 2000 + 500)
	f.bankEntry(bank, "2026-11-03", "NEFT SYNTH BROKER CLIENT ZZ1234", int64(day))
	f.bankEntry(bank, "2026-11-03", "NEFT SOMEONE ELSE", int64(day)) // same amount, doesn't name the broker
	f.bankEntry(bank, "2026-11-05", "UPI SYNTH BROKER FUNDS", -5000000)
	f.bankEntry(bank, "2026-11-05", "UPI GROCER", -5000000)

	r := f.settle("2026-11-20")
	if r.Matched != 2 || r.NotesOpened != 1 || r.BrokerTxnsOpened != 1 {
		t.Fatalf("%+v", r)
	}
	if n := f.scalar(`SELECT count(DISTINCT entry_id) FROM settlement_match`); n != 1 {
		t.Fatalf("entries matched %d", n)
	}
	var title string
	f.must(f.d.Sys.QueryRow(f.ctx, `SELECT title FROM inbox_item WHERE kind = 'settlement_unmatched'`).Scan(&title))
	if title != "No bank entry for ₹5974.00 received from Synth Broker for contract note CN-3 of 10 Nov 2026" {
		t.Fatalf("title %q", title)
	}
	if r := f.settle("2026-11-21"); r.Matched+r.NotesOpened+r.BrokerTxnsOpened+r.Resolved != 0 {
		t.Fatalf("again %+v", r)
	}

	// The sale's money arrives (dated a day after the trade): matched, and its item resolved.
	f.bankEntry(bank, "2026-11-11", "NEFT CR SYNTH BROKER", 597400)
	if r := f.settle("2026-11-22"); r.Matched != 1 || r.Resolved != 1 {
		t.Fatalf("late %+v", r)
	}
	if n := f.scalar(`SELECT count(*) FROM inbox_item WHERE status = 'open' AND kind IN ('settlement_unmatched','broker_txn_unmatched')`); n != 1 {
		t.Fatalf("open %d", n)
	}
}

func TestDematHoldings(t *testing.T) {
	f := setup(t)
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 15, 100000, 2000, 1000))
	f.importNotes("b.xml", note("CN-2", "2026-11-10", "sell", 5, 120000, 2000, 600))
	hold := func(file, on string, hs ...invest.DematHolding) *invest.DematHoldingsResult {
		t.Helper()
		var r *invest.DematHoldingsResult
		f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
			r, err = invest.ImportDematHoldings(f.ctx, tx, invest.DematHoldingsRequest{HouseholdID: f.hh, ImporterID: f.asha,
				RegistryID: f.demat.ID, FileName: file, Data: []byte(file), AsOf: date(on), DPName: "SYNTH BROKER LIMITED", Holdings: hs})
			return
		}))
		return r
	}
	// 10 units agree; a security with no trades here is a mismatch.
	r := hold("nov.pdf", "2026-11-30", invest.DematHolding{ISIN: isin, Name: "SYNTHETIC CO LTD", Qty: "10"},
		invest.DematHolding{ISIN: "INE000Z01025", Name: "OTHER CO LTD", Qty: "7"})
	if r.Holdings != 2 || r.Mismatches != 1 {
		t.Fatalf("%+v", r)
	}
	if r := hold("nov.pdf", "2026-11-30"); !r.AlreadyDone {
		t.Fatalf("again %+v", r)
	}
	// A statement that no longer lists the shares the trades say are held.
	r = hold("dec.pdf", "2026-12-31")
	if r.Mismatches != 1 {
		t.Fatalf("dec %+v", r)
	}
	var title string
	f.must(f.d.Sys.QueryRow(f.ctx, `SELECT title FROM inbox_item WHERE kind = 'holdings_mismatch' AND payload->>'as_of' = '2026-12-31'`).Scan(&title))
	if title != "Synth Broker demat 1234: the statement shows 0 units of SYNTHCO on 31 Dec 2026, the records 10" {
		t.Fatalf("title %q", title)
	}
}
