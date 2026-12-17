package capture_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/debitcard"
	"github.com/kairavsheth/money-agent/backend/household"
)

func TestKindNamed(t *testing.T) {
	for _, c := range []struct{ text, last4, want string }{
		{"Rs.5000.00 has been debited from HDFC Bank Account Number XX9260 towards NJ INDIA", "9260", "bank"},
		{"Rs.600.00 has been debited from your HDFC Bank RuPay Credit Card XX4250 to paytmqr", "4250", "card"},
		{"Thank you for using your HDFC Bank Debit Card ending 0162 for ATM withdrawal for Rs 5000.00", "0162", "debit_card"},
		{"Withdrawn Rs.5000 From HDFC Bank Card x0162 At SION On 2026-04-15 Not You? SMS BLOCK DC 0162 to XX0808", "0162", "card"},
		{"Rs 450 spent", "1234", ""},
	} {
		if got := debitcard.KindNamed(c.text, c.last4); got != c.want {
			t.Errorf("%q: %q, want %q", c.text, got, c.want)
		}
	}
	if !debitcard.IsDebitCardText("Withdrawn Rs.5000 From HDFC Bank Card x0162 Not You? SMS BLOCK DC 0162") {
		t.Error("BLOCK DC is a debit card")
	}
	if debitcard.IsDebitCardText("Spent Rs.500 On HDFC Bank Card 5774 At AMAZON. Not You? SMS BLOCK CC 5774") {
		t.Error("BLOCK CC is a credit card")
	}
	if got := debitcard.BankNamed("Rs 500 spent on Debit Card XX0162 from A/c XX9260", "0162"); got != "9260" {
		t.Errorf("bank named: %q", got)
	}
}

// atm is an ATM withdrawal SMS on the synthetic bank's debit card ··0162.
func (e *env) atm(id string, offset time.Duration, amount int64) capture.Event {
	at := e.base.Add(offset)
	p := capture.Parsed{AmountPaise: amount, Direction: "debit", AccountLast4: "0162", AccountKind: "card",
		Counterparty: "SION EAST", OccurredAt: &at}
	return capture.Event{ClientID: id, Source: "sms", Sender: "VM-SYNBNK",
		TextRedacted: "Withdrawn Rs.5000 From Synthetic Bank Card x0162 At SION EAST. Not You? SMS BLOCK DC 0162",
		Parsed:       &p, ReceivedAt: at}
}

func (e *env) regOf(pid int64) (kind string, reg int64) {
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT g.kind, g.id FROM txn_proposal p JOIN account_registry g ON g.id = p.registry_id
			WHERE p.id = $1`, pid).Scan(&kind, &reg)
	})
	return
}

// Kairav (2026-12-16): a debit card has its own number and may draw on several accounts. It is never
// a credit card; with one account its spends go there, with several they wait for proof.
func TestDebitCard(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.atm("a1", 0, 500000))
	if r.Status != "new" {
		t.Fatalf("%+v", r)
	}
	kind, card := e.regOf(*r.ProposalID)
	if kind != "debit_card" {
		t.Fatalf("booked to a %s", kind)
	}
	if n := e.count(`SELECT count(*) FROM account WHERE name LIKE 'Liabilities:Card:%'`); n != 0 {
		t.Fatalf("a credit card was made for a debit card: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'registry_prompt' AND payload->>'draws_from' = 'true'
		AND (payload->>'registry_id')::bigint = $1 AND jsonb_array_length(payload->'choices') = 0`, card); n != 1 {
		t.Fatalf("draws-from prompt: %d", n)
	}

	// "It draws on 2210": the held withdrawal moves to the bank account, and the next one goes straight there.
	e.sys(func(tx pgx.Tx) error {
		return household.UpdateAccount(e.ctx, tx, e.hh, e.kairav, card,
			household.AccountPatch{AddDrawsFrom: []int64{e.bank.ID}}, time.Now())
	})
	if _, reg := e.regOf(*r.ProposalID); reg != e.bank.ID {
		t.Fatalf("held withdrawal not moved: %d", reg)
	}
	r2 := e.one(e.kairav, e.atm("a2", 24*time.Hour, 200000))
	if _, reg := e.regOf(*r2.ProposalID); reg != e.bank.ID {
		t.Fatalf("one linked account: booked to %d", reg)
	}

	// A second account: now a spend waits on the card until the bank says.
	var other household.Account
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		other, err = household.CreateAccount(e.ctx, tx, e.hh, e.kairav,
			household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("9260")})
		return
	}))
	e.sys(func(tx pgx.Tx) error {
		return household.UpdateAccount(e.ctx, tx, e.hh, e.kairav, card,
			household.AccountPatch{AddDrawsFrom: []int64{other.ID}}, time.Now())
	})
	r3 := e.one(e.kairav, e.atm("a3", 48*time.Hour, 300000))
	if _, reg := e.regOf(*r3.ProposalID); reg != card {
		t.Fatalf("two linked accounts: booked to %d, want held on %d", reg, card)
	}
	// File it while held (cash to the wallet, say): it posts on the card's own account.
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r3.ProposalID, Action: "change", Category: "Expenses:Misc"}); err != nil {
		t.Fatal(err)
	}
	// The bank's own alert for ··9260 a minute later is the same money: kept once, booked there.
	bankAlert := e.debit("b3", 48*time.Hour+time.Minute, func(p *capture.Parsed) {
		p.AmountPaise, p.AccountLast4, p.Reference, p.VPA, p.Counterparty = 300000, "9260", "", "", "ATM"
	})
	bankAlert.TextRedacted = "Rs.3000.00 debited from a/c XX9260 ATM WDL"
	b := e.one(e.kairav, bankAlert)
	if b.Status != "duplicate" || *b.ProposalID != *r3.ProposalID {
		t.Fatalf("bank alert: %+v", b)
	}
	if _, reg := e.regOf(*r3.ProposalID); reg != other.ID {
		t.Fatalf("held withdrawal not settled by the alert: %d", reg)
	}
	bal := e.balances()
	if bal["Assets:DebitCard:Synthetic-Bank-0162"] != 0 || bal["Assets:Bank:Synthetic-Bank-9260"] != -300000 {
		t.Fatalf("balances: %v", bal)
	}

	// Another held spend with no proof is asked about after a week, with the card's accounts as chips.
	r4 := e.one(e.kairav, e.atm("a4", 72*time.Hour, 100000))
	if _, reg := e.regOf(*r4.ProposalID); reg != card {
		t.Fatal("not held")
	}
	var res capture.DebitCardResult
	e.sys(func(tx pgx.Tx) (err error) {
		res, err = capture.DebitCards(e.ctx, tx, e.hh, time.Now().Add(8*24*time.Hour))
		return
	})
	if res.Asked != 1 {
		t.Fatalf("%+v", res)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'debit_card_paid_from'
		AND (payload->>'proposal_id')::bigint = $1 AND jsonb_array_length(payload->'choices') = 2`, *r4.ProposalID); n != 1 {
		t.Fatalf("paid-from card: %d", n)
	}
}

// Before 2026-12-16 a debit card's number was registered as a credit card. The family job turns it
// into a debit card and asks which account it draws from.
func TestDebitCardRekind(t *testing.T) {
	e := setup(t)
	var card int64
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) error {
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.kairav,
			household.Account{Kind: "card", Institution: "Synthetic Bank", Last4: str("0162")})
		card = a.ID
		return err
	}))
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE account_registry SET verified_at = NULL WHERE id = $1`, card)
		return err
	})
	// Captured as the old readers did: a "card", which the kind check now catches on the way in, so
	// file it against the registry directly.
	ev := e.atm("old", 0, 500000)
	r := e.ingest(e.kairav, ev)[0]
	if _, reg := e.regOf(*r.ProposalID); reg == card {
		t.Fatal("new capture still went to the credit card")
	}
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `UPDATE txn_proposal SET registry_id = $2 WHERE id = $1`, *r.ProposalID, card)
		if err != nil {
			return err
		}
		// The debit card registered on the way in is the twin; drop it to test the in-place fix.
		_, err = tx.Exec(e.ctx, `UPDATE account_registry SET archived_at = now() WHERE kind = 'debit_card'`)
		return err
	})
	var res capture.DebitCardResult
	e.sys(func(tx pgx.Tx) (err error) {
		res, err = capture.DebitCards(e.ctx, tx, e.hh, time.Now())
		return
	})
	if res.Rekinded != 1 {
		t.Fatalf("%+v", res)
	}
	if n := e.count(`SELECT count(*) FROM account_registry g JOIN account a ON a.id = g.account_id
		WHERE g.id = $1 AND g.kind = 'debit_card' AND a.name = 'Assets:DebitCard:Synthetic-Bank-0162' AND a.kind = 'asset'`, card); n != 1 {
		t.Fatal("not converted")
	}
}

// A held debit card spend is settled by the bank statement line of one of its accounts.
func TestDebitCardStatementSettles(t *testing.T) {
	e := setup(t)
	r := e.one(e.kairav, e.atm("a1", 0, 45000))
	_, card := e.regOf(*r.ProposalID)
	var other household.Account
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		other, err = household.CreateAccount(e.ctx, tx, e.hh, e.kairav,
			household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str("9260")})
		return
	}))
	e.sys(func(tx pgx.Tx) error {
		return household.UpdateAccount(e.ctx, tx, e.hh, e.kairav, card,
			household.AccountPatch{AddDrawsFrom: []int64{e.bank.ID, other.ID}}, time.Now())
	})
	if _, reg := e.regOf(*r.ProposalID); reg != card {
		t.Fatal("should still be held with two accounts")
	}
	e.importCSV("one.csv", statementCSV("02/11/2026", "402912345678"))
	if _, reg := e.regOf(*r.ProposalID); reg != e.bank.ID {
		t.Fatalf("statement line didn't settle it: %d", reg)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND entry_id IS NOT NULL`, *r.ProposalID); n != 1 {
		t.Fatal("not attached to the statement entry")
	}
}
