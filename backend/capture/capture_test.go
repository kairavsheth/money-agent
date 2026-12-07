package capture_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t             *testing.T
	d             *testdb.DB
	hh            int64
	kairav, priya int64
	kDev, pDev    int64
	bank          household.Account
	ctx           context.Context
	base          time.Time
	seq           int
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
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background(),
		base: time.Date(2026, 11, 2, 13, 5, 0, 0, capture.IST)}
	e.must(db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) error {
		var dad int64
		var err error
		if e.hh, dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		for i, name := range []string{"Kairav", "Priya"} {
			code, err := household.CreateInvite(e.ctx, tx, e.hh, &dad, household.InviteRequest{DisplayName: name})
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
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		e.bank, err = household.CreateAccount(e.ctx, tx, e.hh, e.kairav,
			household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")})
		return
	}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) caller(member int64) capture.Caller {
	if member == e.priya {
		return capture.Caller{HouseholdID: e.hh, MemberID: e.priya, DeviceID: e.pDev}
	}
	return capture.Caller{HouseholdID: e.hh, MemberID: e.kairav, DeviceID: e.kDev}
}

func (e *env) sys(f func(tx pgx.Tx) error) {
	e.t.Helper()
	e.must(db.InTx(e.ctx, e.d.Sys, f))
}

func (e *env) ingest(member int64, evs ...capture.Event) []capture.Result {
	e.t.Helper()
	var out []capture.Result
	e.sys(func(tx pgx.Tx) (err error) {
		out, err = capture.Ingest(e.ctx, tx, e.caller(member), evs)
		return
	})
	return out
}

func (e *env) one(member int64, ev capture.Event) capture.Result {
	e.t.Helper()
	return e.ingest(member, ev)[0]
}

// debit builds a parsed bank debit of 450.00 at base+offset.
func (e *env) debit(id string, offset time.Duration, mut func(*capture.Parsed)) capture.Event {
	at := e.base.Add(offset)
	p := capture.Parsed{AmountPaise: 45000, Direction: "debit", AccountLast4: "2210", AccountKind: "bank",
		Reference: "402912345678", Counterparty: "Sharma Traders", VPA: "sharmatraders@icici", OccurredAt: &at}
	if mut != nil {
		mut(&p)
	}
	return capture.Event{ClientID: id, Source: "sms", Sender: "VM-SYNBNK",
		TextRedacted: "Rs.450.00 debited from a/c XX2210 to VPA sharmatraders@icici", Parsed: &p, ReceivedAt: at}
}

func (e *env) apply(member int64, a capture.Answer) (capture.AnswerResult, error) {
	e.t.Helper()
	var res capture.AnswerResult
	err := db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		res, err = capture.Apply(e.ctx, tx, e.caller(member), a, e.base.Add(time.Hour))
		return
	})
	return res, err
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	e.sys(func(tx pgx.Tx) error { return tx.QueryRow(e.ctx, q, args...).Scan(&n) })
	return n
}

func (e *env) balances() map[string]int64 {
	var m map[string]int64
	e.sys(func(tx pgx.Tx) (err error) {
		m, err = ledger.Balances(e.ctx, tx, e.hh)
		return
	})
	return m
}

const bankName = "Assets:Bank:Synthetic-Bank-2210"

func TestIngestNewAndDuplicates(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	if r.Status != "new" || r.ProposalID == nil || r.NudgeID == nil {
		t.Fatalf("first: %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE id = $1 AND member_id = $2 AND proposal_id = $3 AND status = 'pending'`,
		*r.NudgeID, e.kairav, *r.ProposalID); n != 1 {
		t.Fatalf("nudge rows: %d", n)
	}

	// Resend from the same device.
	r2 := e.one(e.kairav, e.debit("c1", 0, nil))
	if r2.Status != "duplicate" || r2.ProposalID == nil || *r2.ProposalID != *r.ProposalID {
		t.Fatalf("resend: %+v", r2)
	}

	// Same reference from the second member's phone.
	r3 := e.one(e.priya, e.debit("p1", time.Minute, nil))
	if r3.Status != "duplicate" || *r3.ProposalID != *r.ProposalID {
		t.Fatalf("second phone: %+v", r3)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 1 {
		t.Fatalf("proposals: %d", n)
	}
}

func TestIngestSMSThenNotification(t *testing.T) {
	e := setup(t)
	sms := e.debit("s1", 0, func(p *capture.Parsed) { p.Reference = "" })
	r := e.one(e.kairav, sms)
	if r.Status != "new" {
		t.Fatalf("sms: %+v", r)
	}
	n := e.debit("n1", 4*time.Minute, func(p *capture.Parsed) { p.Reference = "" })
	n.Source = "notification"
	n.Sender = "com.synthetic.bank"
	r2 := e.one(e.kairav, n)
	if r2.Status != "duplicate" || *r2.ProposalID != *r.ProposalID {
		t.Fatalf("notification: %+v", r2)
	}
	// Far outside the window it is a different payment.
	far := e.debit("s2", 2*time.Hour, func(p *capture.Parsed) { p.Reference = "" })
	if r3 := e.one(e.kairav, far); r3.Status != "new" {
		t.Fatalf("later payment: %+v", r3)
	}
}

func TestIngestUnparsedRejectedUnknownAccount(t *testing.T) {
	e := setup(t)
	un := e.debit("u1", 0, nil)
	un.Parsed = nil
	if r := e.one(e.kairav, un); r.Status != "unparsed" {
		t.Fatalf("unparsed: %+v", r)
	}
	bad := e.debit("b1", 0, nil)
	bad.Source = "email"
	if r := e.one(e.kairav, bad); r.Status != "rejected" {
		t.Fatalf("rejected: %+v", r)
	}
	// An account the registry doesn't have is registered from the message, owned by the member
	// whose phone saw it, with a prompt to check it; the answer posts straight away.
	unk := e.debit("k1", 0, func(p *capture.Parsed) { p.AccountLast4 = "9999"; p.Reference = "" })
	unk.Sender = "VM-HDFCBK-S"
	r := e.one(e.kairav, unk)
	if r.Status != "new" {
		t.Fatalf("unknown account: %+v", r)
	}
	var kind, name string
	var member, owner *int64
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT kind, member_id FROM inbox_item WHERE household_id = $1 AND kind = 'registry_prompt'`, e.hh).Scan(&kind, &member)
	})
	if member == nil || *member != e.kairav {
		t.Fatalf("registry_prompt member: %v", member)
	}
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT a.name, r.legal_owner_member_id FROM txn_proposal p
			JOIN account_registry r ON r.id = p.registry_id JOIN account a ON a.id = r.account_id WHERE p.id = $1`, *r.ProposalID).
			Scan(&name, &owner)
	})
	if name != "Assets:Bank:HDFC-9999" || owner == nil || *owner != e.kairav {
		t.Fatalf("auto-registered: %s %v", name, owner)
	}
	if res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food"}); err != nil || res.EntryID == nil {
		t.Fatalf("answer on auto-registered account: %+v %v", res, err)
	}
	// The next message from that account finds it: no second account.
	again := e.debit("k2", time.Hour, func(p *capture.Parsed) { p.AccountLast4 = "9999"; p.Reference = ""; p.AmountPaise = 100 })
	again.Sender = "AD-HDFCBK"
	e.one(e.kairav, again)
	if n := e.count(`SELECT count(*) FROM account_registry WHERE household_id = $1 AND last4 = '9999'`, e.hh); n != 1 {
		t.Fatalf("registry accounts for 9999: %d", n)
	}
}

func TestAnswerWithoutAccount(t *testing.T) {
	e := setup(t)
	// A payment that names no account: answered, it goes to the member's Unknown account.
	none := e.debit("n1", 0, func(p *capture.Parsed) { p.AccountLast4 = ""; p.VPA = ""; p.Reference = "" })
	none.TextRedacted = "You paid Rs.450.00 to Sharma Traders"
	r := e.one(e.priya, none)
	if r.Status != "new" {
		t.Fatalf("no account: %+v", r)
	}
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food"}); err != nil {
		t.Fatalf("answer without account: %v", err)
	}
	if b := e.balances(); b["Assets:Other:Unknown-Priya"] != -45000 || b["Expenses:Food"] != 45000 {
		t.Fatalf("balances: %v", b)
	}

	// A proposal captured before proposals kept the account (stuck answers on a phone): the answer
	// registers the account from the redacted text and posts.
	old := e.debit("o1", time.Hour, func(p *capture.Parsed) { p.AccountLast4 = ""; p.VPA = ""; p.Reference = ""; p.AmountPaise = 12000 })
	old.Sender = "JD-ICICIB"
	old.TextRedacted = "INR 120.00 spent on ICICI Bank Card XX4417 at Zomato"
	r = e.one(e.kairav, old)
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE txn_proposal SET registry_id = NULL, account_last4 = NULL WHERE id = $1`, *r.ProposalID)
		return err
	})
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food"}); err != nil {
		t.Fatalf("legacy answer: %v", err)
	}
	if b := e.balances(); b["Assets:Bank:ICICI-4417"] != -12000 {
		t.Fatalf("legacy balances: %v", b)
	}
}

func TestApplyAndMerchantMemory(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	pid := *r.ProposalID

	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "confirm"}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("confirm without suggestion: %v", err)
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "change", Category: "Income:Salary"}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("debit as income: %v", err)
	}
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: pid, Action: "change", Category: "Expenses:Food:Groceries"}); !errors.Is(err, capture.ErrNotFound) {
		t.Fatalf("other member: %v", err)
	}
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "change", Category: "Expenses:Food:Groceries"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "confirmed" || res.EntryID == nil {
		t.Fatalf("change: %+v", res)
	}
	b := e.balances()
	if b[bankName] != -45000 || b["Expenses:Food:Groceries"] != 45000 {
		t.Fatalf("balances: %v", b)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND status = 'answered'`, pid); n != 1 {
		t.Fatalf("nudge not answered")
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "reject"}); !errors.Is(err, capture.ErrAnswered) {
		t.Fatalf("second answer: %v", err)
	}
	mem := func() (conf, over int) {
		e.sys(func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `SELECT confirmations, overrides FROM merchant_memory WHERE merchant_key = 'vpa:sharmatraders@icici'`).Scan(&conf, &over)
		})
		return
	}
	if c, o := mem(); c != 1 || o != 0 {
		t.Fatalf("memory %d/%d", c, o)
	}

	// Second payment to the same VPA carries the suggestion; confirming counts.
	r2 := e.one(e.kairav, e.debit("c2", 24*time.Hour, func(p *capture.Parsed) { p.Reference = "402912345680" }))
	if r2.Status != "new" || r2.Suggested != "Expenses:Food:Groceries" {
		t.Fatalf("second: %+v", r2)
	}
	res, err = e.apply(e.kairav, capture.Answer{ProposalID: *r2.ProposalID, Action: "confirm"})
	if err != nil || res.Status != "confirmed" {
		t.Fatalf("confirm: %+v %v", res, err)
	}
	if c, o := mem(); c != 2 || o != 0 {
		t.Fatalf("memory after confirm %d/%d", c, o)
	}

	// A third one changed to another category is an override.
	r3 := e.one(e.kairav, e.debit("c3", 48*time.Hour, func(p *capture.Parsed) { p.Reference = "402912345681" }))
	res, err = e.apply(e.kairav, capture.Answer{ProposalID: *r3.ProposalID, Action: "change", Category: "Expenses:Food:Dining"})
	if err != nil || res.Status != "edited" {
		t.Fatalf("edit: %+v %v", res, err)
	}
	if c, o := mem(); c != 1 || o != 1 {
		t.Fatalf("memory after edit %d/%d", c, o)
	}
}

func TestApplyReject(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "reject", Note: "failed payment"})
	if err != nil || res.Status != "rejected" || res.EntryID != nil {
		t.Fatalf("reject: %+v %v", res, err)
	}
	if n := e.count(`SELECT count(*) FROM journal_entry`); n != 0 {
		t.Fatalf("entries posted: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE status = 'answered'`); n != 1 {
		t.Fatalf("nudge: %d", n)
	}
}

func statementCSV(date, ref string) []byte {
	return []byte(strings.Join([]string{
		"Synthetic Bank Ltd",
		"Statement of account for XXXXXXXX2210",
		"Period: 01/11/2026 to 30/11/2026",
		"",
		"Date,Narration,Chq./Ref.No.,Value Dt,Withdrawal Amt.,Deposit Amt.,Closing Balance",
		fmt.Sprintf("%s,UPI/%s/Swiggy/swiggy@icici,%s,%s,450.00,,\"49,550.00\"", date, ref, ref, date),
		"",
		"Opening Balance,Dr Count,Cr Count,Debits,Credits,Closing Bal",
		"\"50,000.00\",1,0,450.00,0.00,\"49,550.00\"",
		"",
	}, "\n"))
}

func (e *env) importCSV(name string, data []byte) ingest.ImportResult {
	e.t.Helper()
	var res ingest.ImportResult
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		res, err = ingest.ImportStatement(e.ctx, tx, ingest.ImportRequest{HouseholdID: e.hh, MemberID: e.kairav,
			RegistryID: e.bank.ID, FileName: name, Data: data})
		return
	}))
	return res
}

func TestStatementAfterCapture(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food:Groceries"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../../testdata/statements/bank_nov.csv")
	if err != nil {
		t.Fatal(err)
	}
	res := e.importCSV("bank_nov.csv", data)
	if res.RowsLinked != 1 || res.RowsNew != 5 {
		t.Fatalf("import: %+v", res)
	}
	// Two 450.00 withdrawals on the statement, one of them the captured entry: two postings, not three.
	if n := e.count(`SELECT count(*) FROM posting po JOIN account a ON a.id = po.account_id WHERE a.name = $1 AND po.amount_paise = -45000`, bankName); n != 2 {
		t.Fatalf("450.00 debits on the bank account: %d", n)
	}
	if g := e.balances()["Expenses:Food:Groceries"]; g != 45000 {
		t.Fatalf("groceries: %d", g)
	}
}

func TestCaptureAfterStatement(t *testing.T) {
	e := setup(t)
	res := e.importCSV("one.csv", statementCSV("02/11/2026", "402912345678"))
	if res.RowsNew != 1 {
		t.Fatalf("import: %+v", res)
	}
	before := e.balances()
	if before["Expenses:Uncategorized"] != 45000 {
		t.Fatalf("uncategorized before: %v", before)
	}
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	if r.Status != "new" {
		t.Fatalf("capture: %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND entry_id IS NOT NULL`, *r.ProposalID); n != 1 {
		t.Fatal("proposal not attached to the statement's entry")
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "reject"}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("reject of a statement-backed proposal: %v", err)
	}
	ans, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food:Groceries"})
	if err != nil || ans.EntryID == nil {
		t.Fatalf("answer: %+v %v", ans, err)
	}
	after := e.balances()
	if after["Expenses:Uncategorized"] != 0 || after["Expenses:Food:Groceries"] != 45000 || after[bankName] != before[bankName] {
		t.Fatalf("after reclass: %v (before %v)", after, before)
	}
	if n := e.count(`SELECT count(*) FROM journal_entry`); n < 2 {
		t.Fatalf("entries: %d", n)
	}
}

func TestCheckHeartbeats(t *testing.T) {
	e := setup(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE member_device SET last_heartbeat_at = $2 WHERE id = $1`, e.kDev, now.Add(-13*time.Hour))
		return err
	})
	run := func() int {
		var n int
		e.sys(func(tx pgx.Tx) (err error) {
			n, err = capture.CheckHeartbeats(e.ctx, tx, e.hh, now)
			return
		})
		return n
	}
	if n := run(); n != 1 {
		t.Fatalf("first run opened %d", n)
	}
	if n := run(); n != 0 {
		t.Fatalf("second run opened %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'sync_error' AND member_id = $1`, e.kairav); n != 1 {
		t.Fatalf("sync_error items: %d", n)
	}
}

// A first payment to a well-known merchant comes with its category guessed; an unknown one doesn't.
func TestKnownMerchantGuess(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.debit("k1", 0, func(p *capture.Parsed) {
		p.Counterparty, p.VPA, p.Reference = "SWIGGY", "swiggy.stores@icici", "402900000001"
	}))
	if r.Suggested != "Expenses:Food:Delivery" {
		t.Fatalf("swiggy: suggested %q", r.Suggested)
	}
	r = e.one(e.kairav, e.debit("k2", time.Minute, func(p *capture.Parsed) { p.Reference = "402900000002" }))
	if r.Suggested != "" {
		t.Fatalf("unknown merchant: suggested %q", r.Suggested)
	}
}

// A message sent unparsed and later read by the phone (same client id) becomes a proposal once;
// a plain resend after that is a duplicate.
func TestPhoneRereadsUnparsed(t *testing.T) {
	e := setup(t)
	ev := e.debit("late", 0, nil)
	parsed := ev.Parsed
	ev.Parsed = nil
	if r := e.one(e.kairav, ev); r.Status != "unparsed" {
		t.Fatalf("first: %+v", r)
	}
	ev.Parsed = parsed
	r := e.one(e.kairav, ev)
	if r.Status != "new" || r.ProposalID == nil {
		t.Fatalf("reread: %+v", r)
	}
	var state string
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT pa.state FROM parse_attempt pa JOIN txn_proposal p ON p.raw_event_id = pa.raw_event_id
			WHERE p.id = $1`, *r.ProposalID).Scan(&state)
	})
	if state != "parsed" {
		t.Fatalf("attempt state %q", state)
	}
	if r2 := e.one(e.kairav, ev); r2.Status != "duplicate" || r2.ProposalID == nil || *r2.ProposalID != *r.ProposalID {
		t.Fatalf("resend: %+v", r2)
	}
}

// A category confirmed for one merchant is guessed for a similar one, ahead of the built-in list.
func TestGuessLearnsFromConfirmations(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.debit("l1", 0, nil)) // Sharma Traders, sharmatraders@icici
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Home:Maintenance"}); err != nil {
		t.Fatal(err)
	}
	r = e.one(e.kairav, e.debit("l2", time.Hour, func(p *capture.Parsed) {
		p.Counterparty, p.VPA, p.Reference = "SHARMA TRADERS KIRANA", "q123456@ybl", "402900000003"
	}))
	if r.Suggested != "Expenses:Home:Maintenance" { // learned beats the list's "kirana" → groceries
		t.Fatalf("similar merchant: suggested %q", r.Suggested)
	}
}
