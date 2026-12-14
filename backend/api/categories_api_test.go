package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// The family's categories (migration 320): Investments and Pocket money are in everyone's picker; a
// member adds a category and the other member sees it; the admin renames one (filed payments and
// the old name follow), hides one (out of every picker, payments keep it), and merges one into
// another (its payments move on their own day and History shows them once, under the new one).
// Money filed under Investments is not spending.
func TestFamilyCategories(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		memberCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	picker := func(p *phone) map[string][]string {
		t.Helper()
		st, out := p.json("GET", "/categories", nil)
		if st != 200 {
			t.Fatalf("categories: %d %v", st, out)
		}
		res := map[string][]string{}
		for k, v := range out {
			for _, x := range v.([]any) {
				res[k] = append(res[k], x.(string))
			}
		}
		return res
	}
	cats := picker(kairav)
	for _, want := range []string{"Expenses:Family:PocketMoney", "Expenses:Insurance:Life", "Expenses:Loans:EMI"} {
		if !slices.Contains(cats["expense"], want) {
			t.Fatalf("%s missing from %v", want, cats["expense"])
		}
	}
	if !slices.Contains(cats["invest"], "Assets:Investing:MutualFunds") || !slices.Contains(cats["income"], "Income:PocketMoney") {
		t.Fatalf("invest/income: %v", cats)
	}

	// The manager list: kinds, labels, classes and who may change things.
	list := func(p *phone) (map[string]map[string]any, bool) {
		t.Helper()
		st, out := p.json("GET", "/categories/manage", nil)
		if st != 200 {
			t.Fatalf("manage: %d %v", st, out)
		}
		m := map[string]map[string]any{}
		for _, x := range out["categories"].([]any) {
			c := x.(map[string]any)
			m[c["name"].(string)] = c
		}
		return m, out["can_manage"] == true
	}
	all, can := list(dad)
	if !can {
		t.Fatal("admin can't manage")
	}
	if c := all["Expenses:Family:PocketMoney"]; c["label"] != "Family · Pocket Money" || c["class"] != "obligation" {
		t.Fatalf("pocket money: %v", c)
	}
	if c := all["Assets:Investing:MutualFunds"]; c["kind"] != "invest" || c["label"] != "Investments · Mutual Funds" {
		t.Fatalf("mutual funds: %v", c)
	}
	if c := all["Expenses:Health:Medical"]; c["locked"] == nil {
		t.Fatalf("medical not locked: %v", c)
	}
	if _, can := list(kairav); can {
		t.Fatal("member can manage")
	}

	// Kairav adds "Pets" under Home with a class; Dad's picker has it.
	st, out := kairav.json("POST", "/categories", map[string]any{"kind": "spend", "parent": "Expenses:Home", "name": "pet care", "class": "spend"})
	if st != 200 {
		t.Fatalf("add: %d %v", st, out)
	}
	if !slices.Contains(picker(dad)["expense"], "Expenses:Home:PetCare") {
		t.Fatal("dad doesn't see Kairav's category")
	}
	if st, _ := kairav.json("POST", "/categories", map[string]any{"kind": "spend", "parent": "Expenses:Nope", "name": "X"}); st != 400 {
		t.Fatalf("bad parent: %d", st)
	}

	// Filed payments: two under Delivery (with a raw event each, as captured ones have) and one under
	// Dining without one.
	var bank, delivery, dining int64
	var p1 int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if bank, err = ledger.EnsureAccount(ctx, tx, hh, "Assets:Bank:Synthetic", "asset", &dadID); err != nil {
			return err
		}
		if delivery, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food:Delivery", "expense", nil); err != nil {
			return err
		}
		if dining, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food:Dining", "expense", nil); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_registry (household_id, account_id, kind, institution, last4, legal_owner_member_id, visibility)
			VALUES ($1, $2, 'bank', 'Synthetic', '1111', $3, 'household')`, hh, bank, dadID); err != nil {
			return err
		}
		for i, acct := range []int64{delivery, delivery, dining} {
			var raw *int64
			if acct == delivery {
				var r int64
				if err := tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, source, source_ref, received_at, body_redacted, content_sha256)
					VALUES ($1, 'sms', $2, now(), 'Rs debited', md5($2)) RETURNING id`, hh, fmt.Sprintf("cat-%d", i)).Scan(&r); err != nil {
					return err
				}
				raw = &r
			}
			e, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: time.Now().AddDate(0, 0, -i-1), Narration: "UPI Swiggy",
				RawEventID: raw, CreatedBy: "user", Postings: []ledger.Posting{{AccountID: bank, Paise: -10000 * int64(i+1)}, {AccountID: acct, Paise: 10000 * int64(i+1)}}})
			if err != nil {
				return err
			}
			if i == 0 {
				if err := tx.QueryRow(ctx, `INSERT INTO txn_proposal (household_id, member_id, registry_id, raw_event_id, dedupe_key, occurred_on,
					amount_paise, direction, counterparty, merchant_key, confidence, status, entry_id, category_account_id)
					SELECT $1, $2, r.id, $3, 'cat-1', current_date - 1, 10000, 'debit', 'Swiggy', 'swiggy', 0.9, 'confirmed', $4, $5
					FROM account_registry r WHERE r.account_id = $6 RETURNING id`, hh, dadID, *raw, e, delivery, bank).Scan(&p1); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO merchant_memory (household_id, merchant_key, account_id, confirmations) VALUES ($1, 'swiggy', $2, 3)`,
					hh, delivery); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Only the admin renames; the payments and the old name follow.
	if st, _ := kairav.json("POST", fmt.Sprintf("/categories/%d/rename", delivery), map[string]any{"parent": "Expenses:Food", "name": "Takeaway"}); st != 403 {
		t.Fatalf("member rename: %d", st)
	}
	if st, out := dad.json("POST", fmt.Sprintf("/categories/%d/rename", delivery), map[string]any{"parent": "Expenses:Food", "name": "Takeaway"}); st != 200 {
		t.Fatalf("rename: %d %v", st, out)
	}
	var name string
	d.Sys.QueryRow(ctx, `SELECT name FROM account WHERE id = $1`, delivery).Scan(&name)
	if name != "Expenses:Food:Takeaway" {
		t.Fatalf("renamed to %s", name)
	}
	id, err := ledger.EnsureAccount(ctx, d.Sys, hh, "Expenses:Food:Delivery", "expense", nil)
	if err != nil || id != delivery {
		t.Fatalf("old name went to %d (%v), want %d", id, err, delivery)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/categories/%d/rename", dining), map[string]any{"parent": "Expenses:Food", "name": "Takeaway"}); st != 400 {
		t.Fatalf("rename onto an existing name: %d", st)
	}
	var medical int64
	d.Sys.QueryRow(ctx, `SELECT id FROM account WHERE household_id = $1 AND name = 'Expenses:Health:Medical'`, hh).Scan(&medical)
	if st, _ := dad.json("POST", fmt.Sprintf("/categories/%d/rename", medical), map[string]any{"parent": "Expenses:Health", "name": "Doctor"}); st != 400 {
		t.Fatalf("rename locked: %d", st)
	}

	// Hide: out of every picker, payments keep it; show brings it back.
	var clothes int64
	d.Sys.QueryRow(ctx, `SELECT id FROM account WHERE household_id = $1 AND name = 'Expenses:Shopping:Clothes'`, hh).Scan(&clothes)
	if st, _ := dad.json("POST", fmt.Sprintf("/categories/%d/hide", clothes), nil); st != 200 {
		t.Fatal("hide")
	}
	if slices.Contains(picker(kairav)["expense"], "Expenses:Shopping:Clothes") {
		t.Fatal("hidden category still offered")
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/categories/%d/show", clothes), nil); st != 200 || !slices.Contains(picker(kairav)["expense"], "Expenses:Shopping:Clothes") {
		t.Fatal("show")
	}

	// Merge Takeaway into Dining: every payment's money moves, the proposal and merchant memory
	// follow, Takeaway is gone from the pickers and its names land on Dining.
	st, out = dad.json("POST", fmt.Sprintf("/categories/%d/merge", delivery), map[string]any{"into": dining})
	if st != 200 || out["payments_moved"].(float64) != 2 {
		t.Fatalf("merge: %d %v", st, out)
	}
	bal := func(acct int64) (n int64) {
		d.Sys.QueryRow(ctx, `SELECT COALESCE(sum(amount_paise), 0) FROM posting WHERE account_id = $1`, acct).Scan(&n)
		return
	}
	if bal(delivery) != 0 || bal(dining) != 10000+20000+30000 {
		t.Fatalf("balances after merge: %d %d", bal(delivery), bal(dining))
	}
	var cat, mem int64
	d.Sys.QueryRow(ctx, `SELECT category_account_id FROM txn_proposal WHERE id = $1`, p1).Scan(&cat)
	d.Sys.QueryRow(ctx, `SELECT account_id FROM merchant_memory WHERE household_id = $1 AND merchant_key = 'swiggy'`, hh).Scan(&mem)
	if cat != dining || mem != dining {
		t.Fatalf("proposal %d, memory %d, want %d", cat, mem, dining)
	}
	for _, old := range []string{"Expenses:Food:Delivery", "Expenses:Food:Takeaway"} {
		if id, err := ledger.EnsureAccount(ctx, d.Sys, hh, old, "expense", nil); err != nil || id != dining {
			t.Fatalf("%s went to %d (%v)", old, id, err)
		}
	}
	if slices.Contains(picker(kairav)["expense"], "Expenses:Food:Takeaway") {
		t.Fatal("merged category still offered")
	}
	// History: each payment once, under Dining; no row for the moves themselves.
	st, out = dad.json("GET", "/timeline", nil)
	if st != 200 {
		t.Fatalf("timeline: %d %v", st, out)
	}
	rows := out["items"].([]any)
	if len(rows) != 3 {
		t.Fatalf("history rows: %v", rows)
	}
	for _, r := range rows {
		if m := r.(map[string]any); m["category"] != "Food · Dining" || m["kind"] != "spend" {
			t.Fatalf("row after merge: %v", m)
		}
	}
	// The standard list is topped up once: a merged-away or renamed standard name never comes back.
	if _, err := d.Sys.Exec(ctx, `UPDATE household SET categories_version = 0 WHERE id = $1`, hh); err != nil {
		t.Fatal(err)
	}
	picker(kairav)
	var n int
	d.Sys.QueryRow(ctx, `SELECT count(*) FROM account WHERE household_id = $1 AND name = 'Expenses:Food:Delivery'`, hh).Scan(&n)
	if n != 0 {
		t.Fatal("renamed standard category came back")
	}

	// Money filed under Investments is a transfer, not spending.
	var mf int64
	d.Sys.QueryRow(ctx, `SELECT id FROM account WHERE household_id = $1 AND name = 'Assets:Investing:MutualFunds'`, hh).Scan(&mf)
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		_, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: time.Now(), Narration: "SIP Synthetic MF", CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: bank, Paise: -500000}, {AccountID: mf, Paise: 500000}}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, out = dad.json("GET", "/timeline", nil)
	top := out["items"].([]any)[0].(map[string]any)
	if top["kind"] != "transfer" || top["category"] != "Investments · Mutual Funds" {
		t.Fatalf("investment row: %v", top)
	}
}
