package ledger_test

import (
	"context"
	"testing"

	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestEnsureStarterCategories(t *testing.T) {
	ctx := context.Background()
	d := testdb.New(t)
	var hh int64
	if err := d.Sys.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Test') RETURNING id`).Scan(&hh); err != nil {
		t.Fatal(err)
	}
	categories := func() (n int) {
		if err := d.Sys.QueryRow(ctx, `SELECT count(*) FROM account WHERE household_id = $1 AND (kind IN ('expense','income')
			OR name LIKE 'Assets:Investing:%') AND system_key IS NULL`, hh).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := len(ledger.StarterCategories) + len(ledger.StandardAdditions)

	if err := ledger.EnsureStarterCategories(ctx, d.Sys, hh); err != nil {
		t.Fatal(err)
	}
	if n := categories(); n != want {
		t.Fatalf("created %d, want %d", n, want)
	}
	// Again: no duplicates (names are unique per household, so a second pass must not even try).
	if err := ledger.EnsureStarterCategories(ctx, d.Sys, hh); err != nil {
		t.Fatal(err)
	}
	if n := categories(); n != want {
		t.Fatalf("after second call %d, want %d", n, want)
	}
	var starter int
	d.Sys.QueryRow(ctx, `SELECT count(*) FROM account WHERE household_id = $1 AND name = 'Expenses:Food:Dining'`, hh).Scan(&starter)
	if starter != 1 {
		t.Fatalf("Expenses:Food:Dining x%d", starter)
	}

	// A household that already has a category of its own gets no starters, only the standard
	// additions (Investments, Pocket money, ...).
	var other int64
	if err := d.Sys.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Other') RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.EnsureAccount(ctx, d.Sys, other, "Expenses:Pets", "expense", nil); err != nil {
		t.Fatal(err)
	}
	if err := ledger.EnsureStarterCategories(ctx, d.Sys, other); err != nil {
		t.Fatal(err)
	}
	var n int
	d.Sys.QueryRow(ctx, `SELECT count(*) FROM account WHERE household_id = $1 AND (kind IN ('expense','income') OR name LIKE 'Assets:Investing:%')`, other).Scan(&n)
	if n != 1+len(ledger.StandardAdditions) {
		t.Fatalf("household with a category got %d expense/income accounts", n)
	}
	// The first household is untouched by the second one's categories.
	if n := categories(); n != want {
		t.Fatalf("first household now has %d", n)
	}

	// System accounts (Uncategorized) are not categories: a household with only those still gets the starters.
	var third int64
	if err := d.Sys.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Third') RETURNING id`).Scan(&third); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.SystemAccount(ctx, d.Sys, third, ledger.KeyUncategorizedExpense); err != nil {
		t.Fatal(err)
	}
	if err := ledger.EnsureStarterCategories(ctx, d.Sys, third); err != nil {
		t.Fatal(err)
	}
	d.Sys.QueryRow(ctx, `SELECT count(*) FROM account WHERE household_id = $1 AND (kind IN ('expense','income') OR name LIKE 'Assets:Investing:%') AND system_key IS NULL`, third).Scan(&n)
	if n != want {
		t.Fatalf("third household got %d, want %d", n, want)
	}
}
