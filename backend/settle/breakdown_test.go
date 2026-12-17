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

func (e *env) answer(member, transfer int64, counts string) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) error {
		return settle.Answer(e.ctx, tx, e.hh, member, member == e.dad, transfer, counts, "", e.base)
	})
}

// cardSMS ingests a card SMS (money leaving the card) on the member's phone.
func (e *env) cardSpend(member int64, last4 string, paise int64, ref string, offset time.Duration) capture.Result {
	e.t.Helper()
	at := e.base.Add(offset)
	ev := capture.Event{ClientID: ref + last4, Source: "sms", Sender: "VM-SYNBNK", TextRedacted: "card message " + ref, ReceivedAt: at,
		Parsed: &capture.Parsed{AmountPaise: paise, Direction: "debit", AccountLast4: last4, AccountKind: "card",
			Reference: ref, Counterparty: "SWEETS SHOP", OccurredAt: &at}}
	var out []capture.Result
	e.sys(func(tx pgx.Tx) (err error) {
		out, err = capture.Ingest(e.ctx, tx, e.caller(member), []capture.Event{ev})
		return
	})
	if out[0].Status != "new" {
		e.t.Fatalf("card sms: %+v", out[0])
	}
	return out[0]
}

// Each balance lists what adds up to it, both ways, and an answered transfer joins it.
func TestBalanceLinesAndTransferAnswers(t *testing.T) {
	e := setup(t)
	e.userOf(e.kReg, e.priya)
	e.spend(e.kReg, 50000, e.priya, "member", &e.priya)
	e.sms(e.priya, "7788", "debit", 20000, "500000000001", 0)
	e.sms(e.kairav, "2210", "credit", 20000, "500000000002", time.Hour)
	if n := e.pair(e.base.Add(24 * time.Hour)); n != 1 {
		t.Fatalf("paired %d", n)
	}
	r := e.compute()
	wantBalances(t, r, settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})
	if len(r.Balances[0].Lines) != 1 || r.Balances[0].Lines[0].Kind != "spend" || r.Balances[0].Lines[0].AmountPaise != 50000 {
		t.Fatalf("lines: %+v", r.Balances[0].Lines)
	}
	if len(r.Unanswered) != 1 || r.Unanswered[0].FromMember != e.priya || r.Unanswered[0].ToMember != e.kairav {
		t.Fatalf("unanswered: %+v", r.Unanswered)
	}
	xfer := r.Unanswered[0].TransferID

	// Dad isn't a side of it and isn't... the admin: he may still answer. Kairav says paying back.
	e.answer(e.kairav, xfer, settle.CountsOwed)
	r = e.compute()
	wantBalances(t, r, settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 30000})
	ls := r.Balances[0].Lines
	if len(ls) != 2 || ls[0].AmountPaise != 50000 || ls[1].AmountPaise != -20000 || ls[1].TransferID != xfer || ls[1].Counts != "owed" {
		t.Fatalf("lines: %+v", ls)
	}
	if len(r.Unanswered) != 0 {
		t.Fatalf("unanswered: %+v", r.Unanswered)
	}

	// Support instead: no debt, shown as support.
	e.answer(e.priya, xfer, settle.CountsSupport)
	r = e.compute()
	wantBalances(t, r, settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})
	if len(r.Allowances) != 1 || r.Allowances[0].Giver != e.priya || r.Allowances[0].AmountPaise != 20000 {
		t.Fatalf("allowances: %+v", r.Allowances)
	}

	// A gift: support given, and the purpose is kept.
	e.answer(e.priya, xfer, "gift")
	r = e.compute()
	wantBalances(t, r, settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})
	if len(r.Allowances) != 1 || r.Allowances[0].AmountPaise != 20000 {
		t.Fatalf("gift allowances: %+v", r.Allowances)
	}

	// Their own money: counts nowhere at all.
	e.answer(e.priya, xfer, "own_money")
	r = e.compute()
	wantBalances(t, r, settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})
	if len(r.Allowances) != 0 || len(r.Unanswered) != 0 {
		t.Fatalf("own money: %+v %+v", r.Allowances, r.Unanswered)
	}
	// Next time Priya sends Kairav money, their own money is offered first.
	if got := r.Suggest(settle.Line{FromMember: e.priya, ToMember: e.kairav}); got[0] != "own_money" {
		t.Fatalf("suggest: %v", got)
	}

	// For family expenses: Priya funded the family, Kairav holds it. The pool owes Priya, Kairav
	// owes the pool.
	e.answer(e.kairav, xfer, "family")
	r = e.compute()
	wantBalances(t, r,
		settle.Balance{Debtor: settle.Pool, Creditor: e.priya, AmountPaise: 20000},
		settle.Balance{Debtor: e.kairav, Creditor: settle.Pool, AmountPaise: 20000},
		settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 50000})

	// Paying back, with the member's words kept.
	e.sys(func(tx pgx.Tx) error {
		return settle.Answer(e.ctx, tx, e.hh, e.kairav, false, xfer, "paying_back", "for the concert tickets", e.base)
	})
	r = e.compute()
	wantBalances(t, r, settle.Balance{Debtor: e.priya, Creditor: e.kairav, AmountPaise: 30000})
	if ls := r.Balances[0].Lines; ls[1].Purpose != "paying_back" || ls[1].Note != "for the concert tickets" {
		t.Fatalf("lines: %+v", ls)
	}
	e.sys(func(tx pgx.Tx) error {
		if err := settle.Answer(e.ctx, tx, e.hh, e.kairav, false, xfer, "bribe", "", e.base); err == nil {
			t.Fatalf("bad answer taken")
		}
		return nil
	})

	// Someone outside the transfer (not the admin) can't answer it.
	var other int64
	e.sys(func(tx pgx.Tx) error {
		code, err := household.CreateInvite(e.ctx, tx, e.hh, &e.dad, household.InviteRequest{DisplayName: "Guest"})
		if err != nil {
			return err
		}
		dev, err := household.RegisterDevice(e.ctx, tx, code, key(200), "phone", nil)
		other = dev.MemberID
		return err
	})
	e.sys(func(tx pgx.Tx) error {
		if err := settle.Answer(e.ctx, tx, e.hh, other, false, xfer, settle.CountsOwed, "", e.base); err != settle.ErrNoTransfer {
			t.Fatalf("outsider answered: %v", err)
		}
		return nil
	})
}

// Money leaving a card is a purchase: it is never paired with someone's credit of the same amount.
func TestCardPurchaseIsNotATransfer(t *testing.T) {
	e := setup(t)
	mkCard := func() household.Account {
		var a household.Account
		e.sys(func(tx pgx.Tx) (err error) {
			a, err = household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "card", Institution: "Synthetic Bank", Last4: str("5774")})
			return
		})
		return a
	}
	card := mkCard()
	_ = card
	e.cardSpend(e.dad, "5774", 120000, "600000000001", 0)
	e.sms(e.kairav, "2210", "credit", 120000, "600000000002", -72*time.Hour)
	if n := e.pair(e.base.Add(24 * time.Hour)); n != 0 {
		t.Fatalf("paired a card purchase: %d", n)
	}
}

// "Not a transfer" (and the app's own fix for card purchases paired before) undoes a pair: both
// payments are asked about again, the money leaves the clearing account, and they never pair again.
func TestUnpair(t *testing.T) {
	for _, how := range []string{"member", "heal"} {
		t.Run(how, func(t *testing.T) {
			e := setup(t)
			var out capture.Result
			if how == "heal" {
				e.sys(func(tx pgx.Tx) error {
					_, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "card", Institution: "Synthetic Bank", Last4: str("5774")})
					return err
				})
				out = e.cardSpend(e.dad, "5774", 120000, "600000000001", 0)
			} else {
				out = e.sms(e.kairav, "2210", "debit", 120000, "600000000001", 0)
			}
			in := e.sms(e.priya, "7788", "credit", 120000, "600000000002", time.Hour)
			var xfer int64
			if how == "heal" {
				// Book the pair the way the old matcher did.
				e.sys(func(tx pgx.Tx) error {
					clearing, err := ledger.SystemAccount(e.ctx, tx, e.hh, ledger.KeyTransfers)
					if err != nil {
						return err
					}
					oe, err := capture.PostTransfer(e.ctx, tx, *out.ProposalID, clearing, e.base)
					if err != nil {
						return err
					}
					ie, err := capture.PostTransfer(e.ctx, tx, *in.ProposalID, clearing, e.base)
					if err != nil {
						return err
					}
					return tx.QueryRow(e.ctx, `INSERT INTO household_transfer (household_id, out_entry_id, in_entry_id, from_registry_id, to_registry_id, amount_paise, method)
						SELECT $1, $2, $3, o.registry_id, i.registry_id, 120000, 'auto' FROM txn_proposal o, txn_proposal i WHERE o.id = $4 AND i.id = $5 RETURNING id`,
						e.hh, *oe, *ie, *out.ProposalID, *in.ProposalID).Scan(&xfer)
				})
				e.pair(e.base.Add(24 * time.Hour)) // heals it, and pairs nothing new
			} else {
				if n := e.pair(e.base.Add(24 * time.Hour)); n != 1 {
					t.Fatalf("paired %d", n)
				}
				xfer = e.compute().Unanswered[0].TransferID
				e.answer(e.priya, xfer, settle.CountsNotTransfer)
				if n := e.pair(e.base.Add(24 * time.Hour)); n != 0 {
					t.Fatalf("paired again: %d", n)
				}
			}
			if n := e.count(`SELECT count(*) FROM household_transfer`); n != 0 {
				t.Fatalf("%d transfers left", n)
			}
			for _, pid := range []int64{*out.ProposalID, *in.ProposalID} {
				if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND status = 'pending' AND decided_by IS NULL`, pid); n != 1 {
					t.Fatalf("proposal %d not pending again", pid)
				}
			}
			b := e.balances()
			if b[clearingName] != 0 || b["Expenses:Uncategorized"] != 120000 || b["Income:Uncategorized"] != -120000 {
				t.Fatalf("balances: %v", b)
			}
			// The entry that undid the pair posts only to shared accounts, yet it belongs to Priya's
			// private credit: only she sees it (prod showed "Not a transfer: …" of Prachi's card to Kairav).
			if how == "member" {
				var undo int64
				e.sys(func(tx pgx.Tx) error {
					return tx.QueryRow(e.ctx, `SELECT u.id FROM txn_proposal p JOIN journal_entry o ON o.id = p.entry_id
						JOIN journal_entry u ON u.raw_event_id = o.raw_event_id AND u.id > o.id WHERE p.id = $1`, *in.ProposalID).Scan(&undo)
				})
				for member, want := range map[int64]int{e.kairav: 0, e.dad: 0, e.priya: 1} {
					var n int
					e.must(db.AsMember(e.ctx, e.d.App, e.hh, member, func(tx pgx.Tx) error {
						return tx.QueryRow(e.ctx, `SELECT count(*) FROM journal_entry WHERE id = $1`, undo).Scan(&n)
					}))
					if n != want {
						t.Fatalf("member %d sees the undo entry %d times, want %d", member, n, want)
					}
				}
			}
			// Filing the debit now moves it out of Uncategorized.
			var cat int64
			e.sys(func(tx pgx.Tx) error {
				var err error
				cat, err = ledger.EnsureAccount(e.ctx, tx, e.hh, dining, "expense", nil)
				return err
			})
			_ = cat
			payer := e.kairav
			if how == "heal" {
				payer = e.dad
			}
			e.sys(func(tx pgx.Tx) error {
				_, err := capture.Apply(e.ctx, tx, capture.Caller{HouseholdID: e.hh, MemberID: payer}, capture.Answer{ProposalID: *out.ProposalID, Action: "change", Category: dining}, e.base)
				return err
			})
			b = e.balances()
			if b["Expenses:Uncategorized"] != 0 || b[dining] != 120000 {
				t.Fatalf("after filing: %v", b)
			}
		})
	}
}
