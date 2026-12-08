package invtrack_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/invtrack"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t        *testing.T
	d        *testdb.DB
	ctx      context.Context
	hh       int64
	dad, mom int64
	bankAcc  int64
	n        int
}

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background()}
	e.must(db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Mom', 'member') RETURNING id`, e.hh).Scan(&e.mom)
	}))
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		last4 := "2210"
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		if err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&e.bankAcc)
	}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func at(date string) time.Time {
	d, _ := time.Parse("2006-01-02", date)
	return time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, invtrack.IST)
}

func (e *env) msg(member int64, source, sender, text, date string) int64 {
	e.n++
	var id int64
	e.must(e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $4) RETURNING id`, e.hh, member, source, fmt.Sprintf("t:%d", e.n), at(date), sender, text).Scan(&id))
	return id
}

// stmt posts a statement line on Dad's bank account against the uncategorised account.
func (e *env) stmt(date, narration string, paise int64) int64 {
	e.t.Helper()
	var id int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		key := ledger.KeyUncategorizedExpense
		if paise > 0 {
			key = ledger.KeyUncategorizedIncome
		}
		other, err := ledger.SystemAccount(e.ctx, tx, e.hh, key)
		if err != nil {
			return err
		}
		d, _ := time.Parse("2006-01-02", date)
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: d, Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: e.bankAcc, Paise: paise}, {AccountID: other, Paise: -paise}}})
		return err
	}))
	return id
}

func (e *env) run(date string) invtrack.Result {
	e.t.Helper()
	var res invtrack.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { res, err = invtrack.Run(e.ctx, tx, e.hh, at(date)); return }))
	return res
}

func (e *env) cards(kind string) []string {
	rows, err := e.d.Sys.Query(e.ctx, `SELECT title FROM inbox_item WHERE household_id = $1 AND kind = $2 AND status = 'open' ORDER BY id`, e.hh, kind)
	e.must(err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	e.must(err)
	return out
}

func (e *env) int(sql string, args ...any) int64 {
	e.t.Helper()
	var v int64
	e.must(e.d.Sys.QueryRow(e.ctx, sql, args...).Scan(&v))
	return v
}

func (e *env) balance(account string) int64 {
	return e.int(`SELECT COALESCE(SUM(p.amount_paise), 0)::bigint FROM posting p JOIN account a ON a.id = p.account_id
		WHERE a.household_id = $1 AND a.name = $2`, e.hh, account)
}

func TestSIPPaidThenMissedThenFailed(t *testing.T) {
	e := setup(t)
	e.msg(e.dad, "email", "donotreply@camsonline.com",
		"SIP Purchase Confirmation\nYour SIP instalment of Rs. 5,000.00 in Axis Bluechip Fund - Direct Growth (Folio 9123456/78) has been processed on 05-10-2026. Units allotted: 95.926.", "2026-10-05")
	r := e.run("2026-10-06")
	if r.SIPs != 1 || r.Instalments != 1 {
		t.Fatalf("first run %+v", r)
	}
	// The bank debit for it links to the instalment, not a second SIP.
	e.stmt("2026-10-05", "NACH DR BSE LIMITED AXIS MF", -500000)
	e.run("2026-10-07")
	if n := e.int(`SELECT count(*) FROM sip WHERE household_id = $1`, e.hh); n != 1 {
		t.Fatalf("sips %d", n)
	}
	if n := e.int(`SELECT count(*) FROM sip_instalment WHERE household_id = $1 AND entry_id IS NOT NULL`, e.hh); n != 1 {
		t.Fatalf("linked instalments %d", n)
	}
	// November: nothing arrives, but the bank keeps sending lines.
	e.stmt("2026-11-12", "UPI/Swiggy", -45000)
	e.run("2026-11-08") // inside the grace
	if c := e.cards("sip_missed"); len(c) != 0 {
		t.Fatalf("early card %v", c)
	}
	e.run("2026-11-13")
	if c := e.cards("sip_missed"); len(c) != 1 || c[0] != "No sign of your ₹5,000 SIP in Axis Bluechip Fund - Direct Growth for November" {
		t.Fatalf("missed %v", c)
	}
	// December: the fund house says it failed.
	e.msg(e.dad, "sms", "AX-AXISMF", "SIP instalment of Rs 5,000 in Axis Bluechip Fund - Direct Growth for 05-12-2026 could not be processed due to insufficient funds. -Axis MF", "2026-12-06")
	e.run("2026-12-06")
	c := e.cards("sip_missed")
	if len(c) != 2 || c[1] != "Your ₹5,000 SIP in Axis Bluechip Fund - Direct Growth didn't go through on 5 Dec" {
		t.Fatalf("failed %v", c)
	}
	// "SIP stopped" ends it and clears the cards.
	id := e.int(`SELECT id FROM sip WHERE household_id = $1`, e.hh)
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { return invtrack.StopSIP(e.ctx, tx, e.hh, e.dad, id, at("2026-12-07")) }))
	if c := e.cards("sip_missed"); len(c) != 0 {
		t.Fatalf("after stop %v", c)
	}
	// Only the owner answers.
	err := db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { return invtrack.StopSIP(e.ctx, tx, e.hh, e.mom, id, at("2026-12-07")) })
	if err != invtrack.ErrNotFound {
		t.Fatalf("mom stop: %v", err)
	}
}

func TestSIPFromRepeatedPayments(t *testing.T) {
	e := setup(t)
	e.stmt("2026-09-10", "ACH D- ICCL MF SIP 991", -200000)
	e.stmt("2026-10-10", "ACH D- ICCL MF SIP 991", -200000)
	r := e.run("2026-10-12")
	if r.SIPs != 1 {
		t.Fatalf("%+v", r)
	}
	if d := e.int(`SELECT day_of_month FROM sip WHERE household_id = $1 AND source = 'payments'`, e.hh); d != 10 {
		t.Fatalf("day %d", d)
	}
	if n := e.int(`SELECT count(*) FROM sip_instalment WHERE household_id = $1 AND status = 'paid'`, e.hh); n != 2 {
		t.Fatalf("instalments %d", n)
	}
}

func TestDividendNoticeAndCreditBooked(t *testing.T) {
	e := setup(t)
	e.msg(e.dad, "email", "einward.ris@kfintech.com",
		"Dividend Payment Intimation\nCompany: INFOSYS LIMITED\nGross Dividend: 1,370.00\nTDS: 137.00\nNet Amount: 1,233.00\nThe net dividend has been credited to your bank account ending 2210 on 28-10-2026.", "2026-10-28")
	r := e.run("2026-10-28")
	if r.Dividends != 1 || r.DividendsBooked != 0 {
		t.Fatalf("notice %+v", r)
	}
	// The statement shows the credit a few days later, with a bare narration.
	entry := e.stmt("2026-10-28", "ACH C- 1234567 INFY", 123300)
	r = e.run("2026-11-02")
	if r.DividendsBooked != 1 {
		t.Fatalf("booked %+v", r)
	}
	if b := e.balance("Income:Dividends:Dad"); b != -137000 {
		t.Fatalf("dividend income %d", b)
	}
	if b := e.balance("Assets:Tax-Credits:Dad:TDS"); b != 13700 {
		t.Fatalf("tds %d", b)
	}
	if b := e.balance("Income:Uncategorized"); b != 0 {
		t.Fatalf("uncategorised left %d", b)
	}
	if got := e.int(`SELECT entry_id FROM dividend WHERE household_id = $1`, e.hh); got != entry {
		t.Fatalf("entry %d want %d", got, entry)
	}
	// Running again books nothing twice.
	e.run("2026-11-03")
	if b := e.balance("Income:Dividends:Dad"); b != -137000 {
		t.Fatalf("rebooked %d", b)
	}
}

func TestDividendFromNarrationAndAsked(t *testing.T) {
	e := setup(t)
	e.stmt("2026-11-12", "ACH CR ITC LIMITED DIVIDEND 2026", 85000)
	e.stmt("2026-11-14", "NEFT CR DIV 2026-27 ACH 556677", 42000)
	r := e.run("2026-11-15")
	if r.DividendsBooked != 1 || r.Cards != 1 {
		t.Fatalf("%+v", r)
	}
	if b := e.balance("Income:Dividends:Dad"); b != -85000 {
		t.Fatalf("income %d", b)
	}
	c := e.cards("dividend_check")
	if len(c) != 1 || c[0] != "Is the ₹420 credited on 14 Nov a dividend?" {
		t.Fatalf("%v", c)
	}
	id := e.int(`SELECT id FROM dividend WHERE status = 'asked'`)
	var done string
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		done, err = invtrack.AnswerDividend(e.ctx, tx, e.hh, e.dad, id, true, at("2026-11-15"))
		return
	}))
	if done == "" || e.balance("Income:Dividends:Dad") != -127000 || len(e.cards("dividend_check")) != 0 {
		t.Fatalf("after yes: %q %d", done, e.balance("Income:Dividends:Dad"))
	}
}

func TestIPONotAllottedStillBlocked(t *testing.T) {
	e := setup(t)
	e.msg(e.dad, "sms", "AX-HDFCBK", "UPI mandate of Rs 15,000 for Bright Cables Limited IPO has been successfully created. Amount blocked in A/c XX2210 till 12-12-2026.", "2026-12-01")
	e.msg(e.dad, "email", "ipo@linkintime.co.in", "Dear Investor, you have not been allotted shares in the IPO of Bright Cables Limited. The blocked amount will be released.", "2026-12-05")
	e.run("2026-12-06")
	if c := e.cards("ipo_blocked"); len(c) != 0 {
		t.Fatalf("early %v", c)
	}
	e.run("2026-12-09")
	c := e.cards("ipo_blocked")
	if len(c) != 1 || c[0] != "₹15,000 still blocked for the Bright Cables Limited IPO" {
		t.Fatalf("%v", c)
	}
	e.msg(e.dad, "sms", "AX-HDFCBK", "UPI mandate for Bright Cables Limited IPO revoked. Rs 15,000 unblocked in A/c XX2210 on 10-12-2026.", "2026-12-10")
	e.run("2026-12-10")
	if c := e.cards("ipo_blocked"); len(c) != 0 {
		t.Fatalf("after release %v", c)
	}
}

func TestIPOAllottedDebitIsInvestment(t *testing.T) {
	e := setup(t)
	e.msg(e.dad, "email", "no-reply@broker.example", "Your bid for the IPO of Sunrise Foods Ltd for Rs 14,980.00 has been placed successfully on 03-12-2026.", "2026-12-03")
	e.msg(e.dad, "email", "ipo@kfintech.com", "Allotment status for IPO of Sunrise Foods Limited: You have been allotted 35 equity shares. Amount Rs 14,980.00 will be debited from your account.", "2026-12-08")
	entry := e.stmt("2026-12-09", "ASBA SUNRISE FOODS IPO DEBIT", -1498000)
	r := e.run("2026-12-09")
	if r.IPODebits != 1 {
		t.Fatalf("%+v", r)
	}
	if b := e.balance("Assets:Investments:Dad:IPO"); b != 1498000 {
		t.Fatalf("ipo asset %d", b)
	}
	if n := e.int(`SELECT count(*) FROM investment_settlement WHERE entry_id = $1`, entry); n != 1 {
		t.Fatal("not an investment settlement")
	}
	if s := e.int(`SELECT shares_allotted FROM ipo_application WHERE household_id = $1`, e.hh); s != 35 {
		t.Fatalf("shares %d", s)
	}
}
