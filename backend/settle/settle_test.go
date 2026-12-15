package settle_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/settle"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

const (
	clearingName = "Assets:Clearing:Household-Transfers"
	kName        = "Assets:Bank:Synthetic-Bank-2210"
	pName        = "Assets:Bank:Synthetic-Bank-7788"
	dining       = "Expenses:Food:Dining"
)

type env struct {
	t                  *testing.T
	d                  *testdb.DB
	ctx                context.Context
	hh                 int64
	dad, kairav, priya int64
	kDev, pDev         int64
	kReg, pReg, fReg   household.Account // kairav's and priya's personal accounts, the family account
	base               time.Time
	seq                int
}

func key(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i) + seed
	}
	return b
}

func str(s string) *string { return &s }

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, d: testdb.New(t), ctx: context.Background(), base: time.Date(2026, 11, 2, 13, 5, 0, 0, capture.IST)}
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		for i, name := range []string{"Kairav", "Priya"} {
			code, err := household.CreateInvite(e.ctx, tx, e.hh, &e.dad, household.InviteRequest{DisplayName: name})
			if err != nil {
				return err
			}
			dev, err := household.RegisterDevice(e.ctx, tx, code, key(byte(i*50+1)), "phone", nil)
			if err != nil {
				return err
			}
			if i == 0 {
				e.kairav, e.kDev = dev.MemberID, dev.DeviceID
			} else {
				e.priya, e.pDev = dev.MemberID, dev.DeviceID
			}
		}
		return nil
	}))
	mk := func(as int64, a household.Account) (out household.Account) {
		e.must(db.AsMember(e.ctx, e.d.App, e.hh, as, func(tx pgx.Tx) (err error) {
			out, err = household.CreateAccount(e.ctx, tx, e.hh, as, a)
			return
		}))
		return
	}
	e.kReg = mk(e.kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")})
	e.pReg = mk(e.priya, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("7788")})
	e.fReg = mk(e.dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("9900"), IsFamilyAccount: true, Purpose: "family"})
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sys(f func(tx pgx.Tx) error) {
	e.t.Helper()
	e.must(db.InTx(e.ctx, e.d.Sys, f))
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) error { _, err := tx.Exec(e.ctx, sql, args...); return err })
}

func (e *env) count(q string, args ...any) (n int) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) error { return tx.QueryRow(e.ctx, q, args...).Scan(&n) })
	return
}

func (e *env) balances() (m map[string]int64) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) (err error) { m, err = ledger.Balances(e.ctx, tx, e.hh); return })
	return
}

func (e *env) account(reg household.Account) int64 {
	var id int64
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg.ID).Scan(&id)
	})
	return id
}

func (e *env) caller(member int64) capture.Caller {
	if member == e.priya {
		return capture.Caller{HouseholdID: e.hh, MemberID: e.priya, DeviceID: e.pDev}
	}
	return capture.Caller{HouseholdID: e.hh, MemberID: e.kairav, DeviceID: e.kDev}
}

// sms ingests a bank SMS for the account ending in last4, offset after base, on the member's phone.
func (e *env) sms(member int64, last4, direction string, paise int64, ref string, offset time.Duration) capture.Result {
	e.t.Helper()
	at := e.base.Add(offset)
	e.seq++
	ev := capture.Event{ClientID: ref + last4, Source: "sms", Sender: "VM-SYNBNK", TextRedacted: "bank message " + ref, ReceivedAt: at,
		Parsed: &capture.Parsed{AmountPaise: paise, Direction: direction, AccountLast4: last4, AccountKind: "bank",
			Reference: ref, Counterparty: "Someone", OccurredAt: &at}}
	var out []capture.Result
	e.sys(func(tx pgx.Tx) (err error) {
		out, err = capture.Ingest(e.ctx, tx, e.caller(member), []capture.Event{ev})
		return
	})
	if out[0].Status != "new" {
		e.t.Fatalf("sms %s %s: %+v", last4, direction, out[0])
	}
	return out[0]
}

func (e *env) pair(now time.Time) (n int) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) (err error) { n, err = settle.PairTransfers(e.ctx, tx, e.hh, now); return })
	return
}

// line posts a statement-style entry: the registry account against Uncategorized (or the given account).
func (e *env) line(reg household.Account, paise int64, day time.Time, narration string) int64 {
	e.t.Helper()
	acc := e.account(reg)
	var other, entry int64
	var err error
	key := ledger.KeyUncategorizedExpense
	if paise > 0 {
		key = ledger.KeyUncategorizedIncome
	}
	e.sys(func(tx pgx.Tx) error {
		if other, err = ledger.SystemAccount(e.ctx, tx, e.hh, key); err != nil {
			return err
		}
		id, err := ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: day, Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: paise}, {AccountID: other, Paise: -paise}}})
		entry = id
		return err
	})
	return entry
}

// spend posts a debit from the account to Dining with its three facts already answered.
func (e *env) spend(reg household.Account, paise int64, by int64, spentFor string, forMember *int64) {
	e.t.Helper()
	acc := e.account(reg)
	e.sys(func(tx pgx.Tx) error {
		cat, err := ledger.EnsureAccount(e.ctx, tx, e.hh, dining, "expense", nil)
		if err != nil {
			return err
		}
		id, err := ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: e.base, Narration: "spend", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: -paise}, {AccountID: cat, Paise: paise}}})
		if err != nil {
			return err
		}
		f := attrib.Facts{SpentFor: spentFor, SpentForMember: forMember, Inferred: map[string]string{}}
		if by != 0 {
			f.SpentBy = &by
		}
		return attrib.Record(e.ctx, tx, e.hh, id, reg.ID, f, nil, true)
	})
}

func (e *env) compute() (r settle.Report) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) (err error) { r, err = settle.Compute(e.ctx, tx, e.hh); return })
	return
}

func (e *env) policy(reg household.Account, member int64, mode string) {
	e.exec(`DELETE FROM settlement_policy WHERE registry_id = $1 AND member_id = $2`, reg.ID, member)
	if mode != "" {
		e.exec(`INSERT INTO settlement_policy (registry_id, member_id, mode) VALUES ($1,$2,$3)`, reg.ID, member, mode)
	}
}

func (e *env) userOf(reg household.Account, member int64) {
	e.exec(`INSERT INTO account_access (registry_id, member_id, role) VALUES ($1,$2,'user')`, reg.ID, member)
}

func wantBalances(t *testing.T, r settle.Report, want ...settle.Balance) {
	t.Helper()
	if len(r.Balances) != len(want) {
		t.Fatalf("balances = %+v, want %+v", r.Balances, want)
	}
	for i, w := range want {
		g := r.Balances[i]
		if g.Debtor != w.Debtor || g.Creditor != w.Creditor || g.AmountPaise != w.AmountPaise {
			t.Fatalf("balances = %+v, want %+v", r.Balances, want)
		}
	}
}

func TestPairTransfersProposals(t *testing.T) {
	e := setup(t)
	out := e.sms(e.kairav, "2210", "debit", 100000, "500000000001", 0)
	in := e.sms(e.priya, "7788", "credit", 100000, "500000000002", 24*time.Hour)
	now := e.base.Add(48 * time.Hour)
	if n := e.pair(now); n != 1 {
		t.Fatalf("paired %d, want 1", n)
	}
	for _, pid := range []int64{*out.ProposalID, *in.ProposalID} {
		if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND status = 'confirmed' AND decided_by = 'transfer' AND entry_id IS NOT NULL`, pid); n != 1 {
			t.Fatalf("proposal %d not confirmed as a transfer", pid)
		}
		if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND status <> 'answered'`, pid); n != 0 {
			t.Fatalf("proposal %d has %d open nudges", pid, n)
		}
	}
	if n := e.count(`SELECT count(*) FROM household_transfer t JOIN txn_proposal o ON o.entry_id = t.out_entry_id JOIN txn_proposal i ON i.entry_id = t.in_entry_id
		WHERE o.id = $1 AND i.id = $2 AND t.from_registry_id = $3 AND t.to_registry_id = $4 AND t.amount_paise = 100000 AND t.method = 'auto'`,
		*out.ProposalID, *in.ProposalID, e.kReg.ID, e.pReg.ID); n != 1 {
		t.Fatal("household_transfer row missing or wrong")
	}
	b := e.balances()
	if b[clearingName] != 0 || b[kName] != -100000 || b[pName] != 100000 {
		t.Fatalf("balances: %v", b)
	}
	for name, v := range b {
		if (name == "Expenses:Uncategorized" || name == "Income:Uncategorized") && v != 0 {
			t.Fatalf("%s = %d", name, v)
		}
	}
	// Neither side is spending now, and nobody has said what the transfer was: it counts nowhere yet.
	if r := e.compute(); len(r.Balances) != 0 || r.Unattributed != 0 || len(r.Unanswered) != 1 {
		t.Fatalf("report: %+v", r)
	}
	if n := e.pair(now); n != 0 {
		t.Fatalf("second run paired %d", n)
	}
}

func TestPairTransfersStatementLines(t *testing.T) {
	e := setup(t)
	day := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	out := e.line(e.kReg, -250000, day, "to priya")
	in := e.line(e.pReg, 250000, day.AddDate(0, 0, 1), "from kairav")
	// A lone unrelated debit and a different amount stay put.
	e.line(e.kReg, -7000, day, "coffee")
	e.line(e.pReg, 251000, day, "other credit")

	if n := e.pair(day.AddDate(0, 0, 3)); n != 1 {
		t.Fatalf("paired %d, want 1", n)
	}
	var outRe, inRe *int64
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT out_reclass_entry_id, in_reclass_entry_id FROM household_transfer WHERE out_entry_id = $1 AND in_entry_id = $2`,
			out, in).Scan(&outRe, &inRe)
	})
	if outRe == nil || inRe == nil {
		t.Fatal("reclass entries not recorded")
	}
	b := e.balances()
	if b[clearingName] != 0 {
		t.Fatalf("clearing: %d", b[clearingName])
	}
	// The coffee remains in Uncategorized; the transfer's legs net back out of it.
	if b["Expenses:Uncategorized"] != 7000 || b["Income:Uncategorized"] != -251000 {
		t.Fatalf("uncategorized: %v", b)
	}
	if b[kName] != -257000 || b[pName] != 501000 {
		t.Fatalf("bank balances: %v", b)
	}
}

func TestPairTransfersAmbiguousOrOutOfReach(t *testing.T) {
	t.Run("two equal credits", func(t *testing.T) {
		e := setup(t)
		e.sms(e.kairav, "2210", "debit", 100000, "500000000001", 0)
		e.sms(e.priya, "7788", "credit", 100000, "500000000002", time.Hour)
		e.sms(e.priya, "7788", "credit", 100000, "500000000003", 2*time.Hour)
		if n := e.pair(e.base.Add(24 * time.Hour)); n != 0 {
			t.Fatalf("paired %d", n)
		}
		if n := e.count(`SELECT count(*) FROM household_transfer`); n != 0 {
			t.Fatal("transfer booked")
		}
		if n := e.count(`SELECT count(*) FROM txn_proposal WHERE status = 'pending'`); n != 3 {
			t.Fatalf("pending %d", n)
		}
	})
	t.Run("two equal debits", func(t *testing.T) {
		e := setup(t)
		e.sms(e.kairav, "2210", "debit", 100000, "500000000001", 0)
		e.sms(e.dad, "9900", "debit", 100000, "500000000004", time.Hour)
		e.sms(e.priya, "7788", "credit", 100000, "500000000002", 2*time.Hour)
		if n := e.pair(e.base.Add(24 * time.Hour)); n != 0 {
			t.Fatalf("paired %d", n)
		}
	})
	t.Run("more than two days apart", func(t *testing.T) {
		e := setup(t)
		e.sms(e.kairav, "2210", "debit", 100000, "500000000001", 0)
		e.sms(e.priya, "7788", "credit", 100000, "500000000002", 3*24*time.Hour)
		if n := e.pair(e.base.Add(5 * 24 * time.Hour)); n != 0 {
			t.Fatalf("paired %d", n)
		}
	})
	t.Run("same account", func(t *testing.T) {
		e := setup(t)
		e.sms(e.kairav, "2210", "debit", 100000, "500000000001", 0)
		e.sms(e.kairav, "2210", "credit", 100000, "500000000002", time.Hour)
		if n := e.pair(e.base.Add(24 * time.Hour)); n != 0 {
			t.Fatalf("paired %d", n)
		}
	})
	t.Run("answered proposals are left alone", func(t *testing.T) {
		e := setup(t)
		o := e.sms(e.kairav, "2210", "debit", 100000, "500000000001", 0)
		e.sms(e.priya, "7788", "credit", 100000, "500000000002", time.Hour)
		e.exec(`UPDATE txn_proposal SET status = 'rejected' WHERE id = $1`, *o.ProposalID)
		if n := e.pair(e.base.Add(24 * time.Hour)); n != 0 {
			t.Fatalf("paired %d", n)
		}
	})
}

func TestComputeFamilyExpenseFromPersonalAccount(t *testing.T) {
	e := setup(t)
	e.spend(e.kReg, 120000, e.kairav, "family", nil)
	r := e.compute()
	wantBalances(t, r, settle.Balance{Debtor: settle.Pool, Creditor: e.kairav, AmountPaise: 120000})
	if len(r.Allowances) != 0 || r.Unattributed != 0 {
		t.Fatalf("report: %+v", r)
	}
	// A debit nobody has attributed yet is counted, not guessed.
	e.spend(e.kReg, 5000, 0, "", nil)
	if r = e.compute(); r.Unattributed != 1 {
		t.Fatalf("unattributed: %+v", r)
	}
	wantBalances(t, r, settle.Balance{Debtor: settle.Pool, Creditor: e.kairav, AmountPaise: 120000})

	// Own spending for yourself, or for the shared (Splitwise) kind, is no debt.
	e.spend(e.kReg, 3000, e.kairav, "member", &e.kairav)
	e.spend(e.kReg, 4000, e.kairav, "shared", nil)
	wantBalances(t, e.compute(), settle.Balance{Debtor: settle.Pool, Creditor: e.kairav, AmountPaise: 120000})

	// For(): the pool's balance is the admin's to see, not priya's.
	r = e.compute()
	if got := r.For(e.priya, false); len(got.Balances) != 0 || got.Unattributed != 1 {
		t.Fatalf("priya: %+v", got)
	}
	if got := r.For(e.kairav, false); len(got.Balances) != 1 {
		t.Fatalf("kairav (the creditor): %+v", got)
	}
	if got := r.For(e.dad, false); len(got.Balances) != 0 {
		t.Fatalf("dad without admin: %+v", got)
	}
	if got := r.For(e.dad, true); len(got.Balances) != 1 {
		t.Fatalf("dad as admin: %+v", got)
	}
}

func TestComputeSpendingOnSomeoneElsesAccount(t *testing.T) {
	e := setup(t)
	e.userOf(e.kReg, e.priya)
	e.spend(e.kReg, 40000, e.priya, "member", &e.priya)

	// No policy: reimburse.
	wantBalances(t, e.compute(), settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 40000})
	e.policy(e.kReg, e.priya, "reimburse")
	wantBalances(t, e.compute(), settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 40000})

	e.policy(e.kReg, e.priya, "allowance")
	r := e.compute()
	wantBalances(t, r)
	if len(r.Allowances) != 1 || r.Allowances[0] != (settle.Allowance{Giver: e.kairav, Receiver: e.priya, AmountPaise: 40000}) {
		t.Fatalf("allowances: %+v", r.Allowances)
	}
	// Allowances are visible to both ends only.
	if len(r.For(e.priya, false).Allowances) != 1 || len(r.For(e.kairav, false).Allowances) != 1 || len(r.For(e.dad, false).Allowances) != 0 {
		t.Fatal("allowance visibility")
	}

	e.policy(e.kReg, e.priya, "family")
	r = e.compute()
	wantBalances(t, r, settle.Balance{Debtor: settle.Pool, Creditor: e.kairav, AmountPaise: 40000})
	if len(r.Allowances) != 0 {
		t.Fatalf("allowances: %+v", r.Allowances)
	}

	// For the family it is the pool's debt whatever the policy says; for kairav it's his own.
	e.policy(e.kReg, e.priya, "reimburse")
	e.spend(e.kReg, 10000, e.priya, "family", nil)
	wantBalances(t, e.compute(),
		settle.Balance{Debtor: settle.Pool, Creditor: e.kairav, AmountPaise: 10000},
		settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 40000})
	e.spend(e.kReg, 2500, e.priya, "member", &e.kairav)
	wantBalances(t, e.compute(),
		settle.Balance{Debtor: settle.Pool, Creditor: e.kairav, AmountPaise: 10000},
		settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 40000}) // kairav is the payer and the beneficiary
}

func TestComputeFamilyAccountSpend(t *testing.T) {
	e := setup(t)
	e.userOf(e.fReg, e.priya)
	e.spend(e.fReg, 80000, e.priya, "family", nil)
	e.spend(e.fReg, 30000, e.priya, "member", &e.priya) // no policy on a family account: family-covered
	wantBalances(t, e.compute())
	if r := e.compute(); len(r.Allowances) != 0 {
		t.Fatalf("allowances: %+v", r.Allowances)
	}
	// Someone else's spend for kairav, paid by the pool, is the pool's support of him; with the
	// reimburse policy kairav owes the pool.
	e.userOf(e.fReg, e.kairav)
	e.policy(e.fReg, e.kairav, "reimburse")
	e.spend(e.fReg, 20000, e.kairav, "member", &e.kairav)
	wantBalances(t, e.compute(), settle.Balance{Debtor: e.kairav, Creditor: settle.Pool, AmountPaise: 20000})
}

func TestComputeTransferSettlesDebt(t *testing.T) {
	setupOwing := func(t *testing.T) *env {
		e := setup(t)
		e.userOf(e.kReg, e.priya)
		e.spend(e.kReg, 50000, e.priya, "member", &e.priya)
		wantBalances(t, e.compute(), settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})
		return e
	}
	day := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	t.Run("paired statement lines", func(t *testing.T) {
		e := setupOwing(t)
		e.line(e.pReg, -50000, day, "to kairav")
		e.line(e.kReg, 50000, day, "from priya")
		if n := e.pair(day.AddDate(0, 0, 1)); n != 1 {
			t.Fatalf("paired %d", n)
		}
		// Unanswered, the transfer doesn't count yet.
		wantBalances(t, e.compute(), settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})
		e.answer(e.priya, e.compute().Unanswered[0].TransferID, settle.CountsOwed)
		r := e.compute()
		wantBalances(t, r)
		if r.Unattributed != 0 {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("entry posted directly between the accounts", func(t *testing.T) {
		e := setupOwing(t)
		e.sys(func(tx pgx.Tx) error {
			_, err := ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: day, Narration: "settle", CreatedBy: "user",
				Postings: []ledger.Posting{{AccountID: e.account(e.pReg), Paise: -50000}, {AccountID: e.account(e.kReg), Paise: 50000}}})
			return err
		})
		wantBalances(t, e.compute())
	})
	t.Run("a part payment and an overpayment", func(t *testing.T) {
		e := setupOwing(t)
		post := func(paise int64) {
			e.sys(func(tx pgx.Tx) error {
				_, err := ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: day, Narration: "settle", CreatedBy: "user",
					Postings: []ledger.Posting{{AccountID: e.account(e.pReg), Paise: -paise}, {AccountID: e.account(e.kReg), Paise: paise}}})
				return err
			})
		}
		post(20000)
		wantBalances(t, e.compute(), settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 30000})
		post(40000)
		wantBalances(t, e.compute(), settle.Balance{Debtor: e.kairav, Creditor: e.priya, AmountPaise: 10000})
	})
}

func TestReportForLiteral(t *testing.T) {
	r := settle.Report{
		Balances: []settle.Balance{
			{Debtor: settle.Pool, Creditor: 1, AmountPaise: 100},
			{Debtor: 2, Creditor: 1, AmountPaise: 50},
			{Debtor: 3, Creditor: settle.Pool, AmountPaise: 70},
		},
		Allowances:   []settle.Allowance{{Giver: settle.Pool, Receiver: 2, AmountPaise: 9}},
		Unattributed: 4,
	}
	cases := []struct {
		member  int64
		admin   bool
		balance int
		allow   int
	}{
		{1, false, 2, 0}, {2, false, 1, 1}, {3, false, 1, 0}, {4, false, 0, 0}, {4, true, 2, 1},
	}
	for _, c := range cases {
		got := r.For(c.member, c.admin)
		if len(got.Balances) != c.balance || len(got.Allowances) != c.allow || got.Unattributed != 4 {
			t.Fatalf("For(%d,%v) = %+v", c.member, c.admin, got)
		}
	}
	if got := (settle.Report{}).For(1, true); got.Balances == nil || got.Allowances == nil {
		t.Fatal("For must return empty slices, not nil")
	}
}

func TestSuggestSettleUps(t *testing.T) {
	e := setup(t)
	e.userOf(e.kReg, e.priya)
	e.exec(`UPDATE account_registry SET vpa = 'kairav.synthetic@okaxis' WHERE id = $1`, e.kReg.ID)
	e.spend(e.kReg, 40000, e.priya, "member", &e.priya)
	e.spend(e.kReg, 5000, e.priya, "family", nil) // pool owes kairav ₹50: under the minimum

	suggest := func() (n int) {
		e.sys(func(tx pgx.Tx) (err error) { n, err = settle.Suggest(e.ctx, tx, e.hh); return })
		return
	}
	if n := suggest(); n != 1 {
		t.Fatalf("suggestions: %d", n)
	}
	var member int64
	var title, link string
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT member_id, title, payload->>'upi_link' FROM inbox_item
			WHERE household_id = $1 AND kind = 'settle_up' AND status = 'open'`, e.hh).Scan(&member, &title, &link)
	})
	if member != e.priya || title != "Pay Kairav ₹400 to settle up" ||
		link != "upi://pay?pa=kairav.synthetic@okaxis&pn=Kairav&am=400.00&cu=INR&tn=Settle%20up" {
		t.Fatalf("item: %d %q %q", member, title, link)
	}

	// Re-running doesn't duplicate; a bigger balance refreshes the amount.
	e.spend(e.kReg, 10000, e.priya, "member", &e.priya)
	suggest()
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'settle_up'`, e.hh); n != 1 {
		t.Fatalf("items: %d", n)
	}
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT title FROM inbox_item WHERE household_id = $1 AND kind = 'settle_up'`, e.hh).Scan(&title)
	})
	if title != "Pay Kairav ₹500 to settle up" {
		t.Fatalf("title: %q", title)
	}

	// Once the debt is gone (here: the policy becomes an allowance) the item resolves.
	e.policy(e.kReg, e.priya, "allowance")
	if n := suggest(); n != 0 {
		t.Fatalf("suggestions after allowance: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'settle_up' AND status = 'resolved'`, e.hh); n != 1 {
		t.Fatalf("resolved: %d", n)
	}
}
