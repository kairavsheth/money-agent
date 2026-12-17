package invest_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// bankEntry posts one bank line against an uncategorised account: + money in, - money out.
func (f *fixture) bankEntry(bank household.Account, day, narration string, paise int64) int64 {
	f.t.Helper()
	var id int64
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		var acc int64
		if err := tx.QueryRow(f.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&acc); err != nil {
			return err
		}
		other, err := ledger.EnsureAccount(f.ctx, tx, f.hh, "Expenses:Uncategorised", "expense", nil)
		if err != nil {
			return err
		}
		id, err = ledger.Post(f.ctx, tx, ledger.Entry{HouseholdID: f.hh, Date: date(day), Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: paise}, {AccountID: other, Paise: -paise}}})
		return err
	}))
	return id
}

func (f *fixture) bank(last4 string) household.Account {
	f.t.Helper()
	var bank household.Account
	f.must(db.AsMember(f.ctx, f.d.App, f.hh, f.asha, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(f.ctx, tx, f.hh, f.asha, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		return
	}))
	return bank
}

func (f *fixture) funds(on string) *invest.FundsResult {
	f.t.Helper()
	var r *invest.FundsResult
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
		r, err = invest.ReconcileFunds(f.ctx, tx, f.hh, date(on).Add(6*time.Hour))
		return
	}))
	return r
}

// mail stores an email as intake would (its redacted text and headers).
func (f *fixture) mail(n int, from, subject, body, day string) {
	f.t.Helper()
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		id, err := db.NextID(f.ctx, tx, "raw_event")
		if err != nil {
			return err
		}
		sent := date(day).Add(10 * time.Hour)
		if _, err := tx.Exec(f.ctx, `INSERT INTO raw_event (id, household_id, member_id, source, source_ref, received_at, sender,
			body_redacted, content_sha256) VALUES ($1, $2, $3, 'email', $4, $5, $6, $7, $8)`,
			id, f.hh, f.asha, fmt.Sprintf("msgid:test-%d", n), sent, from, subject+"\n\n"+body, fmt.Sprintf("%064d", n)); err != nil {
			return err
		}
		_, err = tx.Exec(f.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to,
			header_from, subject, sent_at, object_key, size_bytes, kind) VALUES ($1, $2, $3, 'x@example.invalid', 'asha@example.invalid',
			$4, $5, $6, 'mail/raw/x', 1, 'alert')`, id, f.hh, f.asha, from, subject, sent)
		return err
	}))
}

func (f *fixture) title(kind string) []string {
	f.t.Helper()
	rows, err := f.d.Sys.Query(f.ctx, `SELECT title FROM inbox_item WHERE kind = $1 AND status = 'open' ORDER BY id`, kind)
	f.must(err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	f.must(err)
	return out
}

func TestBrokerFundsAccount(t *testing.T) {
	f := setup(t)
	bank := f.bank("2210")
	// The client prefunds the account, trades on 2 and 10 Nov, and withdraws twice.
	f.bankEntry(bank, "2026-11-01", "UPI/synthbroker.zz1234@axis/ADD FUNDS", -2000000)
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 10, 100000, 2000, 1000))
	f.importNotes("b.xml", note("CN-2", "2026-11-02", "buy", 5, 100000, 2000, 500))
	f.importNotes("c.xml", note("CN-3", "2026-11-10", "sell", 5, 120000, 2000, 600))
	f.bankEntry(bank, "2026-11-03", "NEFT SOMEONE ELSE", -1505500)         // a day's notes' amount, not a broker
	f.bankEntry(bank, "2026-11-12", "NEFT CR SYNTH BROKER LTD", 300000)    // a payout no email announced
	f.bankEntry(bank, "2026-11-21", "NEFT CR N12345678 CLIENT AC", 500000) // announced below, names no broker
	f.bankEntry(bank, "2026-11-21", "UPI GROCER", -500000)

	// Notes post to the funds account, never the bank.
	acct := "Assets:Broker:Synth-Broker:ZZ1234:Funds"
	if n := f.scalar(`SELECT count(*) FROM broker_funds f JOIN account_registry r ON r.id = f.registry_id
		JOIN account a ON a.id = r.account_id WHERE r.kind = 'wallet' AND a.name = $1 AND f.client_code = 'ZZ1234'`, acct); n != 1 {
		t.Fatalf("funds account %d", n)
	}
	f.mail(1, "Synth Broker <payouts@synthbroker.example>", "Funds withdrawal processed",
		"Dear Client (ZZ1234), your withdrawal of Rs. 5,000.00 has been transferred to your bank account XXXXXX2210 on 20-11-2026.", "2026-11-20")
	f.mail(2, "Synth Broker <payouts@synthbroker.example>", "Funds withdrawal processed",
		"Dear Client (ZZ1234), your withdrawal of Rs. 1,000.00 has been transferred to your bank account XXXXXX2210 on 24-11-2026.", "2026-11-24")
	f.mail(3, "Synthetic Bank <alerts@syntheticbank.example>", "Account credited",
		"Rs 5,000.00 credited to a/c XX2210 on 21-11-26 by NEFT from SYNTH BROKER LTD", "2026-11-21")
	var st invest.PayoutStats
	var err error
	if st, err = invest.ReadPayoutEmails(f.ctx, f.d.Sys, f.hh, nil, date("2026-11-28"), 50); err != nil || st.Payouts != 2 || st.Checked != 3 {
		t.Fatalf("payout emails %+v %v", st, err)
	}

	r := f.funds("2026-11-30")
	// Pay-in by name, the announced credit by its email, the unannounced one by name.
	if r.BrokerTransfers != 3 || r.PayoutsMatched != 1 || r.PayoutItems != 1 || r.BrokerTxnItems != 1 {
		t.Fatalf("%+v", r)
	}
	b := f.balances()
	if b[acct] != -1003000-502500+597400+2000000-300000-500000 {
		t.Fatalf("funds balance %d", b[acct])
	}
	// Only the two lines that aren't the broker's are left as spending.
	if b["Expenses:Uncategorised"] != 1505500+500000 {
		t.Fatalf("uncategorised %d", b["Expenses:Uncategorised"])
	}
	if got := f.title("payout_unmatched"); len(got) != 1 || got[0] != "synth broker says it paid ₹1000.00 to the account ending 2210 on 24 Nov 2026; no such credit is in the bank entries" {
		t.Fatalf("payout item %q", got)
	}
	if got := f.title("broker_txn_unmatched"); len(got) != 1 || got[0] != "₹3000.00 from Synth Broker (ZZ1234) reached the bank on 12 Nov 2026 with no payout email" {
		t.Fatalf("broker item %q", got)
	}
	if r := f.funds("2026-12-01"); r.BrokerTransfers+r.PayoutsMatched+r.PayoutItems+r.BrokerTxnItems+r.Resolved != 0 {
		t.Fatalf("again %+v", r)
	}

	// The late credit arrives: matched to its email, and the item resolves.
	f.bankEntry(bank, "2026-11-26", "IMPS CR SYNTH BROKER", 100000)
	if r := f.funds("2026-12-02"); r.PayoutsMatched != 1 || r.Resolved != 1 {
		t.Fatalf("late %+v", r)
	}

	// Funds statements: one agrees with the books, one is ₹100 apart.
	stmt := func(file, on string, closing int64) *invest.FundsStatementResult {
		var res *invest.FundsStatementResult
		reg := f.scalar(`SELECT registry_id FROM broker_funds`)
		f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
			res, err = invest.ImportFundsStatement(f.ctx, tx, invest.FundsStatementRequest{HouseholdID: f.hh, ImporterID: f.asha,
				FundsRegistryID: reg, FileName: file, Data: []byte(file), AsOf: date(on), ClosingPaise: closing})
			return
		}))
		return res
	}
	if res := stmt("nov.pdf", "2026-11-30", 191900); res.Mismatch || res.BooksPaise != 191900 {
		t.Fatalf("nov %+v", res)
	}
	if res := stmt("mid.pdf", "2026-11-15", 801900); !res.Mismatch || res.BooksPaise != 791900 {
		t.Fatalf("mid %+v", res)
	}
	if got := f.title("funds_mismatch"); len(got) != 1 || got[0] != "Synth Broker (ZZ1234) says your funds were ₹8019.00 on 15 Nov 2026; the books say ₹7919.00, ₹100.00 apart" {
		t.Fatalf("funds item %q", got)
	}
	// A missing ₹100 receipt from the broker that day explains it.
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		acc := f.scalar(`SELECT id FROM account WHERE name = $1`, acct)
		inc, err := ledger.EnsureAccount(f.ctx, tx, f.hh, "Income:Interest", "income", nil)
		if err != nil {
			return err
		}
		_, err = ledger.Post(f.ctx, tx, ledger.Entry{HouseholdID: f.hh, Date: date("2026-11-14"), Narration: "interest on funds",
			CreatedBy: "system", Postings: []ledger.Posting{{AccountID: acc, Paise: 10000}, {AccountID: inc, Paise: -10000}}})
		return err
	}))
	f.funds("2026-12-03")
	if got := f.title("funds_mismatch"); len(got) != 1 {
		// the November statement now disagrees by the same ₹100, the mid-month one agrees
		t.Fatalf("after %q", got)
	}
	if n := f.scalar(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch' AND status = 'resolved'`); n != 1 {
		t.Fatalf("resolved %d", n)
	}
}

func TestMutualFundsSettleWithTheBank(t *testing.T) {
	f := setup(t)
	bank := f.bank("2210")
	f.bankEntry(bank, "2026-10-01", "OPENING SALARY", 10000000)
	const fund = "INF000Z01011" // synthetic
	day := func(s string) time.Time { return date(s) }
	st := &cas.Statement{Kind: cas.KindCAMSDetailed, PeriodFrom: day("2026-11-01"), PeriodTo: day("2026-11-30"), PAN: "ABCDE1234F",
		Folios: []cas.Folio{{AMC: "Synthetic Mutual Fund", FolioNo: "1234567/89", PAN: "ABCDE1234F", Schemes: []cas.Scheme{{
			Name: "Synthetic Flexi Cap Fund - Direct Growth", ISIN: fund, RTA: "CAMS", Closing: 1500000, CloseDate: day("2026-11-30"),
			Transactions: []cas.Txn{
				{Date: day("2026-11-03"), Description: "Purchase-SIP", Kind: cas.KindPurchaseSIP, AmountPaise: 499975, Units: 1000000, NAV: 499975},
				{Date: day("2026-11-03"), Description: "*** Stamp Duty ***", Kind: cas.KindStampDuty, AmountPaise: 25},
				{Date: day("2026-11-10"), Description: "Purchase", Kind: cas.KindPurchase, AmountPaise: 1000000, Units: 1000000, NAV: 1000000},
				{Date: day("2026-11-20"), Description: "Redemption", Kind: cas.KindRedemption, AmountPaise: -520000, Units: -500000, NAV: 1040000},
			}}}}}}
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportCAS(f.ctx, tx, invest.CASRequest{HouseholdID: f.hh, ImporterID: f.asha, OwnerID: f.asha,
			OwnerPAN: "ABCDE1234F", FileName: "cas.pdf", Data: []byte("cas"), Statement: st})
		return err
	}))
	if n := f.scalar(`SELECT count(*) FROM fund_settlement`); n != 3 {
		t.Fatalf("settlements %d", n)
	}
	f.bankEntry(bank, "2026-11-04", "ACH D- BSE LIMITED SYNTHETIC MF SIP", -500000) // the SIP with its stamp duty
	f.bankEntry(bank, "2026-11-11", "CAKE SHOP", -1000000)                          // same amount as the lump sum, not a fund
	f.bankEntry(bank, "2026-11-22", "NEFT CR CAMS SYNTHETIC MUTUAL FUND REDEMPTION", 520000)
	f.bankEntry(bank, "2026-11-22", "UPI/synthbroker@axis", 520000) // no broker account here: left alone

	r := f.funds("2026-11-30")
	if r.FundsMatched != 2 || r.MFItems != 1 || r.BrokerTransfers != 0 {
		t.Fatalf("%+v", r)
	}
	if got := f.title("mf_settlement_unmatched"); len(got) != 1 ||
		got[0] != "No bank entry for ₹10000.00 paid for the purchase in Synthetic Mutual Fund folio 1234567/89 on 10 Nov 2026" {
		t.Fatalf("item %q", got)
	}
	b := f.balances()
	if c := b["Assets:Clearing:Funds:Asha:Synthetic-Mutual-Fund"]; c != -1000000 {
		t.Fatalf("fund clearing %d", c)
	}
	if n := f.scalar(`SELECT count(*) FROM broker_funds`); n != 0 {
		t.Fatalf("mutual funds made a broker funds account")
	}
	// The lump sum's bank line arrives a day late and names the registrar.
	f.bankEntry(bank, "2026-11-12", "NACH KFIN TECH SYNTHETIC", -1000000)
	if r := f.funds("2026-12-01"); r.FundsMatched != 1 || r.Resolved != 1 {
		t.Fatalf("late %+v", r)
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
	// The first statement is where the records start: nothing to compare it with (OTHER CO, bought
	// before any record here, is simply held).
	r := hold("nov.pdf", "2026-11-30", invest.DematHolding{ISIN: isin, Name: "SYNTHETIC CO LTD", Qty: "10"},
		invest.DematHolding{ISIN: "INE000Z01025", Name: "OTHER CO LTD", Qty: "7"})
	if r.Holdings != 2 || r.Mismatches != 0 {
		t.Fatalf("%+v", r)
	}
	if r := hold("nov.pdf", "2026-11-30"); !r.AlreadyDone {
		t.Fatalf("again %+v", r)
	}
	// A statement that no longer lists the shares the trades say are held: asked for the traded
	// security only (OTHER CO, never traded on record, left the account by means the records don't see).
	r = hold("dec.pdf", "2026-12-31")
	if r.Mismatches != 1 {
		t.Fatalf("dec %+v", r)
	}
	var title string
	f.must(f.d.Sys.QueryRow(f.ctx, `SELECT title FROM inbox_item WHERE kind = 'holdings_mismatch' AND payload->>'as_of' = '2026-12-31'`).Scan(&title))
	if title != "Synth Broker demat 1234: the statement shows 0 units of SYNTHCO on 31 Dec 2026; the 10 on 30 Nov and the trades since make it 10" {
		t.Fatalf("title %q", title)
	}
}

// NJ's broking account goes by several names in bank lines (Kairav 2026-12-16: the NJ funds account
// showed -₹5.8 lakh because none of these were booked to it). Pay-ins to its broking VPA or "PVT LTD B",
// payouts that carry the client code, and lines older than four months are the broker's; ACH debits
// (SIPs on a mandate) and plain "NJ INDIA INVES" credits are not.
func TestNJBankLinesBookToFundsAccount(t *testing.T) {
	f := setup(t)
	bank := f.bank("9270")
	f.importNotes("a.xml", note("CN-1", "2026-04-23", "buy", 10, 100000, 2000, 1000))
	if _, err := f.d.Sys.Exec(f.ctx, `UPDATE broker_funds SET broker = 'nj'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Sys.Exec(f.ctx, `UPDATE account_registry SET institution = 'NJ INDIAINVEST PRIVATE LIMITED'
		WHERE id = (SELECT registry_id FROM broker_funds)`); err != nil {
		t.Fatal(err)
	}
	f.bankEntry(bank, "2026-04-23", "Payment to NJ INDIAINVEST PVT L via NetBanking", -4500000)           // seven months back
	f.bankEntry(bank, "2026-09-02", "Sent Rs.65000.00 To NJ INDIA INVEST PVT LTD B Ref XX7181", -6500000) // UPI to the broking account
	f.bankEntry(bank, "2026-09-11", "UPI VPA njwealth.cm.brk@validhdfc (NJ INDIA INVEST PVT LTD BRK)", -6000000)
	f.bankEntry(bank, "2026-09-04", "NJ INDIA INVES-1301454-BSE-CAPS deposited", 6562950) // payout
	f.bankEntry(bank, "2026-08-25", "ACH D- FIN NJ INDIA INVEST-XX6092", -500000)         // a SIP
	f.bankEntry(bank, "2026-08-03", "NJ INDIA INVES deposited for NJ INDIA INVES-XX9253", 5377035)
	f.bankEntry(bank, "2026-09-10", "PAYMENT ALERT towards NJ INDTA INVEST PVT LTD UMRN: HDFCXX5088", -300000)

	r := f.funds("2026-12-16")
	if r.BrokerTransfers != 4 {
		t.Fatalf("broker transfers %+v", r)
	}
	if n := f.scalar(`SELECT count(*) FROM broker_transfer`); n != 4 {
		t.Fatalf("transfers %d", n)
	}
	if b := f.balances(); b["Expenses:Uncategorised"] != 500000-5377035+300000 {
		t.Fatalf("left for others: %d", b["Expenses:Uncategorised"])
	}
}

// A broker's or fund house's own mail ("withdrawal processed", "SIP will be debited") is never a bank
// line: it isn't booked to the funds account, and one booked before is taken back (Kairav's books,
// 2026-12-16).
func TestMarketMailIsNotABankLine(t *testing.T) {
	f := setup(t)
	bank := f.bank("2210")
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 10, 100000, 2000, 1000))
	f.mail(1, "Synth Broker <no-reply@zerodha.com>", "Withdrawal successful", "Rs 15,000.00 sent to bank account 2210", "2026-11-05")
	raw := f.scalar(`SELECT id FROM raw_event WHERE source = 'email'`)
	entry := f.bankEntry(bank, "2026-11-05", "SYNTH BROKER withdrawal", -1500000)
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, `ALTER TABLE journal_entry DISABLE TRIGGER journal_entry_immutable;
			UPDATE journal_entry SET raw_event_id = `+fmt.Sprint(raw)+` WHERE id = `+fmt.Sprint(entry)+`;
			ALTER TABLE journal_entry ENABLE TRIGGER journal_entry_immutable`)
		return err
	}))
	if r := f.funds("2026-11-30"); r.BrokerTransfers != 0 {
		t.Fatalf("mail booked as a bank line: %+v", r)
	}

	// One booked before this rule is taken back.
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := tx.Exec(f.ctx, `INSERT INTO broker_transfer (entry_id, household_id, owner_member_id, funds_registry_id, bank_registry_id,
			amount_paise, matched_by) SELECT $1, $2, $3, registry_id, $4, -1500000, 'name' FROM broker_funds`, entry, f.hh, f.asha, bank.ID)
		return err
	}))
	r := f.funds("2026-12-01")
	if r.Undone != 1 || f.scalar(`SELECT count(*) FROM broker_transfer`) != 0 {
		t.Fatalf("not undone: %+v", r)
	}
	if n := f.scalar(`SELECT count(*) FROM journal_entry WHERE reverses_id = $1`, entry); n != 1 {
		t.Fatal("entry not reversed")
	}
	if r := f.funds("2026-12-02"); r.Undone != 0 {
		t.Fatal("undone twice")
	}
}

// A bank line taken back after it was booked to the funds account (its SMS copy is the one kept)
// takes its booking with it: the funds account doesn't hold the money twice (NJ 3530, 2026-12-17).
func TestReversedBankLineLeavesFundsAccount(t *testing.T) {
	f := setup(t)
	bank := f.bank("2210")
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 10, 100000, 2000, 1000))
	entry := f.bankEntry(bank, "2026-11-01", "NEFT to SYNTH BROKER funds", -4500000)
	if r := f.funds("2026-11-30"); r.BrokerTransfers != 1 {
		t.Fatalf("not booked: %+v", r)
	}
	funds := f.scalar(`SELECT r.account_id FROM broker_funds b JOIN account_registry r ON r.id = b.registry_id`)
	before := f.scalar(`SELECT COALESCE(sum(amount_paise), 0) FROM posting WHERE account_id = $1`, funds)
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := ledger.Reverse(f.ctx, tx, f.hh, entry, "Statement line of a payment already in the books", "system")
		return err
	}))
	r := f.funds("2026-12-01")
	if r.ReversedLines != 1 || f.scalar(`SELECT count(*) FROM broker_transfer`) != 0 {
		t.Fatalf("not undone: %+v", r)
	}
	if after := f.scalar(`SELECT COALESCE(sum(amount_paise), 0) FROM posting WHERE account_id = $1`, funds); after != before-4500000 {
		t.Fatalf("funds account %d, want %d", after, before-4500000)
	}
	if r := f.funds("2026-12-02"); r.ReversedLines != 0 {
		t.Fatal("undone twice")
	}
}

// An IPO application or a mutual-fund order paid through a broker's name never goes to its funds
// account, and one booked there before is taken back (Groww 2063, 2026-12-17).
func TestIPOAndFundOrdersAreNotFunds(t *testing.T) {
	f := setup(t)
	bank := f.bank("2210")
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 10, 100000, 2000, 1000))
	f.bankEntry(bank, "2026-11-03", "IPO JPLSYNTHBROKER59ea151ccf4 SYNTH BROKER", -2685600)
	f.bankEntry(bank, "2026-11-04", "UPI-SYNTH BROKER-synthbroker.ncl@axis MUTUAL FUNDS NCL", -500000)
	ok := f.bankEntry(bank, "2026-11-05", "NEFT to SYNTH BROKER funds", -4500000)
	if r := f.funds("2026-11-30"); r.BrokerTransfers != 1 {
		t.Fatalf("booked %+v", r)
	}
	if n := f.scalar(`SELECT count(*) FROM broker_transfer WHERE entry_id = $1`, ok); n != 1 {
		t.Fatal("the real pay-in wasn't booked")
	}

	// One booked before the rule: its reclassification is reversed.
	ipo := f.bankEntry(bank, "2026-11-06", "HDFC: debited towards NSE INDIA LIMITED Application No. NSESYNTH9f97", -1428000)
	var reclass int64
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		var funds, uncat int64
		if err := tx.QueryRow(f.ctx, `SELECT b.registry_id, r.account_id FROM broker_funds b JOIN account_registry r ON r.id = b.registry_id`).
			Scan(&funds, new(int64)); err != nil {
			return err
		}
		var fundsAcc int64
		if err := tx.QueryRow(f.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, funds).Scan(&fundsAcc); err != nil {
			return err
		}
		if err := tx.QueryRow(f.ctx, `SELECT id FROM account WHERE name = 'Expenses:Uncategorised' AND household_id = $1`, f.hh).Scan(&uncat); err != nil {
			return err
		}
		var err error
		reclass, err = ledger.Post(f.ctx, tx, ledger.Entry{HouseholdID: f.hh, Date: date("2026-11-06"), Narration: "Pay-in", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: fundsAcc, Paise: 1428000}, {AccountID: uncat, Paise: -1428000}}})
		if err != nil {
			return err
		}
		_, err = tx.Exec(f.ctx, `INSERT INTO broker_transfer (entry_id, household_id, owner_member_id, funds_registry_id, bank_registry_id,
			amount_paise, reclass_entry_id, matched_by) VALUES ($1, $2, $3, $4, $5, -1428000, $6, 'name')`, ipo, f.hh, f.asha, funds, bank.ID, reclass)
		return err
	}))
	r := f.funds("2026-12-01")
	if r.NotFunds != 1 || f.scalar(`SELECT count(*) FROM broker_transfer WHERE entry_id = $1`, ipo) != 0 {
		t.Fatalf("not undone: %+v", r)
	}
	if n := f.scalar(`SELECT count(*) FROM journal_entry WHERE reverses_id = $1`, reclass); n != 1 {
		t.Fatal("reclassification not reversed")
	}
}

// An open funds card follows the books on every booking run, not only on the daily report: its
// figures update, and it closes once the books agree (Kairav, 2026-12-17: "This card is still there").
func TestFundsCardFollowsTheBooks(t *testing.T) {
	f := setup(t)
	bank := f.bank("2210")
	f.bankEntry(bank, "2026-11-01", "UPI/synthbroker.zz1234@axis/ADD FUNDS", -2000000)
	f.importNotes("a.xml", note("CN-1", "2026-11-02", "buy", 10, 100000, 2000, 1000))
	f.funds("2026-11-30")
	reg := f.scalar(`SELECT registry_id FROM broker_funds`)
	f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
		_, err := invest.ImportFundsStatement(f.ctx, tx, invest.FundsStatementRequest{HouseholdID: f.hh, ImporterID: f.asha,
			FundsRegistryID: reg, FileName: "nov.pdf", Data: []byte("nov"), AsOf: date("2026-11-30"), ClosingPaise: 1000000})
		return err
	}))
	if got := f.title("funds_mismatch"); len(got) != 1 {
		t.Fatalf("cards %q", got)
	}
	book := func(paise int64) {
		f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) error {
			acc := f.scalar(`SELECT r.account_id FROM broker_funds b JOIN account_registry r ON r.id = b.registry_id`)
			inc, err := ledger.EnsureAccount(f.ctx, tx, f.hh, "Expenses:Fees", "expense", nil)
			if err != nil {
				return err
			}
			_, err = ledger.Post(f.ctx, tx, ledger.Entry{HouseholdID: f.hh, Date: date("2026-11-20"), Narration: "charges",
				CreatedBy: "system", Postings: []ledger.Posting{{AccountID: acc, Paise: paise}, {AccountID: inc, Paise: -paise}}})
			return err
		}))
	}
	bookFunds := func() *invest.FundsResult {
		var r *invest.FundsResult
		f.must(db.InTx(f.ctx, f.d.Sys, func(tx pgx.Tx) (err error) {
			r, err = invest.BookFunds(f.ctx, tx, f.hh, date("2026-12-01"))
			return
		}))
		return r
	}
	before := f.title("funds_mismatch")[0]
	gap := f.scalar(`SELECT (payload->>'difference_paise')::bigint FROM inbox_item WHERE kind = 'funds_mismatch'`)
	book(gap / 2)
	bookFunds()
	if got := f.title("funds_mismatch"); len(got) != 1 || got[0] == before || !strings.Contains(got[0], "apart") {
		t.Fatalf("not retitled: %q (was %q)", got, before)
	}
	book(gap - gap/2)
	if r := bookFunds(); r.Resolved != 1 {
		t.Fatalf("not resolved: %+v", r)
	}
}
