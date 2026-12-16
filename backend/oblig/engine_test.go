package oblig_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t                *testing.T
	d                *testdb.DB
	ctx              context.Context
	hh, dad, kairav  int64
	kDev             int64
	bankReg, bankAcc int64
	cardReg, cardAcc int64
	seq              int
	read             classify.Result // the last run's classifier pass
}

func key(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i) + seed
	}
	return b
}

func str(s string) *string { return &s }

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// at is noon IST on a date.
func at(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, oblig.IST) }

func setup(t *testing.T) *env {
	e := &env{t: t, d: testdb.New(t), ctx: context.Background()}
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		code, err := household.CreateInvite(e.ctx, tx, e.hh, &e.dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		dev, err := household.RegisterDevice(e.ctx, tx, code, key(1), "phone", nil)
		e.kairav, e.kDev = dev.MemberID, dev.DeviceID
		return err
	}))
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) error {
		b, err := household.CreateAccount(e.ctx, tx, e.hh, e.kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("2210")})
		if err != nil {
			return err
		}
		c, err := household.CreateAccount(e.ctx, tx, e.hh, e.kairav, household.Account{Kind: "card", Institution: "Synthetic Card", Last4: str("4417")})
		e.bankReg, e.cardReg = b.ID, c.ID
		return err
	}))
	e.q(`SELECT account_id FROM account_registry WHERE id = $1`, []any{e.bankReg}, &e.bankAcc)
	e.q(`SELECT account_id FROM account_registry WHERE id = $1`, []any{e.cardReg}, &e.cardAcc)
	// Dad manages the card: its bills go to him.
	e.exec(`INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'manager')`, e.cardReg, e.dad)
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.d.Sys.Exec(e.ctx, sql, args...)
	e.must(err)
}

func (e *env) q(sql string, args []any, dest ...any) {
	e.t.Helper()
	e.must(e.d.Sys.QueryRow(e.ctx, sql, args...).Scan(dest...))
}

func (e *env) count(sql string, args ...any) (n int) {
	e.t.Helper()
	e.q(sql, args, &n)
	return
}

// post books paise on a registry account (positive: money arrived) against Uncategorized.
func (e *env) post(acc int64, d time.Time, paise int64, narration string) int64 {
	e.t.Helper()
	key := ledger.KeyUncategorizedExpense
	if paise > 0 {
		key = ledger.KeyUncategorizedIncome
	}
	var id int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		other, err := ledger.SystemAccount(e.ctx, tx, e.hh, key)
		if err != nil {
			return err
		}
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: d, Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acc, Paise: paise}, {AccountID: other, Paise: -paise}}})
		return err
	}))
	return id
}

func (e *env) run(now time.Time) oblig.RunResult {
	e.t.Helper()
	var res oblig.RunResult
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		// As the tick does: new messages read once, then obligations.
		if e.read, err = classify.Run(e.ctx, tx, e.hh, now); err != nil {
			return
		}
		res, err = oblig.Run(e.ctx, tx, e.hh, now)
		return
	}))
	return res
}

// sms sends one unparsed SMS from Kairav's phone through capture.
func (e *env) sms(text string, when time.Time) capture.Result {
	e.t.Helper()
	e.seq++
	return e.smsID(fmt.Sprintf("sms-%d", e.seq), text, when)
}

func (e *env) smsID(id, text string, when time.Time) capture.Result {
	e.t.Helper()
	var out []capture.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		out, err = capture.Ingest(e.ctx, tx, capture.Caller{HouseholdID: e.hh, MemberID: e.kairav, DeviceID: e.kDev},
			[]capture.Event{{ClientID: id, Source: "sms", Sender: "VM-SYNBNK", TextRedacted: text, ReceivedAt: when}})
		return
	}))
	return out[0]
}

type obl struct {
	id       int64
	member   *int64
	kind     string
	status   string
	expected *int64
	dueBy    *time.Time
	matcher  map[string]any
}

func (e *env) obligations(kind string) []obl {
	e.t.Helper()
	rows, err := e.d.Sys.Query(e.ctx, `SELECT id, member_id, kind, status, expected_paise, due_by, matcher FROM obligation
		WHERE household_id = $1 AND kind = $2 ORDER BY id`, e.hh, kind)
	e.must(err)
	var out []obl
	for rows.Next() {
		var o obl
		var m []byte
		e.must(rows.Scan(&o.id, &o.member, &o.kind, &o.status, &o.expected, &o.dueBy, &m))
		json.Unmarshal(m, &o.matcher)
		out = append(out, o)
	}
	return out
}

func (e *env) inbox(kind string) []map[string]any {
	e.t.Helper()
	rows, err := e.d.Sys.Query(e.ctx, `SELECT member_id, title, payload, status FROM inbox_item WHERE household_id = $1 AND kind = $2 ORDER BY id`, e.hh, kind)
	e.must(err)
	var out []map[string]any
	for rows.Next() {
		var member *int64
		var title, status string
		var p []byte
		e.must(rows.Scan(&member, &title, &p, &status))
		m := map[string]any{}
		json.Unmarshal(p, &m)
		m["_title"] = title
		m["_status"] = status
		if member != nil {
			m["_member"] = *member
		}
		out = append(out, m)
	}
	return out
}

const failedSMS = "Your UPI txn of Rs.500.00 to ACME STORES failed. If amount is debited from a/c XX2210, it will be reversed within 3-5 days. UPI Ref 412345678901"

func TestRefundOpenedBySMSThenMatchedAndClosed(t *testing.T) {
	e := setup(t)
	sent := at(2026, 11, 2)
	e.smsID("fail-1", failedSMS, sent)
	e.smsID("fail-1", failedSMS, sent) // the phone resends: no second obligation
	os := e.obligations(oblig.Refund)
	if len(os) != 1 || os[0].status != "open" || *os[0].expected != 50000 || *os[0].member != e.kairav ||
		!os[0].dueBy.Equal(day(2026, 11, 9)) {
		t.Fatalf("refund %+v", os)
	}
	// The merchant's "refund initiated" message for the same payment updates it (7 working days).
	e.sms("Refund of Rs 500.00 for your payment to ACME STORES has been initiated. UPI Ref 412345678901", at(2026, 11, 5))
	os = e.obligations(oblig.Refund)
	if len(os) != 1 || !os[0].dueBy.Equal(day(2026, 11, 16)) {
		t.Fatalf("after refund initiated %+v", os)
	}
	// Another merchant's credit of the same amount never closes it.
	e.post(e.bankAcc, day(2026, 11, 6), 50000, "NEFT CR SALARY ADVANCE EMPLOYER")
	e.run(at(2026, 11, 6))
	if os = e.obligations(oblig.Refund); os[0].status != "open" {
		t.Fatalf("closed by a stranger's credit")
	}
	credit := e.post(e.bankAcc, day(2026, 11, 8), 50000, "UPI REVERSAL ACME STORES 412345678901")
	res := e.run(at(2026, 11, 8))
	os = e.obligations(oblig.Refund)
	if os[0].status != "closed" || res.Match.Closed != 1 {
		t.Fatalf("not closed: %+v %+v", os, res)
	}
	if n := e.count(`SELECT count(*) FROM obligation_match WHERE obligation_id = $1 AND entry_id = $2 AND matched_by = 'auto' AND score >= 0.85`,
		os[0].id, credit); n != 1 {
		t.Fatal("match not recorded")
	}
	// Re-running changes nothing; the refund never escalates.
	e.run(at(2026, 11, 20))
	if len(e.inbox(oblig.KindRefundOverdue)) != 0 {
		t.Fatal("closed refund escalated")
	}
}

func TestDeclinedWithoutDebitOpensNothing(t *testing.T) {
	e := setup(t)
	e.sms("Txn of Rs 250 at CAFE declined due to insufficient balance.", at(2026, 11, 2))
	if n := len(e.obligations(oblig.Refund)); n != 0 {
		t.Fatalf("%d refunds", n)
	}
}

func TestAmbiguousCreditsLeaveRefundOpen(t *testing.T) {
	e := setup(t)
	e.sms(failedSMS, at(2026, 11, 2))
	e.post(e.bankAcc, day(2026, 11, 4), 50000, "ACME STORES REFUND")
	e.post(e.bankAcc, day(2026, 11, 4), 50000, "ACME STORES REFUND")
	res := e.run(at(2026, 11, 5))
	if os := e.obligations(oblig.Refund); os[0].status != "open" || res.Match.Ambiguous != 1 {
		t.Fatalf("%+v %+v", os, res)
	}
}

func TestRefundEscalatesWithDraft(t *testing.T) {
	e := setup(t)
	e.sms(failedSMS, at(2026, 11, 2))
	e.run(at(2026, 11, 9)) // the due date itself: not yet
	if len(e.inbox(oblig.KindRefundOverdue)) != 0 {
		t.Fatal("escalated on the due date")
	}
	e.run(at(2026, 11, 10))
	e.run(at(2026, 11, 11))
	os := e.obligations(oblig.Refund)
	items := e.inbox(oblig.KindRefundOverdue)
	if os[0].status != "escalated" || len(items) != 1 || items[0]["_member"] != e.kairav {
		t.Fatalf("%+v %+v", os, items)
	}
	f := items[0]["follow_up"].(map[string]any)
	subject, body := f["subject"].(string), f["body"].(string)
	if !strings.Contains(subject, "₹500") || !strings.Contains(subject, "2 November 2026") ||
		!strings.Contains(body, "ACME STORES") || len(f["steps"].([]any)) != 3 {
		t.Fatalf("draft %+v", f)
	}
	// A late refund still closes it, and takes the overdue card down.
	e.post(e.bankAcc, day(2026, 11, 25), 50000, "ACME STORES REFUND")
	e.run(at(2026, 11, 26))
	if os := e.obligations(oblig.Refund); os[0].status != "closed" {
		t.Fatalf("late refund %+v", os)
	}
	if items := e.inbox(oblig.KindRefundOverdue); len(items) != 1 || items[0]["_status"] != "resolved" {
		t.Fatalf("overdue card left up %+v", items)
	}
}

// The refund's credit arrives in an imported bank statement, after the overdue card went up: the
// import itself closes the refund and takes the card down, without waiting for the next tick.
func TestStatementImportClearsOverdueRefund(t *testing.T) {
	e := setup(t)
	e.sms(failedSMS, at(2026, 11, 2))
	e.run(at(2026, 11, 20))
	if items := e.inbox(oblig.KindRefundOverdue); len(items) != 1 || items[0]["_status"] != "open" {
		t.Fatalf("overdue %+v", items)
	}
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) error {
		_, err := ingest.ImportStatement(e.ctx, tx, ingest.ImportRequest{HouseholdID: e.hh, MemberID: e.kairav,
			RegistryID: e.bankReg, FileName: "bank.csv", Data: []byte(bankRefundCSV)})
		return err
	}))
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := oblig.AfterStatement(e.ctx, tx, e.hh, at(2026, 12, 1))
		return err
	}))
	if os := e.obligations(oblig.Refund); os[0].status != "closed" {
		t.Fatalf("refund not closed by the statement %+v", os)
	}
	if items := e.inbox(oblig.KindRefundOverdue); items[0]["_status"] != "resolved" {
		t.Fatalf("overdue card left up %+v", items)
	}
}

const cardCSV = `Card No: 4111XXXXXXXX4417
Statement Period : 01/11/2026 to 30/11/2026
Payment Due Date : 20/12/2026
Total Amount Due : Rs. 10,000.00
Minimum Amount Due : Rs. 500.00
Date,Details,Amount,Dr/Cr
03/11/2026,SHOP A,"6,000.00",Dr
20/11/2026,SHOP B,"4,000.00",Dr
`

func TestCardBillNudgesMinimumAndOverdue(t *testing.T) {
	e := setup(t)
	var res ingest.ImportResult
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		res, err = ingest.ImportStatement(e.ctx, tx, ingest.ImportRequest{HouseholdID: e.hh, MemberID: e.kairav,
			RegistryID: e.cardReg, FileName: "card.csv", Data: []byte(cardCSV)})
		return
	}))
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := oblig.AfterStatement(e.ctx, tx, e.hh, at(2026, 12, 1))
		return err
	}))
	os := e.obligations(oblig.CardBill)
	if len(os) != 1 || *os[0].expected != 1000000 || !os[0].dueBy.Equal(day(2026, 12, 20)) || *os[0].member != e.dad ||
		os[0].matcher["minimum_paise"].(float64) != 50000 {
		t.Fatalf("card bill %+v (import %+v)", os, res)
	}
	e.run(at(2026, 12, 10))
	if n := len(e.inbox(oblig.KindCardBillDue)); n != 0 {
		t.Fatalf("nudged 10 days early: %d", n)
	}
	e.run(at(2026, 12, 15))
	e.run(at(2026, 12, 16))
	items := e.inbox(oblig.KindCardBillDue)
	if len(items) != 1 || items[0]["stage"] != "5d" || items[0]["_member"] != e.dad {
		t.Fatalf("5 days %+v", items)
	}
	// A payment of more than the minimum but less than the total.
	e.post(e.cardAcc, day(2026, 12, 17), 200000, "PAYMENT RECEIVED THANK YOU")
	e.run(at(2026, 12, 17))
	min := 0
	for _, it := range e.inbox(oblig.KindCardBillDue) {
		if it["stage"] == "minimum_only" {
			min++
			if it["left_paise"].(float64) != 800000 {
				t.Fatalf("%+v", it)
			}
		}
	}
	if min != 1 || e.obligations(oblig.CardBill)[0].status != "open" {
		t.Fatal("minimum warning")
	}
	e.run(at(2026, 12, 19))
	e.run(at(2026, 12, 21))
	stages := map[string]int{}
	for _, it := range e.inbox(oblig.KindCardBillDue) {
		stages[it["stage"].(string)]++
	}
	if stages["5d"] != 1 || stages["1d"] != 1 || stages["overdue"] != 1 || stages["minimum_only"] != 1 {
		t.Fatalf("stages %v", stages)
	}
	if os := e.obligations(oblig.CardBill); os[0].status != "escalated" {
		t.Fatalf("not escalated %+v", os)
	}
	// One bill, one card: the overdue card takes the 5-day and 1-day nudges down.
	for _, it := range e.inbox(oblig.KindCardBillDue) {
		want := "open"
		if it["stage"] == "5d" || it["stage"] == "1d" {
			want = "resolved"
		}
		if it["_status"] != want {
			t.Fatalf("stage %v is %v", it["stage"], it["_status"])
		}
	}
	// The rest paid: closed.
	e.post(e.cardAcc, day(2026, 12, 22), 800000, "PAYMENT RECEIVED THANK YOU")
	e.run(at(2026, 12, 22))
	if os := e.obligations(oblig.CardBill); os[0].status != "closed" {
		t.Fatalf("not closed %+v", os)
	}
	if n := e.count(`SELECT count(*) FROM obligation_match WHERE obligation_id = $1`, os[0].id); n != 2 {
		t.Fatalf("%d payments matched", n)
	}
	// Paid: none of its cards stay up.
	for _, it := range e.inbox(oblig.KindCardBillDue) {
		if it["_status"] != "resolved" {
			t.Fatalf("card left up after paying %+v", it)
		}
	}
}

func TestSubscriptionDetectedMissedAndPriceChange(t *testing.T) {
	e := setup(t)
	// Older, unrelated noise and three monthly charges.
	e.post(e.bankAcc, day(2026, 9, 3), -120000, "POS GROCERY MART")
	for _, d := range []time.Time{day(2026, 8, 20), day(2026, 9, 20), day(2026, 10, 21)} {
		e.post(e.bankAcc, d, -64900, "POS STREAMFLIX COM")
	}
	res := e.run(at(2026, 10, 25))
	os := e.obligations(oblig.Subscription)
	if res.SubscriptionsOpened != 1 || len(os) != 1 || *os[0].expected != 64900 || !os[0].dueBy.Equal(day(2026, 11, 21)) ||
		os[0].matcher["recurrence"] != "monthly" || *os[0].member != e.kairav {
		t.Fatalf("%+v %+v", res, os)
	}
	if n := e.count(`SELECT count(*) FROM obligation_match WHERE obligation_id = $1`, os[0].id); n != 3 {
		t.Fatalf("%d past charges recorded", n)
	}
	e.run(at(2026, 10, 26)) // idempotent
	if len(e.obligations(oblig.Subscription)) != 1 {
		t.Fatal("opened twice")
	}
	// November's charge at a new price.
	e.post(e.bankAcc, day(2026, 11, 21), -79900, "POS STREAMFLIX COM")
	res = e.run(at(2026, 11, 22))
	os = e.obligations(oblig.Subscription)
	alerts := e.inbox(oblig.KindSubscriptionAlert)
	if res.Match.Charged != 1 || res.Match.PriceChanges != 1 || *os[0].expected != 79900 || !os[0].dueBy.Equal(day(2026, 12, 21)) ||
		len(alerts) != 1 || alerts[0]["alert"] != "price_change" || alerts[0]["new_paise"].(float64) != 79900 {
		t.Fatalf("%+v %+v %+v", res, os, alerts)
	}
	// December's charge never comes.
	e.run(at(2026, 12, 26))
	if n := len(e.inbox(oblig.KindSubscriptionAlert)); n != 1 {
		t.Fatalf("missed too early: %d", n)
	}
	e.run(at(2026, 12, 27))
	e.run(at(2026, 12, 28))
	alerts = e.inbox(oblig.KindSubscriptionAlert)
	os = e.obligations(oblig.Subscription)
	if len(alerts) != 2 || alerts[1]["alert"] != "missed" || alerts[1]["expected_on"] != "2026-12-21" ||
		!os[0].dueBy.Equal(day(2027, 1, 21)) || os[0].status != "open" {
		t.Fatalf("%+v %+v", alerts, os)
	}
}

func TestMandateSMSOpensSubscription(t *testing.T) {
	e := setup(t)
	text := "Your e-mandate for Rs 649.00 towards STREAMFLIX has been successfully registered. Frequency: Monthly. Next debit on 05 Dec 2026"
	e.sms(text, at(2026, 11, 20))
	e.sms(text, at(2026, 11, 21)) // the bank repeats it: one subscription
	os := e.obligations(oblig.Subscription)
	if len(os) != 1 || !os[0].dueBy.Equal(day(2026, 12, 5)) || *os[0].expected != 64900 || os[0].matcher["merchant_key"] != "name:streamflix" {
		t.Fatalf("%+v", os)
	}
	e.post(e.bankAcc, day(2026, 12, 5), -64900, "ACH DEBIT STREAMFLIX")
	res := e.run(at(2026, 12, 6))
	if os = e.obligations(oblig.Subscription); res.Match.Charged != 1 || !os[0].dueBy.Equal(day(2027, 1, 5)) {
		t.Fatalf("%+v %+v", res, os)
	}
}

func TestReimbursementWeeklyFollowUp(t *testing.T) {
	e := setup(t)
	amount := int64(250000)
	due, from := day(2026, 11, 10), day(2026, 11, 1)
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, _, err := oblig.Open(e.ctx, tx, oblig.Obligation{HouseholdID: e.hh, MemberID: &e.kairav, Kind: oblig.Reimbursement,
			Title: "Club trip fuel", ExpectedPaise: &amount, DueFrom: &from, DueBy: &due, Counterparty: "Hiking Club",
			Matcher: oblig.Matcher{Direction: "credit", CounterpartyWords: oblig.Words("Hiking Club"), OpenEnded: true}.Map(), OpenedBy: "user"})
		return err
	}))
	e.run(at(2026, 11, 11))
	e.run(at(2026, 11, 12)) // same week
	e.run(at(2026, 11, 18)) // next week
	items := e.inbox(oblig.KindReimbursement)
	if len(items) != 2 || !strings.Contains(items[0]["follow_up"].(map[string]any)["subject"].(string), "Club trip fuel") {
		t.Fatalf("%+v", items)
	}
	e.post(e.bankAcc, day(2026, 11, 19), 250000, "NEFT CR HIKING CLUB")
	e.run(at(2026, 11, 19))
	if os := e.obligations(oblig.Reimbursement); os[0].status != "closed" {
		t.Fatalf("%+v", os)
	}
}

// A failure notice that doesn't say money left opens a refund only when the debit is already in.
func TestFailureNoticeMatchedToEarlierDebit(t *testing.T) {
	e := setup(t)
	paid := at(2026, 11, 2)
	debit := func(id, ref string, when time.Time) {
		e.t.Helper()
		e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
			_, err := capture.Ingest(e.ctx, tx, capture.Caller{HouseholdID: e.hh, MemberID: e.kairav, DeviceID: e.kDev},
				[]capture.Event{{ClientID: id, Source: "sms", Sender: "VM-SYNBNK", ReceivedAt: when,
					TextRedacted: "Rs 640.00 debited from a/c XX2210 to METRO RAIL. UPI Ref " + ref,
					Parsed: &capture.Parsed{AmountPaise: 64000, Direction: "debit", AccountLast4: "2210", AccountKind: "bank",
						Reference: ref, Counterparty: "METRO RAIL", OccurredAt: &when}}})
			return err
		}))
	}
	// No debit: the failure alone opens nothing.
	e.sms("UPI transaction of Rs 640.00 to METRO RAIL failed. UPI Ref 600000000001", paid)
	if n := len(e.obligations(oblig.Refund)); n != 0 {
		t.Fatalf("%d refunds without a debit", n)
	}
	// The debit came first (same reference): the failure means it is owed back.
	debit("d-2", "600000000002", paid)
	e.sms("UPI transaction of Rs 640.00 to METRO RAIL failed. UPI Ref 600000000002", paid.Add(2*time.Minute))
	os := e.obligations(oblig.Refund)
	if len(os) != 1 || *os[0].expected != 64000 {
		t.Fatalf("%+v", os)
	}
	if n := e.count(`SELECT count(*) FROM proposal_evidence WHERE kind = 'refund_notice'`); n != 1 {
		t.Fatal("failure notice not filed on the debit")
	}
	cards := e.inbox("agent_question")
	if len(cards) != 1 || !strings.Contains(cards[0]["_title"].(string), "failed, but ₹640 left") ||
		cards[0]["flag"].(map[string]any)["kind"] != oblig.KindRefundWatch {
		t.Fatalf("%+v", cards)
	}
	// Wrong PIN never took money, whatever was debited before.
	debit("d-3", "600000000003", paid.Add(time.Hour))
	e.sms("UPI transaction of Rs 640.00 to METRO RAIL failed due to incorrect PIN. UPI Ref 600000000003", paid.Add(time.Hour+time.Minute))
	if n := len(e.obligations(oblig.Refund)); n != 1 {
		t.Fatalf("%d refunds after a wrong PIN", n)
	}
}

const bankRefundCSV = `Synthetic Bank Ltd
Statement of account for XXXXXXXX2210
Period: 01/11/2026 to 30/11/2026

Date,Narration,Chq./Ref.No.,Value Dt,Withdrawal Amt.,Deposit Amt.,Closing Balance
05/11/2026,NEFT-ACME PAYROLL-NOV,N305260001,05/11/2026,,"85,000.00","1,35,000.00"
24/11/2026,UPI REVERSAL ACME STORES 412345678901,412345678901,24/11/2026,,500.00,"1,35,500.00"
`

// Read from history months late (prod 2026-12-16): the refund came back more than 180 days before the
// statement was imported, to a card another member holds. It still closes the refund.
func TestOldRefundOnAnotherMembersAccount(t *testing.T) {
	e := setup(t)
	e.sms(failedSMS, at(2026, 5, 2))
	if os := e.obligations(oblig.Refund); len(os) != 1 || *os[0].member != e.kairav {
		t.Fatalf("refund %+v", os)
	}
	var dadAcc int64
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "card", Institution: "Dad Card", Last4: str("5774")})
		if err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&dadAcc)
	}))
	e.post(dadAcc, day(2026, 5, 4), 50000, "ACME STORES REFUND")
	e.run(at(2026, 12, 16))
	if os := e.obligations(oblig.Refund); os[0].status != "closed" {
		t.Fatalf("old refund on dad's card left open %+v", os)
	}
	for _, it := range e.inbox(oblig.KindRefundOverdue) {
		if it["_status"] != "resolved" {
			t.Fatalf("overdue card up %+v", it)
		}
	}
}

// A merchant's refund to a card that a card bill counted as a payment (prod: Rezoni ₹899 on 5774): once
// the bill is settled, the refund it names takes the credit back.
func TestRefundTakesCreditFromSettledCardBill(t *testing.T) {
	e := setup(t)
	e.sms("Statement for Synthetic Card Credit Card ending XX4417 generated. Total Amt Due: Rs.500.00, Min Amt Due: Rs.100.00. Pay by 20-Nov-2026.", at(2026, 11, 1))
	e.post(e.cardAcc, day(2026, 11, 4), 50000, "ACME STORES REFUND")
	e.run(at(2026, 11, 5))
	if os := e.obligations(oblig.CardBill); len(os) != 1 || os[0].status != "closed" {
		t.Fatalf("bill %+v", os)
	}
	e.sms(failedSMS, at(2026, 11, 2)) // read late
	e.run(at(2026, 11, 6))
	if os := e.obligations(oblig.Refund); len(os) != 1 || os[0].status != "closed" {
		t.Fatalf("refund %+v", os)
	}
}
