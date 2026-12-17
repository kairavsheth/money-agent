package dictation_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/staff"
)

func TestParseStaff(t *testing.T) {
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, dictation.IST)
	cases := []struct {
		text, kind, person string
		paise              int64
		days               float64
	}{
		{"gave the cook 2500 advance", "advance", "cook", 250000, 0},
		{"Sunita ko 1000 advance diye", "advance", "sunita", 100000, 0},
		{"driver salary 18000 paid", "salary", "driver", 1800000, 0},
		{"Diwali bonus 5000 to the driver", "bonus", "driver", 500000, 0},
		{"maid on leave 2 days", "leave", "help", 0, 2},
		{"Ramesh didn't come today", "leave", "ramesh", 0, 1},
		{"paid the cook 8000", "", "cook", 800000, 0},
	}
	for _, c := range cases {
		in := dictation.Parse(c.text, now)
		if in.Intent != dictation.Staff || in.StaffKind != c.kind || in.Person != c.person || in.AmountPaise != c.paise || in.Days != c.days {
			t.Errorf("%q: %+v", c.text, in)
		}
	}
	for _, text := range []string{"salary credited 90000", "paid 200 cash for auto", "gave Mom 5000 cash", "remind me to pay the maid on 5 Jan"} {
		if in := dictation.Parse(text, now); in.Intent == dictation.Staff {
			t.Errorf("%q read as staff: %+v", text, in)
		}
	}
}

func TestStaffPayAdvanceLeave(t *testing.T) {
	e := setup(t)
	var cook staff.Staff
	sal, day, mode, name, role := int64(800000), 5, "cash", "Sunita Devi", "cook"
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		cook, err = staff.Create(e.ctx, tx, e.hh, e.mom, staff.Input{Name: &name, Role: &role, SalaryPaise: &sal, PayDay: &day, PayMode: &mode}, "member", e.now.AddDate(0, -3, 0))
		return
	}))
	// Dad gives Mom cash; Mom pays the cook from it.
	e.say(e.dad, "gave Mom 10000 cash")
	r := e.say(e.mom, "Sunita ko 2500 advance diye")
	if r.Outcome != dictation.OutStaff || r.Result["float_id"] == nil {
		t.Fatalf("advance: %+v", r)
	}
	r = e.say(e.mom, "cook on leave 2 days")
	if r.Outcome != dictation.OutStaff {
		t.Fatalf("leave: %+v", r)
	}
	get := func() staff.Staff {
		var s staff.Staff
		e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { s, err = staff.Get(e.ctx, tx, e.hh, cook.ID, e.now); return }))
		return s
	}
	s := get()
	if s.AdvanceOutstandingPaise != 250000 || s.Due.LeaveDays != 2 || s.Due.RecoverPaise != 250000 || s.Due.NetPaise != 550000 {
		t.Fatalf("due: %+v %+v", s, s.Due)
	}
	// Pay day card (cash): asked on the 5th of next month only when unpaid; this month first.
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		res, err := staff.Run(e.ctx, tx, e.hh, e.now.AddDate(0, 0, 3))
		if err == nil && res.Payday != 1 {
			err = fmt.Errorf("payday cards %+v", res)
		}
		return err
	}))
	// The card's tap: paid in cash, net of the advance.
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := staff.Add(e.ctx, tx, staff.Record{HouseholdID: e.hh, StaffID: cook.ID, By: e.mom, Kind: "salary", How: "cash", Source: "card", On: e.now.AddDate(0, 0, 3)})
		return err
	}))
	s = get()
	if !s.Due.Paid || s.AdvanceOutstandingPaise != 0 || s.Due.PaidPaise != 550000 {
		t.Fatalf("paid: %+v %+v", s, s.Due)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'staff_payday' AND status = 'open'`) != 0 {
		t.Fatal("payday card still open")
	}
	if e.count(`SELECT count(*) FROM txn_proposal p JOIN account a ON a.id = p.suggested_account_id
		WHERE p.household_id = $1 AND a.name = 'Expenses:Home:Staff'`, e.hh) != 2 {
		t.Fatal("staff pay not booked to staff")
	}
}

func TestStaffFoundFromPayments(t *testing.T) {
	e := setup(t)
	pay := func(amount int64, on time.Time, ref string) {
		e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
			var ev int64
			if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
				VALUES ($1, $2, 'sms', $3, $4, 'AX-SYNBNK', 'debited via UPI', $3) RETURNING id`, e.hh, e.kairav, ref, on).Scan(&ev); err != nil {
				return err
			}
			_, err := capture.Propose(e.ctx, tx, e.caller(e.kairav), capture.Source{RawEventID: ev, Sender: "AX-SYNBNK", ReceivedAt: on, Channel: "sms", RegistryID: &e.bank.ID},
				capture.Parsed{AmountPaise: amount, Direction: "debit", Counterparty: "RAMESH KUMAR", VPA: "ramesh.k@okaxis", Reference: ref, OccurredAt: &on}, 1, on)
			return err
		}))
	}
	pay(1500000, time.Date(2026, 10, 1, 10, 0, 0, 0, dictation.IST), "900000000001")
	pay(1500000, time.Date(2026, 11, 2, 10, 0, 0, 0, dictation.IST), "900000000002")
	pay(1550000, time.Date(2026, 12, 1, 10, 0, 0, 0, dictation.IST), "900000000003")
	var res staff.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { res, err = staff.Run(e.ctx, tx, e.hh, e.now); return }))
	if res.Found != 1 || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'staff_found' AND member_id = $1`, e.kairav) != 1 {
		t.Fatalf("found: %+v", res)
	}
	var id int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM staff WHERE household_id = $1 AND status = 'suggested'`, e.hh).Scan(&id))
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := staff.Confirm(e.ctx, tx, e.hh, e.kairav, id, "driver", e.now)
		return err
	}))
	// November and December became salary (October is past the 60-day window).
	if n := e.count(`SELECT count(*) FROM staff_event WHERE staff_id = $1 AND kind = 'salary' AND proposal_id IS NOT NULL`, id); n != 2 {
		t.Fatalf("salaries linked: %d", n)
	}
	// A smaller payment later in the month is asked about, then sorted as an advance.
	pay(200000, time.Date(2026, 12, 3, 12, 0, 0, 0, dictation.IST), "900000000004")
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { res, err = staff.Run(e.ctx, tx, e.hh, e.now); return }))
	if res.Unsorted != 1 {
		t.Fatalf("unsorted: %+v", res)
	}
	var ev int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM staff_event WHERE staff_id = $1 AND kind = 'unsorted'`, id).Scan(&ev))
	var a staff.Answer
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		if _, err := staff.Sort(e.ctx, tx, e.hh, ev, "advance", e.now); err != nil {
			return err
		}
		var err error
		a, err = staff.Reply(e.ctx, tx, e.hh, e.kairav, id, "2 days leave", e.now)
		return err
	}))
	if !a.Filed || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'staff_payment' AND status = 'open'`) != 0 {
		t.Fatalf("sorted: %+v", a)
	}
	// Run again: nothing new.
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { res, err = staff.Run(e.ctx, tx, e.hh, e.now); return }))
	if res.Found+res.Linked+res.Unsorted != 0 {
		t.Fatalf("not idempotent: %+v", res)
	}
}

func TestATMWithdrawalToWallet(t *testing.T) {
	e := setup(t)
	on := e.now.Add(-time.Hour)
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var ev int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', 'atm1', $3, 'AX-SYNBNK', 'Rs.5000 withdrawn at ATM SYN0042 from card XX4417', 'atm1') RETURNING id`, e.hh, e.kairav, on).Scan(&ev); err != nil {
			return err
		}
		_, err := capture.Propose(e.ctx, tx, e.caller(e.kairav), capture.Source{RawEventID: ev, Sender: "AX-SYNBNK", ReceivedAt: on, Channel: "sms", RegistryID: &e.bank.ID},
			capture.Parsed{AmountPaise: 500000, Direction: "debit", OccurredAt: &on}, 1, on)
		if err != nil {
			return err
		}
		res, err := staff.Run(e.ctx, tx, e.hh, e.now)
		if err == nil && res.CashDrawn != 1 {
			err = fmt.Errorf("atm: %+v", res)
		}
		return err
	}))
	var name string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT a.name FROM txn_proposal p JOIN account a ON a.id = p.suggested_account_id
		WHERE p.household_id = $1 AND p.amount_paise = 500000`, e.hh).Scan(&name))
	if name != "Assets:Cash:Kairav" {
		t.Fatalf("suggested %s", name)
	}
	_ = pgx.ErrNoRows
}

func TestCashDepositFromWallet(t *testing.T) {
	e := setup(t)
	on := e.now.Add(-time.Hour)
	var pid int64
	var acct household.Account
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		acct, err = household.CreateAccount(e.ctx, tx, e.hh, e.kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("9260")})
		return
	}))
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var ev int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', 'cdm1', $3, 'AX-SYNBNK', 'Rs.7000 credited to A/c XX9260 by CASH DEP at CDM SYN0042', 'cdm1') RETURNING id`, e.hh, e.kairav, on).Scan(&ev); err != nil {
			return err
		}
		res, err := capture.Propose(e.ctx, tx, e.caller(e.kairav), capture.Source{RawEventID: ev, Sender: "AX-SYNBNK", ReceivedAt: on, Channel: "sms", RegistryID: &acct.ID},
			capture.Parsed{AmountPaise: 700000, Direction: "credit", OccurredAt: &on}, 1, on)
		if err != nil {
			return err
		}
		if res.ProposalID == nil {
			return fmt.Errorf("no proposal: %+v", res)
		}
		pid = *res.ProposalID
		r, err := staff.Run(e.ctx, tx, e.hh, e.now)
		if err == nil && r.CashIn != 1 {
			err = fmt.Errorf("cash deposit: %+v", r)
		}
		return err
	}))
	var name string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT a.name FROM txn_proposal p JOIN account a ON a.id = p.suggested_account_id WHERE p.id = $1`, pid).Scan(&name))
	if name != "Assets:Cash:Kairav" {
		t.Fatalf("suggested %s", name)
	}
	// Said in words on the card: filed against the wallet, which goes down by the deposit.
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		dir, err := capture.FileAsCash(e.ctx, tx, e.caller(e.kairav), pid, e.kairav, "", e.now)
		if err == nil && dir != "credit" {
			err = fmt.Errorf("direction %s", dir)
		}
		return err
	}))
	var wallet int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT COALESCE(sum(p.amount_paise), 0) FROM posting p JOIN account a ON a.id = p.account_id
		WHERE a.household_id = $1 AND a.name = 'Assets:Cash:Kairav'`, e.hh).Scan(&wallet))
	if wallet != -700000 {
		t.Fatalf("wallet moved %d, want -700000", wallet)
	}
}

func TestCashWordsOnCard(t *testing.T) {
	e := setup(t)
	for text, want := range map[string]bool{
		"cash deposit":                         true,
		"I deposited cash":                     true,
		"transfer from cash to a/c":            true,
		"from my cash to my account":           true,
		"took out cash":                        true,
		"self transfer":                        false,
		"paid in cash for groceries":           false,
		"salary":                               false,
		"cash I deposited at the branch today": true,
	} {
		f, err := e.svc.ReadCard(e.ctx, e.d.Sys, e.hh, e.kairav, text, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if f.Cash != want {
			t.Errorf("%q: cash %v, want %v", text, f.Cash, want)
		}
	}
	for text, want := range map[string]bool{
		"Rs.7000 credited to A/c XX9260 by CASH DEP at CDM SYN0042": true,
		"INR 5,000.00 Cash Deposit in A/c XX9260":                   true,
		"Rs 5000 deposited BY CASH in your a/c XX9260":              true,
		"Rs 5000 credited to A/c XX9260 by NEFT from SYNTH CORP":    false,
		"Cashback of Rs 50 credited":                                false,
	} {
		if capture.IsCashDeposit(text) != want {
			t.Errorf("IsCashDeposit(%q) != %v", text, want)
		}
	}
}
