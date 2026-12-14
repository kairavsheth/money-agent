package api_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/spending"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Ten ordinary weeks, then food doubles: the daily spending job posts one "Food spends are up" card
// (rent stays an obligation and never counts), GET /spending shows it with obligations apart, home
// draws the card with its figures, "It's expected" quiets it, and "It's an obligation" moves food
// across. A week later spends fall well under usual: Monday's kudos card.
func TestSpendingAnalytics(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC) // Monday, 11:30 IST
	// The server keeps the real clock (requests are signed with it); reads name the day with end=.
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, code)
	st, out := dad.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "1002"})
	if st != 201 {
		t.Fatalf("account: %d %v", st, out)
	}
	regID := int64(out["id"].(float64))
	var bank, food, groc, rent, shop int64
	today := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pay := func(tx pgx.Tx, day time.Time, acct, paise int64) {
		_, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: "UPI payment", CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: bank, Paise: -paise}, {AccountID: acct, Paise: paise}}})
		must(err)
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		must(tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, regID).Scan(&bank))
		for name, p := range map[string]*int64{"Expenses:Food:Delivery": &food, "Expenses:Food:Groceries": &groc, "Expenses:Home:Rent": &rent,
			"Expenses:Shopping:Clothes": &shop} {
			if *p, err = ledger.EnsureAccount(ctx, tx, hh, name, "expense", nil); err != nil {
				return err
			}
		}
		for w := 1; w <= 10; w++ {
			end := today.AddDate(0, 0, -7*w)
			pay(tx, end.AddDate(0, 0, -1), food, 100000)
			pay(tx, end.AddDate(0, 0, -3), food, 100000)
			pay(tx, end.AddDate(0, 0, -2), groc, 300000)
			pay(tx, end.AddDate(0, 0, -4), shop, 150000)
			if w%4 == 0 {
				pay(tx, end, rent, 3000000)
			}
		}
		// This week: food ₹6,000 over three payments, groceries and shopping usual, rent.
		pay(tx, today, food, 300000)
		pay(tx, today.AddDate(0, 0, -1), food, 200000)
		pay(tx, today.AddDate(0, 0, -2), food, 100000)
		pay(tx, today.AddDate(0, 0, -3), groc, 300000)
		pay(tx, today.AddDate(0, 0, -4), shop, 150000)
		pay(tx, today.AddDate(0, 0, -5), rent, 3000000)
		return nil
	}))

	res, err := spending.Run(ctx, d.Sys, d.App, hh, now)
	must(err)
	if res.Jumps < 1 {
		t.Fatalf("run: %+v", res)
	}
	var title string
	var n int
	must(d.Sys.QueryRow(ctx, `SELECT count(*), min(title) FROM inbox_item WHERE household_id = $1 AND kind = 'spend_jump' AND payload->>'group' = 'Expenses:Food'`, hh).Scan(&n, &title))
	if n != 1 || title != "Food spends are up this week" {
		t.Fatalf("cards: %d %q", n, title)
	}
	// Running again the same day adds nothing.
	res, err = spending.Run(ctx, d.Sys, d.App, hh, now)
	must(err)
	must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'spend_jump' AND payload->>'group' = 'Expenses:Food'`, hh).Scan(&n))
	if n != 1 {
		t.Fatalf("again: %d %+v", n, res)
	}

	st, out = dad.json("GET", "/spending?end=2026-12-14", nil)
	if st != 200 {
		t.Fatalf("spending: %d %v", st, out)
	}
	wk := out["week"].(map[string]any)
	if wk["spend_paise"].(float64) != 600000+300000+150000 || wk["obligation_paise"].(float64) != 3000000 || wk["learning"] != false {
		t.Fatalf("week: %v", wk)
	}
	var foodLine map[string]any
	for _, g := range wk["groups"].([]any) {
		if m := g.(map[string]any); m["name"] == "Food" {
			foodLine = m
		}
		if m := g.(map[string]any); m["name"] == "Home" {
			t.Fatalf("rent counted as a spend: %v", m)
		}
	}
	if foodLine == nil || foodLine["change"] != "up" || foodLine["usual_paise"].(float64) != 500000 {
		t.Fatalf("food: %v", foodLine)
	}
	if out["month"] == nil {
		t.Fatal("no month")
	}

	// Home draws the card with its figures and three taps.
	st, out = dad.json("GET", "/home", nil)
	if st != 200 {
		t.Fatalf("home: %d", st)
	}
	var card map[string]any
	for _, c := range out["cards"].([]any) {
		if m := c.(map[string]any); m["kind"] == "spend_jump" && m["title"] == "Food spends are up this week" {
			card = m
		}
	}
	if card == nil {
		t.Fatalf("no card on home: %v", out["cards"])
	}
	types := map[string]bool{}
	for _, b := range card["blocks"].([]any) {
		types[b.(map[string]any)["type"].(string)] = true
	}
	if !types["amounts"] || !types["rows"] || !types["sparkline"] || len(card["actions"].([]any)) != 3 {
		t.Fatalf("card: %v", card)
	}

	// "It's expected" answers the card and keeps food quiet.
	if st, out := dad.json("POST", "/spending/quiet", map[string]any{"group": "Expenses:Food"}); st != 200 {
		t.Fatalf("quiet: %d %v", st, out)
	}
	must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'spend_jump' AND status = 'open' AND payload->>'group' = 'Expenses:Food'`, hh).Scan(&n))
	if n != 0 {
		t.Fatalf("still open: %d", n)
	}
	// Food counted as an obligation leaves the spends.
	if st, out := dad.json("POST", "/spending/classes", map[string]any{"category": "Expenses:Food", "class": "obligation"}); st != 200 {
		t.Fatalf("class: %d %v", st, out)
	}
	if st, _ := dad.json("POST", "/spending/classes", map[string]any{"category": "Assets:Bank", "class": "obligation"}); st != 400 {
		t.Fatalf("bad class: %d", st)
	}
	st, out = dad.json("GET", "/spending?period=week&end=2026-12-14", nil)
	wk = out["week"].(map[string]any)
	if st != 200 || out["month"] != nil || wk["spend_paise"].(float64) != 150000 || wk["obligation_paise"].(float64) != 3900000 {
		t.Fatalf("after class: %d %v", st, wk)
	}
	if st, _ := dad.json("POST", "/spending/classes", map[string]any{"category": "Expenses:Food", "class": ""}); st != 200 {
		t.Fatal("back to default")
	}

	// The next week is quiet: ₹3,000 of food on its first day and ₹1,500 of shopping (₹4,500 against a
	// usual ₹6,500). Monday's run says well done.
	now = now.AddDate(0, 0, 7)
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		pay(tx, today.AddDate(0, 0, 3), shop, 150000)
		return nil
	}))
	res, err = spending.Run(ctx, d.Sys, d.App, hh, now)
	must(err)
	must(d.Sys.QueryRow(ctx, `SELECT count(*), min(title) FROM inbox_item WHERE household_id = $1 AND kind = 'spend_kudos' AND dedupe_key LIKE 'spend_kudos:%'`, hh).Scan(&n, &title))
	if n != 1 || title != "Well done: last week's spends were down 30%" {
		t.Fatalf("kudos: %d %q %+v", n, title, res)
	}
}
