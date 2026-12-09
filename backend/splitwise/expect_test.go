package splitwise_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	_ "github.com/kairavsheth/money-agent/backend/capture" // files settle-up cards (splitwise.FileProposal)
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type fakeCreator struct {
	got []splitwise.NewExpense
	id  int64
	err error
}

func (f *fakeCreator) CreateExpense(_ context.Context, x splitwise.NewExpense) (int64, error) {
	if err := x.Validate(); err != nil {
		return 0, err
	}
	f.got = append(f.got, x)
	return f.id, f.err
}

// TestExpect: a split marked on a payment waits for its Splitwise expense, asks after a few days,
// is added to Splitwise on the member's tap and matched when sync brings it in; a match whose people
// or shares differ says so; "Not splitting" takes the split off; a settle-up that arrived as an
// unanswered payment card is filed as money from the person and shows as one transfer in History.
func TestExpect(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	settle := map[string]any{"id": 31, "description": "Payment", "cost": "500.0", "currency_code": "INR", "payment": true,
		"date": "2026-11-20T09:00:00Z", "updated_at": "2026-11-20T10:00:00Z",
		"users":      []any{u(rohan, "Rohan", "500.0", "0.0"), u(me, "Kairav", "0.0", "500.0")},
		"repayments": []any{rp(me, rohan, "500.0")}}
	// Kairav said Priya and Rohan; Splitwise has only Priya, half each.
	pizza := map[string]any{"id": 32, "description": "Pizza", "cost": "900.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T15:00:00Z", "updated_at": "2026-11-20T10:00:00Z",
		"users":      []any{u(me, "Kairav", "900.0", "450.0"), u(priya, "Priya", "0.0", "450.0")},
		"repayments": []any{rp(priya, me, "450.0")}}
	// Added from the app (id 99): Kairav paid ₹1,200, Rohan owes ₹600.
	added := map[string]any{"id": 99, "description": "Toit", "cost": "1200.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T12:00:00Z", "updated_at": "2026-11-24T10:00:00Z",
		"users":      []any{u(me, "Kairav", "1200.0", "600.0"), u(rohan, "Rohan", "0.0", "600.0")},
		"repayments": []any{rp(rohan, me, "600.0")}}
	fake := &fakeSplitwise{expenses: [][]map[string]any{{settle, pizza}, {added}}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	api := &splitwise.Client{BaseURL: srv.URL, Token: "test-key"}

	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sys := func(f func(tx pgx.Tx) error) { t.Helper(); must(db.InTx(ctx, d.Sys, f)) }

	var hh, kairav, bankAcc, food, uncatIn int64
	sys(func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		return splitwise.Link(ctx, tx, hh, kairav, me, "SPLITWISE_TOKEN_KAIRAV")
	})
	last4 := "2210"
	var bank household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		return
	}))
	sys(func(tx pgx.Tx) (err error) {
		if err = tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&bankAcc); err != nil {
			return err
		}
		if food, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food:Dining", "expense", nil); err != nil {
			return err
		}
		if uncatIn, err = ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedIncome); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO splitwise_contact (member_id, household_id, kind, splitwise_id, name)
			VALUES ($1, $2, 'friend', $3, 'Rohan Mehta'), ($1, $2, 'friend', $4, 'Priya Shah')`, kairav, hh, rohan, priya)
		return err
	})
	n := 0
	// card inserts a captured payment; filed ones are posted to Dining and may carry a split.
	card := func(tx pgx.Tx, day int, dir, who string, paise int64, filed bool, split []string) (pid, entry int64) {
		t.Helper()
		n++
		var ev int64
		must(tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', $3, now(), 'VM-SYNBNK', 'redacted', 'x') RETURNING id`, hh, kairav, fmt.Sprintf("sms-%d", n)).Scan(&ev))
		date := time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC)
		status := "pending"
		var entryArg, catArg *int64
		if filed {
			signed := paise
			if dir == "debit" {
				signed = -paise
			}
			id, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: date, Narration: who, RawEventID: &ev, CreatedBy: "user",
				Postings: []ledger.Posting{{AccountID: bankAcc, Paise: signed}, {AccountID: food, Paise: -signed}}})
			must(err)
			entry, status, entryArg, catArg = id, "confirmed", &id, &food
		}
		must(tx.QueryRow(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, counterparty, confidence, status, entry_id, category_account_id, registry_id, split_with)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0.9, $9, $10, $11, $12, $13) RETURNING id`,
			hh, kairav, ev, fmt.Sprintf("k-%d", n), date, paise, dir, who, status, entryArg, catArg, bank.ID, split).Scan(&pid))
		return
	}
	var settleCard, toitEntry, pizzaEntry, cabEntry int64
	sys(func(tx pgx.Tx) error {
		settleCard, _ = card(tx, 20, "credit", "ROHAN MEHTA", 50000, false, nil)
		_, toitEntry = card(tx, 19, "debit", "Toit", 120000, true, []string{"Rohan"})
		_, pizzaEntry = card(tx, 19, "debit", "Pizza Express", 90000, true, []string{"Priya", "Rohan"})
		_, cabEntry = card(tx, 19, "debit", "Uber", 30000, true, []string{"Priya"})
		return nil
	})
	conn := splitwise.Connection{HouseholdID: hh, MemberID: kairav, MemberName: "Kairav", SplitwiseUserID: me}
	run := func(now time.Time) (mr splitwise.MatchResult, er splitwise.ExpectResult) {
		t.Helper()
		sys(func(tx pgx.Tx) (err error) {
			if _, err = splitwise.Sync(ctx, tx, conn, api, now); err != nil {
				return err
			}
			if mr, err = splitwise.Match(ctx, tx, hh, now); err != nil {
				return err
			}
			er, err = splitwise.Expect(ctx, tx, hh, now)
			return
		})
		return
	}
	bal := func(acc int64) int64 {
		t.Helper()
		var b int64
		sys(func(tx pgx.Tx) (err error) { b, err = ledger.Balance(ctx, tx, acc, time.Time{}); return })
		return b
	}
	item := func(kind string) (title, body string, open bool) {
		t.Helper()
		sys(func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `SELECT title, payload::text, status = 'open' FROM inbox_item WHERE kind = $1 ORDER BY id DESC LIMIT 1`, kind).
				Scan(&title, &body, &open)
			if err == pgx.ErrNoRows {
				return nil
			}
			return err
		})
		return
	}

	mr, er := run(time.Date(2026, 11, 20, 12, 0, 0, 0, ist))
	if mr.Linked != 2 || er.Picked != 3 || er.Matched != 1 || er.Differs != 1 || er.Asked != 0 {
		t.Fatalf("first run: match %+v, expect %+v", mr, er)
	}
	// The settle-up card was filed as money from Rohan: never income.
	var status, by string
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status, decided_by FROM txn_proposal WHERE id = $1`, settleCard).Scan(&status, &by)
	})
	if status != "confirmed" || by != "splitwise" || bal(uncatIn) != 0 {
		t.Fatalf("settle-up card: %s by %s, Income:Uncategorized %d", status, by, bal(uncatIn))
	}
	title, body, open := item("splitwise_split_differs")
	if !open || title != "Pizza on Splitwise isn't split the way you said" ||
		!strings.Contains(body, "Rohan is not on it; your share there is ₹450, you said ₹300") {
		t.Fatalf("differs: %q %s", title, body)
	}

	// History: the settle-up is one transfer; Pizza is one row with Kairav's ₹450 share in Dining.
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		rows, err := home.Timeline(ctx, tx, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "", 0)
		if err != nil {
			return err
		}
		got := map[int64]home.Row{}
		for _, r := range rows {
			got[r.EntryID] = r
		}
		if r := got[pizzaEntry]; r.Kind != "spend" || r.AmountPaise != -45000 || r.SplitwisePaise != 45000 {
			t.Errorf("pizza row: %+v", r)
		}
		transfers := 0
		for _, r := range rows {
			if r.Kind == "transfer" && r.AmountPaise == 50000 && r.SplitwisePaise == -50000 {
				transfers++
			}
			if r.Kind == "income" {
				t.Errorf("income row: %+v", r)
			}
		}
		if transfers != 1 || len(rows) != 4 {
			t.Errorf("rows: %+v", rows)
		}
		return nil
	}))

	// Inside the window nothing is asked; after it, Toit and the cab ask.
	if _, er = run(time.Date(2026, 11, 22, 12, 0, 0, 0, ist)); er.Asked != 0 {
		t.Fatalf("inside window: %+v", er)
	}
	if _, er = run(time.Date(2026, 11, 23, 12, 0, 0, 0, ist)); er.Asked != 2 {
		t.Fatalf("after window: %+v", er)
	}
	if _, er = run(time.Date(2026, 11, 23, 13, 0, 0, 0, ist)); er.Asked != 0 {
		t.Fatalf("re-run asks again: %+v", er)
	}
	var toitTitle, toitDraft string
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT i.title, i.payload->'draft'->>'summary' FROM inbox_item i JOIN splitwise_expect x
			ON i.dedupe_key = 'sw-expect:' || x.id WHERE x.entry_id = $1`, toitEntry).Scan(&toitTitle, &toitDraft)
	})
	if toitTitle != "₹1,200 Toit, split with Rohan, isn't on Splitwise yet" || toitDraft != "₹600 Rohan, ₹600 you" {
		t.Fatalf("toit card: %q, draft %q", toitTitle, toitDraft)
	}

	// "Not splitting" on the cab.
	sys(func(tx pgx.Tx) error { return splitwise.NotSplitting(ctx, tx, hh, kairav, cabEntry) })
	sys(func(tx pgx.Tx) error {
		var split *[]string
		if err := tx.QueryRow(ctx, `SELECT split_with FROM txn_proposal WHERE entry_id = $1`, cabEntry).Scan(&split); err != nil {
			return err
		}
		if split != nil {
			t.Errorf("cab still split: %v", *split)
		}
		return nil
	})

	// "Add to Splitwise" on Toit: Rohan ₹600, Kairav paid all and owes ₹600.
	fc := &fakeCreator{id: 99}
	dr, id, err := splitwise.Create(ctx, d.Sys, fc, hh, kairav, toitEntry, time.Date(2026, 11, 23, 14, 0, 0, 0, ist))
	if err != nil || id != 99 || len(fc.got) != 1 {
		t.Fatalf("create: %v %d %v", err, id, fc.got)
	}
	x := fc.got[0]
	if x.CostPaise != 120000 || x.PayerID != me || x.Description != "Toit" || len(x.Shares) != 2 ||
		x.Shares[0].UserID != rohan || x.Shares[0].OwedPaise != 60000 || x.Shares[1].UserID != me || x.Shares[1].OwedPaise != 60000 {
		t.Fatalf("sent %+v (draft %+v)", x, dr)
	}
	if _, _, err := splitwise.Create(ctx, d.Sys, fc, hh, kairav, toitEntry, time.Now()); err == nil || len(fc.got) != 1 {
		t.Fatalf("second tap must not add it twice: %v", err)
	}
	if _, _, open := item("splitwise_expected"); open {
		// the cab's card was the last one opened and is resolved by Not splitting; Toit's by the add
		t.Fatalf("expected cards still open")
	}

	// Sync brings the added expense in: it is matched to Toit, and Dining holds Kairav's share.
	fake.round = 1
	mr, er = run(time.Date(2026, 11, 24, 12, 0, 0, 0, ist))
	if mr.Linked != 1 || er.Matched != 1 || er.Differs != 0 {
		t.Fatalf("after the add: match %+v, expect %+v", mr, er)
	}
	if b := bal(food); b != 60000+45000+30000 { // Toit and Pizza shares, the cab in full
		t.Fatalf("Dining: %d", b)
	}
	var matched string
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT status FROM splitwise_expect WHERE entry_id = $1`, toitEntry).Scan(&matched)
	})
	if matched != "matched" {
		t.Fatalf("toit expect: %s", matched)
	}
}

// TestMatchManually pairs a Splitwise expense with a payment the member picks, and refuses the
// wrong direction or a second match.
func TestMatchManually(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	gift := map[string]any{"id": 41, "description": "Gift for Anu", "cost": "2100.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-10T09:00:00Z", "updated_at": "2026-11-10T10:00:00Z",
		"users":      []any{u(me, "Kairav", "2100.0", "1050.0"), u(priya, "Priya", "0.0", "1050.0")},
		"repayments": []any{rp(priya, me, "1050.0")}}
	fake := &fakeSplitwise{expenses: [][]map[string]any{{gift}}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	api := &splitwise.Client{BaseURL: srv.URL, Token: "test-key"}
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, kairav, bankAcc, uncatEx, uncatIn int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		return splitwise.Link(ctx, tx, hh, kairav, me, "SPLITWISE_TOKEN_KAIRAV")
	}))
	last4 := "2210"
	var bank household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		return
	}))
	var debit, credit int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if err = tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&bankAcc); err != nil {
			return err
		}
		uncatEx, _ = ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedExpense)
		uncatIn, _ = ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedIncome)
		day := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
		// Paid ₹2,000 in cash-back-adjusted card spend: too far from ₹2,100 to match on its own.
		if debit, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: "GIFT SHOP", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: bankAcc, Paise: -200000}, {AccountID: uncatEx, Paise: 200000}}}); err != nil {
			return err
		}
		credit, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: "REFUND", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: bankAcc, Paise: 200000}, {AccountID: uncatIn, Paise: -200000}}})
		if err != nil {
			return err
		}
		conn := splitwise.Connection{HouseholdID: hh, MemberID: kairav, MemberName: "Kairav", SplitwiseUserID: me}
		if _, err := splitwise.Sync(ctx, tx, conn, api, time.Date(2026, 11, 12, 12, 0, 0, 0, ist)); err != nil {
			return err
		}
		res, err := splitwise.Match(ctx, tx, hh, time.Date(2026, 11, 12, 12, 0, 0, 0, ist))
		if res.Linked != 0 {
			t.Fatalf("auto-matched: %+v", res)
		}
		return err
	}))
	var link int64
	must(d.Sys.QueryRow(ctx, `SELECT id FROM splitwise_link WHERE splitwise_expense_id = 41`).Scan(&link))
	var near []splitwise.NearbyItem
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) { near, err = splitwise.Nearby(ctx, tx, hh, kairav, debit, 5); return }))
	if len(near) != 1 || near[0].LinkID != link || near[0].AmountPaise != 210000 {
		t.Fatalf("nearby: %+v", near)
	}
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error { return splitwise.MatchManually(ctx, tx, hh, kairav, credit, link) })
	if err == nil || !strings.Contains(err.Error(), "came in") {
		t.Fatalf("credit for an expense: %v", err)
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error { return splitwise.MatchManually(ctx, tx, hh, kairav, debit, link) }))
	err = db.InTx(ctx, d.Sys, func(tx pgx.Tx) error { return splitwise.MatchManually(ctx, tx, hh, kairav, debit, link) })
	if err == nil {
		t.Fatal("matched twice")
	}
	var method string
	must(d.Sys.QueryRow(ctx, `SELECT method FROM splitwise_match WHERE link_id = $1`, link).Scan(&method))
	if method != "confirmed" {
		t.Fatalf("method %s", method)
	}
}

func TestNewExpenseValidate(t *testing.T) {
	ok := splitwise.NewExpense{Description: "Dinner", CostPaise: 1000, PayerID: me,
		Shares: []splitwise.Share{{UserID: rohan, OwedPaise: 500}, {UserID: me, OwedPaise: 500}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string]splitwise.NewExpense{
		"sum":     {Description: "D", CostPaise: 1000, PayerID: me, Shares: []splitwise.Share{{UserID: rohan, OwedPaise: 400}, {UserID: me, OwedPaise: 500}}},
		"alone":   {Description: "D", CostPaise: 1000, PayerID: me, Shares: []splitwise.Share{{UserID: me, OwedPaise: 1000}}},
		"unknown": {Description: "D", CostPaise: 1000, PayerID: me, Shares: []splitwise.Share{{Name: "Anu", OwedPaise: 500}, {UserID: me, OwedPaise: 500}}},
		"twice":   {Description: "D", CostPaise: 1000, PayerID: me, Shares: []splitwise.Share{{UserID: rohan, OwedPaise: 500}, {UserID: rohan, OwedPaise: 500}}},
	} {
		if err := x.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestExpectRefillsPeople: Splitwise expenses kept before splitwise_link stored who was on them
// have no people, so a matched split was never compared. Sync reads them once more to fill the
// people in, and Expect then checks the match again and asks when the split differs.
func TestExpectRefillsPeople(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	// Kairav said Priya and Rohan; Splitwise has only Priya, half each.
	pizza := map[string]any{"id": 32, "description": "Pizza", "cost": "900.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T15:00:00Z", "updated_at": "2026-11-20T10:00:00Z",
		"users":      []any{u(me, "Kairav", "900.0", "450.0"), u(priya, "Priya", "0.0", "450.0")},
		"repayments": []any{rp(priya, me, "450.0")}}
	fake := &fakeSplitwise{expenses: [][]map[string]any{{pizza}, {pizza}}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	api := &splitwise.Client{BaseURL: srv.URL, Token: "test-key"}

	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sys := func(f func(tx pgx.Tx) error) { t.Helper(); must(db.InTx(ctx, d.Sys, f)) }
	var hh, kairav, bankAcc, food int64
	sys(func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		return splitwise.Link(ctx, tx, hh, kairav, me, "SPLITWISE_TOKEN_KAIRAV")
	})
	last4 := "2210"
	var bank household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		return
	}))
	var pizzaEntry int64
	sys(func(tx pgx.Tx) (err error) {
		if err = tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&bankAcc); err != nil {
			return err
		}
		if food, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food:Dining", "expense", nil); err != nil {
			return err
		}
		var ev int64
		if err = tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', 'sms-1', now(), 'VM-SYNBNK', 'redacted', 'x') RETURNING id`, hh, kairav).Scan(&ev); err != nil {
			return err
		}
		date := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
		if pizzaEntry, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: date, Narration: "Pizza Express", RawEventID: &ev, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: bankAcc, Paise: -90000}, {AccountID: food, Paise: 90000}}}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, counterparty, confidence, status, entry_id, category_account_id, registry_id, split_with)
			VALUES ($1, $2, $3, 'k-1', $4, 90000, 'debit', 'Pizza Express', 0.9, 'confirmed', $5, $6, $7, $8)`,
			hh, kairav, ev, date, pizzaEntry, food, bank.ID, []string{"Priya", "Rohan"})
		return err
	})
	conn := splitwise.Connection{HouseholdID: hh, MemberID: kairav, MemberName: "Kairav", SplitwiseUserID: me}
	differs := func() (open int, saved *string) {
		t.Helper()
		sys(func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE kind = 'splitwise_split_differs' AND status = 'open'`).Scan(&open); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT differs FROM splitwise_expect`).Scan(&saved)
		})
		return
	}

	// As in prod before the fix: synced, then the people forgotten, then matched without them.
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, ist)
	sys(func(tx pgx.Tx) error {
		if _, err := splitwise.Sync(ctx, tx, conn, api, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE splitwise_link SET people = NULL, last_synced_at = now() - interval '1 day'`); err != nil {
			return err
		}
		if _, err := splitwise.Match(ctx, tx, hh, now); err != nil {
			return err
		}
		er, err := splitwise.Expect(ctx, tx, hh, now)
		if err == nil && (er.Matched != 1 || er.Differs != 0) {
			t.Fatalf("matched without people: %+v", er)
		}
		return err
	})
	if open, saved := differs(); open != 0 || saved != nil {
		t.Fatalf("before refill: %d cards, differs %v", open, saved)
	}

	// The next tick refills the people and the match is checked again.
	fake.round = 1
	var er splitwise.ExpectResult
	sys(func(tx pgx.Tx) (err error) {
		if _, err = splitwise.Sync(ctx, tx, conn, api, now.Add(time.Hour)); err != nil {
			return err
		}
		if _, err = splitwise.Match(ctx, tx, hh, now.Add(time.Hour)); err != nil {
			return err
		}
		er, err = splitwise.Expect(ctx, tx, hh, now.Add(time.Hour))
		return
	})
	open, saved := differs()
	if er.Differs != 1 || open != 1 || saved == nil || !strings.Contains(*saved, "Rohan is not on it") {
		t.Fatalf("after refill: %+v, %d cards, differs %v", er, open, saved)
	}
	var nulls int
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM splitwise_link WHERE people IS NULL`).Scan(&nulls)
	})
	if nulls != 0 {
		t.Fatalf("%d links still without people", nulls)
	}

	// History finds the folded row by what was paid and by Kairav's share.
	for _, words := range []string{"900", "₹450"} {
		must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
			rows, err := home.Timeline(ctx, tx, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), words, 0)
			if err == nil && (len(rows) != 1 || rows[0].EntryID != pizzaEntry || rows[0].AmountPaise != -45000 || rows[0].SplitwisePaise != 45000) {
				t.Errorf("search %q: %+v", words, rows)
			}
			return err
		}))
	}

	// Checked once: a later tick doesn't ask again.
	sys(func(tx pgx.Tx) (err error) {
		er, err = splitwise.Expect(ctx, tx, hh, now.Add(2*time.Hour))
		return
	})
	if er.Matched != 0 || er.Differs != 0 {
		t.Fatalf("checked again: %+v", er)
	}
}
