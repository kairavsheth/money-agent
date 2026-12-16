package splitwise_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestRupees(t *testing.T) {
	for p, want := range map[int64]string{340000: "₹3,400", 12345: "₹123.45", 100: "₹1", 1234567890: "₹1,23,45,678.90",
		99999900: "₹9,99,999", -50000: "-₹500"} {
		if got := splitwise.Rupees(p); got != want {
			t.Errorf("Rupees(%d) = %q, want %q", p, got, want)
		}
	}
}

// TestMatch pairs Splitwise items with bank entries: a captured dinner the member paid, a settle-up
// received into the bank, an ambiguous pair, an item with no payment at all, a change of category
// and an edited expense.
func TestMatch(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	ts := "2026-11-20T10:00:00Z"
	dinner := map[string]any{"id": 11, "description": "Dinner at Toit", "cost": "3000.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T15:00:00Z", "updated_at": ts,
		"users":      []any{u(me, "Kairav", "3000.0", "1000.0"), u(priya, "Priya", "0.0", "1000.0"), u(rohan, "Rohan", "0.0", "1000.0")},
		"repayments": []any{rp(priya, me, "1000.0"), rp(rohan, me, "1000.0")}}
	// Rohan owed ₹999.60 and sent ₹1,000 by UPI: a settle-up rounded to the rupee still matches.
	settle := map[string]any{"id": 12, "description": "Payment", "cost": "999.60", "currency_code": "INR", "payment": true,
		"date": "2026-11-20T09:00:00Z", "updated_at": ts,
		"users":      []any{u(rohan, "Rohan", "999.60", "0.0"), u(me, "Kairav", "0.0", "999.60")},
		"repayments": []any{rp(me, rohan, "999.60")}}
	cab := map[string]any{"id": 13, "description": "Cab", "cost": "600.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T20:00:00Z", "updated_at": ts,
		"users":      []any{u(priya, "Priya", "600.0", "300.0"), u(me, "Kairav", "0.0", "300.0")},
		"repayments": []any{rp(me, priya, "300.0")}}
	movie := map[string]any{"id": 14, "description": "Movie", "cost": "800.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T18:00:00Z", "updated_at": ts,
		"users":      []any{u(me, "Kairav", "800.0", "400.0"), u(priya, "Priya", "0.0", "400.0")},
		"repayments": []any{rp(priya, me, "400.0")}}
	lunch := map[string]any{"id": 15, "description": "Lunch", "cost": "1500.0", "currency_code": "INR", "payment": false,
		"date": "2026-11-19T07:00:00Z", "updated_at": ts,
		"users":      []any{u(me, "Kairav", "1500.0", "500.0"), u(rohan, "Rohan", "0.0", "1000.0")},
		"repayments": []any{rp(rohan, me, "1000.0")}}
	dinner2 := map[string]any{}
	for k, v := range dinner {
		dinner2[k] = v
	}
	dinner2["updated_at"] = "2026-11-26T10:00:00Z"
	dinner2["users"] = []any{u(me, "Kairav", "3000.0", "1500.0"), u(priya, "Priya", "0.0", "750.0"), u(rohan, "Rohan", "0.0", "750.0")}
	dinner2["repayments"] = []any{rp(priya, me, "750.0"), rp(rohan, me, "750.0")}
	fake := &fakeSplitwise{expenses: [][]map[string]any{{dinner, settle, cab, movie, lunch}, {dinner2}}}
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

	var hh, kairav, bankAcc, food, groceries, uncatIn, uncatEx int64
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
		if groceries, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food:Groceries", "expense", nil); err != nil {
			return err
		}
		if uncatIn, err = ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedIncome); err != nil {
			return err
		}
		uncatEx, err = ledger.SystemAccount(ctx, tx, hh, ledger.KeyUncategorizedExpense)
		return err
	})
	post := func(tx pgx.Tx, day int, narr string, paise, counter int64) int64 {
		id, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC),
			Narration: narr, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: bankAcc, Paise: paise}, {AccountID: counter, Paise: -paise}}})
		must(err)
		return id
	}
	var dinnerEntry, settleEntry int64
	sys(func(tx pgx.Tx) error {
		// The dinner was captured and categorised as Dining.
		dinnerEntry = post(tx, 19, "TOIT BREWPUB", -300000, food)
		var ev int64
		if err := tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, 'sms', 'sms-dinner', now(), 'VM-SYNBNK', 'Rs.3000.00 debited', 'x') RETURNING id`, hh, kairav).Scan(&ev); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, counterparty, confidence, status, entry_id, category_account_id)
			VALUES ($1, $2, $3, 'k-dinner', '2026-11-19', 300000, 'debit', 'Toit', 0.9, 'confirmed', $4, $5)`,
			hh, kairav, ev, dinnerEntry, food); err != nil {
			return err
		}
		// Rohan's settle-up arrived a day later, from a statement line.
		settleEntry = post(tx, 21, "UPI/ROHAN/402911112222", 100000, uncatIn)
		// Two identical debits for the movie: no clear winner.
		post(tx, 19, "PVR CINEMAS", -80000, uncatEx)
		post(tx, 19, "INOX", -80000, uncatEx)
		// A debit of the dinner's amount a week away is out of the window.
		post(tx, 26, "Something else", -300000, uncatEx)
		return nil
	})

	conn := splitwise.Connection{HouseholdID: hh, MemberID: kairav, MemberName: "Kairav", SplitwiseUserID: me}
	run := func(now time.Time) (res splitwise.MatchResult) {
		t.Helper()
		sys(func(tx pgx.Tx) (err error) {
			if _, err = splitwise.Sync(ctx, tx, conn, api, now); err != nil {
				return err
			}
			res, err = splitwise.Match(ctx, tx, hh, now)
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
	swExp, swClear := int64(0), int64(0)
	sys(func(tx pgx.Tx) (err error) {
		if swExp, err = ledger.SystemAccount(ctx, tx, hh, ledger.KeySplitwiseExpense); err != nil {
			return err
		}
		swClear, err = ledger.SystemAccount(ctx, tx, hh, ledger.KeySplitwiseClearing)
		return
	})
	openItems := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		sys(func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT dedupe_key, title FROM inbox_item WHERE kind = 'splitwise_unmatched' AND status = 'open'`)
			if err != nil {
				return err
			}
			var k, title string
			_, err = pgx.ForEachRow(rows, []any{&k, &title}, func() error { out[k] = title; return nil })
			return err
		})
		return out
	}

	// The day after: dinner and settle-up link; movie and lunch wait; the cab needs nothing.
	res := run(time.Date(2026, 11, 20, 12, 0, 0, 0, ist))
	if res.Checked != 4 || res.Linked != 2 || res.Waiting != 2 || res.Unmatched != 0 {
		t.Fatalf("first run: %+v", res)
	}
	if b := bal(food); b != 100000 {
		t.Fatalf("Dining should hold Kairav's ₹1,000 share, has %d", b)
	}
	if b := bal(uncatIn); b != 0 {
		t.Fatalf("Income:Uncategorized after the settle-up match: %d", b)
	}
	if b := bal(swClear); b != 0 {
		t.Fatalf("settlements clearing should net to zero: %d", b)
	}
	// Dinner nets to zero in Expenses:Splitwise; what's left is the cab (+300), the movie (-400) and
	// the lunch (-1000), not yet explained.
	if b := bal(swExp); b != 30000-40000-100000-40 {
		t.Fatalf("Expenses:Splitwise: %d", b)
	}
	var score float64
	var method string
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT score::float8, method FROM splitwise_match WHERE bank_entry_id = $1`, dinnerEntry).Scan(&score, &method)
	})
	if score != 0.95 || method != "auto" {
		t.Fatalf("dinner match: %v %s", score, method)
	}
	if n := len(openItems()); n != 0 {
		t.Fatalf("no inbox item inside the window, got %d", n)
	}

	// Running again changes nothing.
	if res := run(time.Date(2026, 11, 20, 13, 0, 0, 0, ist)); res.Linked != 0 || res.Checked != 2 {
		t.Fatalf("second run: %+v", res)
	}

	// Past the window: movie (ambiguous) and lunch (nothing) become inbox items.
	res = run(time.Date(2026, 11, 23, 9, 0, 0, 0, ist))
	if res.Unmatched != 2 || res.Linked != 0 {
		t.Fatalf("after the window: %+v", res)
	}
	items := openItems()
	if len(items) != 2 {
		t.Fatalf("inbox: %v", items)
	}
	var lunchTitle string
	var cands int
	sys(func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT i.title FROM inbox_item i JOIN splitwise_link l ON i.dedupe_key = 'sw-unmatched:' || l.id
			WHERE l.splitwise_expense_id = 15`).Scan(&lunchTitle); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT jsonb_array_length(i.payload->'candidates') FROM inbox_item i
			JOIN splitwise_link l ON i.dedupe_key = 'sw-unmatched:' || l.id WHERE l.splitwise_expense_id = 14`).Scan(&cands)
	})
	if lunchTitle != "₹1,500 Lunch on Splitwise has no matching payment" || cands != 2 {
		t.Fatalf("lunch title %q, movie candidates %d", lunchTitle, cands)
	}
	// The movie's own page offers the same payments; a matched item has none to offer.
	sys(func(tx pgx.Tx) error {
		var movie int64
		if err := tx.QueryRow(ctx, `SELECT e.id FROM journal_entry e JOIN splitwise_link l ON l.raw_event_id = e.raw_event_id
			WHERE l.splitwise_expense_id = 14`).Scan(&movie); err != nil {
			return err
		}
		link, got, err := splitwise.Unpaired(ctx, tx, hh, kairav, movie)
		if err != nil || link == 0 || len(got) != 2 || got[0].EntryID == 0 {
			t.Fatalf("movie unpaired: %d %+v %v", link, got, err)
		}
		if _, _, err := splitwise.Unpaired(ctx, tx, hh, kairav, dinnerEntry); !errors.Is(err, splitwise.ErrNotUnpaired) {
			t.Fatalf("dinner is matched: %v", err)
		}
		return nil
	})
	run(time.Date(2026, 11, 23, 10, 0, 0, 0, ist)) // no duplicate items
	if n := len(openItems()); n != 2 {
		t.Fatalf("inbox after re-run: %d", n)
	}

	// The member moves the dinner from Dining to Groceries (as capture.Place does): the reclass follows.
	sys(func(tx pgx.Tx) error {
		if _, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC),
			Narration: "Categorised", CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: food, Paise: -300000}, {AccountID: groceries, Paise: 300000}}}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE txn_proposal SET category_account_id = $1 WHERE entry_id = $2`, groceries, dinnerEntry); err != nil {
			return err
		}
		if err := splitwise.Recategorized(ctx, tx, hh, dinnerEntry); err != nil {
			return err
		}
		return splitwise.Recategorized(ctx, tx, hh, dinnerEntry) // idempotent
	})
	if f, g := bal(food), bal(groceries); f != 0 || g != 100000 {
		t.Fatalf("after recategorising: Dining %d, Groceries %d", f, g)
	}
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error { return splitwise.Recategorized(ctx, tx, hh, settleEntry+1000) }); err != nil {
		t.Fatalf("unmatched entry: %v", err)
	}

	// The dinner is edited on Splitwise (Kairav's share is now ₹1,500): the old reclass is reversed and
	// the same bank entry is matched again with the new split.
	fake.round = 1
	res = run(time.Date(2026, 11, 26, 12, 0, 0, 0, ist))
	if res.Linked != 1 {
		t.Fatalf("after the edit: %+v", res)
	}
	if g := bal(groceries); g != 150000 {
		t.Fatalf("Groceries after the edit should hold the new ₹1,500 share: %d", g)
	}
	if b := bal(swExp); b != 30000-40000-100000-40 {
		t.Fatalf("Expenses:Splitwise after the edit: %d", b)
	}
	var matches int
	sys(func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM splitwise_match WHERE bank_entry_id = $1`, dinnerEntry).Scan(&matches)
	})
	if matches != 1 {
		t.Fatalf("dinner matches: %d", matches)
	}
}
