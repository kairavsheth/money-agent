package settle_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/settle"
)

const cardName = "Liabilities:Card:Synthetic-Bank-4250"

// Synthetic, shaped like HDFC's two messages for one card payment.
const (
	paidText      = "DEAR SYNBANK CARDMEMBER, PAYMENT OF Rs. 6942.00 RECEIVED TOWARDS YOUR CREDIT CARD ENDING WITH XX50 ON 7-12-2026."
	processedText = "SynBank Cardmember, Payment of Rs 6942 was credited to your card ending XX50 on 07/DEC/2026."
)

func (e *env) card() household.Account {
	var out household.Account
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		out, err = household.CreateAccount(e.ctx, tx, e.hh, e.kairav, household.Account{Kind: "card", Institution: "Synthetic Bank", Last4: str("4250")})
		return
	}))
	return out
}

// cardSMS ingests a credit on the card ending 4250 with the given text and counterparty.
func (e *env) cardSMS(text, counterparty string, paise int64, offset time.Duration) capture.Result {
	e.t.Helper()
	at := e.base.Add(offset)
	e.seq++
	ev := capture.Event{ClientID: text[:12] + at.String(), Source: "sms", Sender: "VM-SYNCRD", TextRedacted: text, ReceivedAt: at,
		Parsed: &capture.Parsed{AmountPaise: paise, Direction: "credit", AccountLast4: "4250", AccountKind: "card",
			Counterparty: counterparty, OccurredAt: &at}}
	var out []capture.Result
	e.sys(func(tx pgx.Tx) (err error) {
		out, err = capture.Ingest(e.ctx, tx, e.caller(e.kairav), []capture.Event{ev})
		return
	})
	return out[0]
}

func (e *env) fileCards(now time.Time) (n int) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) (err error) { n, err = settle.CardPayments(e.ctx, tx, e.hh, now); return })
	return
}

func noIncome(t *testing.T, b map[string]int64) {
	t.Helper()
	for name, v := range b {
		if len(name) >= 7 && name[:7] == "Income:" && v != 0 {
			t.Fatalf("%s = %d: a card payment was booked as income (%v)", name, v, b)
		}
	}
}

func TestCardPaymentTwoMessagesThenStatement(t *testing.T) {
	e := setup(t)
	card := e.card()
	first := e.cardSMS(paidText, "", 694200, 0)
	if first.Status != "new" || first.ProposalID == nil || first.NudgeID != nil {
		t.Fatalf("first message: %+v", first)
	}
	second := e.cardSMS(processedText, "Credit Card Bill Payment", 694200, 26*time.Hour)
	if second.Status != "duplicate" || second.ProposalID == nil || *second.ProposalID != *first.ProposalID {
		t.Fatalf("second message should be the same payment: %+v", second)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND status = 'confirmed' AND decided_by = 'card_payment'`, *first.ProposalID); n != 1 {
		t.Fatal("card payment not filed as a transfer")
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND status <> 'answered'`, *first.ProposalID); n != 0 {
		t.Fatal("a filed card payment should ask nothing")
	}
	if n := e.count(`SELECT count(*) FROM proposal_evidence WHERE proposal_id = $1`, *first.ProposalID); n != 1 {
		t.Fatalf("the second message should be a source of the first, got %d", n)
	}
	b := e.balances()
	noIncome(t, b)
	if b[cardName] != 694200 || b[clearingName] != -694200 {
		t.Fatalf("balances: %v", b)
	}
	// No bank SMS ever came; nothing pairs yet.
	if n := e.pair(e.base.Add(48 * time.Hour)); n != 0 {
		t.Fatalf("paired %d with no bank side", n)
	}
	// The bank statement arrives weeks later with the debit, a day before the card's credit.
	e.line(e.kReg, -694200, e.base.AddDate(0, 0, -1), "NEFT DR CARD PAYMENT")
	if n := e.pair(e.base.AddDate(0, 0, 30)); n != 1 {
		t.Fatalf("paired %d, want 1", n)
	}
	if n := e.count(`SELECT count(*) FROM household_transfer WHERE from_registry_id = $1 AND to_registry_id = $2 AND amount_paise = 694200`, e.kReg.ID, card.ID); n != 1 {
		t.Fatal("the transfer should run from the bank account to the card")
	}
	b = e.balances()
	noIncome(t, b)
	if b[clearingName] != 0 || b[kName] != -694200 || b[cardName] != 694200 || b["Expenses:Uncategorized"] != 0 {
		t.Fatalf("balances: %v", b)
	}
	// The card statement's line for it is linked to the filed payment (same as any captured payment),
	// so a later tick finds nothing more to file.
	if n := e.fileCards(e.base.AddDate(0, 0, 30)); n != 0 {
		t.Fatalf("filed %d again", n)
	}
}

func TestCardPaymentBankSMSDaysEarlier(t *testing.T) {
	e := setup(t)
	card := e.card()
	out := e.sms(e.kairav, "2210", "debit", 500000, "600000000001", -3*24*time.Hour)
	in := e.cardSMS("Thank you for your payment of Rs 5,000 towards your Synthetic Bank Credit Card XX50", "", 500000, 0)
	if in.Status != "new" {
		t.Fatalf("card side: %+v", in)
	}
	if n := e.pair(e.base.Add(time.Hour)); n != 1 {
		t.Fatalf("paired %d, want 1 (card payments may take days to reach the card)", n)
	}
	if n := e.count(`SELECT count(*) FROM household_transfer t JOIN txn_proposal o ON o.entry_id = t.out_entry_id
		WHERE o.id = $1 AND t.to_registry_id = $2`, *out.ProposalID, card.ID); n != 1 {
		t.Fatal("bank debit not paired with the card payment")
	}
	noIncome(t, e.balances())
}

func TestCardPaymentRefundStaysAQuestion(t *testing.T) {
	e := setup(t)
	e.card()
	r := e.cardSMS("Refund of Rs 499 credited to your Synthetic Bank Credit Card XX50 from Amazon", "Amazon", 49900, 0)
	if r.Status != "new" || r.NudgeID == nil {
		t.Fatalf("a refund should still be asked about: %+v", r)
	}
	if n := e.count(`SELECT count(*) FROM card_payment`); n != 0 {
		t.Fatal("a refund is not a card payment")
	}
}

func TestCardPaymentsBookedAsIncomeAreReclassified(t *testing.T) {
	e := setup(t)
	card := e.card()
	// Before this fix: a captured card payment answered as income, its repeat message also answered
	// as income, and a card statement's payment line posted to Income:Uncategorized.
	old := e.cardSMS("Credit to card XX50", "Someone", 694200, 0)
	dup := e.cardSMS("Another credit to card XX50", "Someone", 694200, 26*time.Hour)
	for _, r := range []capture.Result{old, dup} {
		if r.Status != "new" {
			t.Fatalf("setup: %+v", r)
		}
		e.sys(func(tx pgx.Tx) error {
			_, err := capture.Apply(e.ctx, tx, e.caller(e.kairav), capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Income:Other"}, e.base)
			return err
		})
	}
	e.exec(`UPDATE txn_proposal SET counterparty = 'Credit Card Bill Payment' WHERE id IN ($1, $2)`, *old.ProposalID, *dup.ProposalID)
	e.sys(func(tx pgx.Tx) error {
		var ev int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, source, source_ref, received_at, body_redacted, content_sha256)
			VALUES ($1, 'csv', 'stmt-test', now(), 'line', 'x') RETURNING id`, e.hh).Scan(&ev); err != nil {
			return err
		}
		inc, err := ledger.SystemAccount(e.ctx, tx, e.hh, ledger.KeyUncategorizedIncome)
		if err != nil {
			return err
		}
		_, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: e.base.AddDate(0, 0, -20), Narration: "PAYMENT RECEIVED - THANK YOU",
			RawEventID: &ev, CreatedBy: "system", Postings: []ledger.Posting{{AccountID: e.account(card), Paise: 300000}, {AccountID: inc, Paise: -300000}}})
		return err
	})
	if b := e.balances(); b["Income:Other"] != -1388400 || b["Income:Uncategorized"] != -300000 {
		t.Fatalf("setup balances: %v", b)
	}

	if n := e.fileCards(e.base.Add(48 * time.Hour)); n != 3 {
		t.Fatalf("filed %d, want 3 (one payment, its repeat, the statement line)", n)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND status = 'rejected' AND decided_by = 'duplicate'`, *dup.ProposalID); n != 1 {
		t.Fatal("the repeat message should be left out")
	}
	b := e.balances()
	noIncome(t, b)
	if b[cardName] != 694200+300000 || b[clearingName] != -(694200+300000) {
		t.Fatalf("balances: %v", b)
	}
	// Idempotent.
	if n := e.fileCards(e.base.Add(72 * time.Hour)); n != 0 {
		t.Fatalf("filed %d again", n)
	}
	// Both wait for their bank debits, then pair.
	e.line(e.kReg, -694200, e.base, "CC PAYMENT")
	e.line(e.kReg, -300000, e.base.AddDate(0, 0, -21), "CC PAYMENT")
	if n := e.pair(e.base.Add(72 * time.Hour)); n != 2 {
		t.Fatalf("paired %d, want 2", n)
	}
	b = e.balances()
	noIncome(t, b)
	if b[clearingName] != 0 || b["Expenses:Uncategorized"] != 0 || b[kName] != -994200 {
		t.Fatalf("balances: %v", b)
	}
}
