package home_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// TestHistory: pages by cursor never skip or repeat a row, even past the lookback window and with
// more rows than a page; filters and day totals are worked out over every row; each row says what
// the member paid and what is theirs (split on Splitwise, expected, someone else paid, paid for
// another member); keys stay the same when Splitwise matches the payment.
func TestHistory(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sys := func(f func(tx pgx.Tx) error) { t.Helper(); must(db.InTx(ctx, d.Sys, f)) }

	var hh, kairav, dad int64
	sys(func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Dad', 'member') RETURNING id`, hh).Scan(&dad)
	})
	last4 := "2210"
	last4b, last4c := "9253", "8605"
	var bank, bank2, card household.Account
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) (err error) {
		if bank, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4}); err != nil {
			return err
		}
		if bank2, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4b}); err != nil {
			return err
		}
		card, err = household.CreateAccount(ctx, tx, hh, kairav, household.Account{Kind: "card", Institution: "Synthetic Bank", Last4: &last4c})
		return
	}))
	var bankAcc, food, swUncat, swRohan int64
	n := 0
	rawEvent := func(tx pgx.Tx, source string) (id int64) {
		n++
		must(tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
			VALUES ($1, $2, $3, $4, now(), 'VM-SYNBNK', 'redacted', 'x') RETURNING id`, hh, kairav, source, fmt.Sprintf("r-%d", n)).Scan(&id))
		return id
	}
	pay := func(tx pgx.Tx, day time.Time, narr string, paise int64) (entry, ev int64) {
		ev = rawEvent(tx, "sms")
		entry, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: narr, RawEventID: &ev, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: bankAcc, Paise: -paise}, {AccountID: food, Paise: paise}}})
		must(err)
		return entry, ev
	}
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var swiggy, zomato, blinkit, gift, link, cake, selfOut, selfIn, cardPay int64
	day := today.AddDate(0, 0, -2)
	sys(func(tx pgx.Tx) (err error) {
		must(tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank.ID).Scan(&bankAcc))
		if food, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Food:Delivery", "expense", nil); err != nil {
			return err
		}
		if swUncat, err = ledger.EnsureAccount(ctx, tx, hh, "Expenses:Splitwise:Uncategorized", "expense", nil); err != nil {
			return err
		}
		if swRohan, err = ledger.EnsureAccount(ctx, tx, hh, "Assets:Splitwise:Kairav:Rohan-Mehta-7", "asset", &kairav); err != nil {
			return err
		}
		// 150 payments over seven months, three a day on some days.
		for i := 0; i < 150; i++ {
			pay(tx, start.AddDate(0, 0, i*7/5), fmt.Sprintf("UPI/CAFE %d/402912345678", i), 10000+int64(i))
		}
		// Split on Splitwise: ₹2,199 paid, three others owe ₹549.75, ₹549.75, ₹549.74.
		var ev int64
		swiggy, ev = pay(tx, day, "CAS*SWIGGY 40211", 219900)
		swEv := rawEvent(tx, "splitwise")
		if _, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: "Splitwise: Dinner", RawEventID: &swEv, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: swRohan, Paise: 164924}, {AccountID: swUncat, Paise: -164924}}}); err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `INSERT INTO splitwise_link (household_id, member_id, raw_event_id, splitwise_expense_id, total_paise, my_share_paise,
			remote_updated_at, paid_share_paise, description, people) VALUES ($1, $2, $3, 41, 219900, 54976, now(), 219900, 'Dinner',
			'[{"id":1,"name":"Kairav","paid_paise":219900,"owed_paise":54976}]') RETURNING id`, hh, kairav, swEv).Scan(&link); err != nil {
			return err
		}
		_ = ev
		return nil
	})
	// Before the match the Splitwise item is its own row; afterwards it folds into the payment, whose key stays.
	if before := keyOf(t, d, hh, kairav, today, swiggy); before != fmt.Sprintf("e%d", swiggy) {
		t.Errorf("key before the match: %s", before)
	}
	sys(func(tx pgx.Tx) (err error) {
		if _, err = tx.Exec(ctx, `INSERT INTO splitwise_match (link_id, household_id, bank_entry_id, score, method) VALUES ($1, $2, $3, 0.95, 'auto')`,
			link, hh, swiggy); err != nil {
			return err
		}
		// Split told, not on Splitwise yet: ₹1,340 with one other person.
		var zev int64
		zomato, zev = pay(tx, day, "ZOMATO LIMITED", 134000)
		var prop int64
		if err = tx.QueryRow(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise,
			direction, counterparty, confidence, status, entry_id, registry_id, split_with)
			VALUES ($1, $2, $3, 'z-1', $4, 134000, 'debit', 'Zomato', 0.9, 'confirmed', $5, $6, '{Rohan}') RETURNING id`,
			hh, kairav, zev, day, zomato, bank.ID).Scan(&prop); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO splitwise_expect (household_id, member_id, proposal_id, entry_id, amount_paise, paid_on, people)
			VALUES ($1, $2, $3, $4, 134000, $5, '{Rohan}')`, hh, kairav, prop, zomato, day); err != nil {
			return err
		}
		// Someone else paid ₹250 on Splitwise; Kairav's share ₹62.50.
		bEv := rawEvent(tx, "splitwise")
		if blinkit, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day.AddDate(0, 0, 1), Narration: "Splitwise: Blinkit", RawEventID: &bEv,
			CreatedBy: "system", Postings: []ledger.Posting{{AccountID: swUncat, Paise: 6250}, {AccountID: swRohan, Paise: -6250}}}); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO splitwise_link (household_id, member_id, raw_event_id, splitwise_expense_id, total_paise, my_share_paise,
			remote_updated_at, paid_share_paise, description, people) VALUES ($1, $2, $3, 42, 25000, 6250, now(), 0, 'Blinkit',
			'[{"id":7,"name":"Rohan Mehta","paid_paise":25000,"owed_paise":6250},{"id":1,"name":"Kairav","paid_paise":0,"owed_paise":6250}]')`,
			hh, kairav, bEv); err != nil {
			return err
		}
		// Kairav paid ₹735 on Splitwise, his share ₹73.50; no bank payment matched it yet.
		cEv := rawEvent(tx, "splitwise")
		if cake, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day.AddDate(0, 0, 1), Narration: "Splitwise: Cake", RawEventID: &cEv,
			CreatedBy: "system", Postings: []ledger.Posting{{AccountID: swRohan, Paise: 66150}, {AccountID: swUncat, Paise: -66150}}}); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO splitwise_link (household_id, member_id, raw_event_id, splitwise_expense_id, total_paise, my_share_paise,
			remote_updated_at, paid_share_paise, description, people) VALUES ($1, $2, $3, 43, 73500, 7350, now(), 73500, 'Cake',
			'[{"id":7,"name":"Rohan Mehta","paid_paise":0,"owed_paise":66150},{"id":1,"name":"Kairav","paid_paise":73500,"owed_paise":7350}]')`,
			hh, kairav, cEv); err != nil {
			return err
		}
		// ₹2,000 from one of Kairav's banks to the other: two SMS, paired as one transfer.
		var bank2Acc, cardAcc int64
		must(tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, bank2.ID).Scan(&bank2Acc))
		must(tx.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, card.ID).Scan(&cardAcc))
		clearing, err := ledger.SystemAccount(ctx, tx, hh, ledger.KeyTransfers)
		must(err)
		oEv, iEv, cpEv := rawEvent(tx, "sms"), rawEvent(tx, "sms"), rawEvent(tx, "sms")
		selfOut, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: "UPI/irav@pingpay", RawEventID: &oEv, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: bankAcc, Paise: -200000}, {AccountID: clearing, Paise: 200000}}})
		must(err)
		selfIn, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day.AddDate(0, 0, 1), Narration: "Funds Transfer", RawEventID: &iEv, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: bank2Acc, Paise: 200000}, {AccountID: clearing, Paise: -200000}}})
		must(err)
		if _, err = tx.Exec(ctx, `INSERT INTO household_transfer (household_id, out_entry_id, in_entry_id, from_registry_id, to_registry_id, amount_paise, method)
			VALUES ($1, $2, $3, $4, $5, 200000, 'auto')`, hh, selfOut, selfIn, bank.ID, bank2.ID); err != nil {
			return err
		}
		// A card bill payment whose bank side hasn't arrived: a transfer, never income.
		cardPay, err = ledger.Post(ctx, tx, ledger.Entry{HouseholdID: hh, Date: day, Narration: "Credit Card Bill Payment", RawEventID: &cpEv, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: cardAcc, Paise: 88900}, {AccountID: clearing, Paise: -88900}}})
		must(err)
		// Paid for Dad.
		var gev int64
		gift, gev = pay(tx, day.AddDate(0, 0, 1), "Apollo Pharmacy", 50000)
		_ = gev
		_, err = tx.Exec(ctx, `INSERT INTO txn_attribution (entry_id, household_id, paid_from_registry_id, spent_by_member_id, spent_for, spent_for_member_id)
			VALUES ($1, $2, $3, $4, 'member', $5)`, gift, hh, bank.ID, kairav, dad)
		return err
	})

	var all []home.Row
	var days map[string]int64
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		cursor := ""
		days = map[string]int64{}
		for pages := 0; pages < 20; pages++ {
			q := home.Query{BeforeDate: today.AddDate(0, 0, 1), Limit: 40}
			if cursor != "" {
				q.BeforeDate, q.BeforeID, _ = home.ParseCursor(cursor)
			}
			p, err := home.History(ctx, tx, q)
			if err != nil {
				return err
			}
			all = append(all, p.Rows...)
			for k, v := range p.Days {
				days[k] = v
			}
			if p.Next == "" {
				return nil
			}
			cursor = p.Next
		}
		t.Fatal("paging never ended")
		return nil
	}))
	seen := map[string]bool{}
	byEntry := map[int64]home.Row{}
	for _, r := range all {
		if seen[r.Key] {
			t.Errorf("row twice: %+v", r)
		}
		seen[r.Key] = true
		byEntry[r.EntryID] = r
	}
	if len(all) != 157 {
		t.Fatalf("rows: %d, want 157", len(all))
	}
	if _, twice := byEntry[selfIn]; twice {
		t.Errorf("the transfer's second side is its own row")
	}
	if x := byEntry[selfOut]; x.Kind != "transfer" || x.AmountPaise != 200000 || x.Account != "Synthetic-Bank-2210 → Synthetic-Bank-9253" {
		t.Errorf("self-transfer: %+v", x)
	}
	if x := byEntry[cardPay]; x.Kind != "transfer" || x.Relation != "card_bill" || x.AmountPaise != 88900 {
		t.Errorf("card bill: %+v", x)
	}
	s := byEntry[swiggy]
	if s.Name != "Swiggy" || s.PaidByMePaise != 219900 || s.MySharePaise != 54976 || s.OthersSharePaise != 164924 || s.ShareStatus != "final" ||
		s.Key != fmt.Sprintf("e%d", swiggy) {
		t.Errorf("swiggy: %+v", s)
	}
	z := byEntry[zomato]
	if z.Name != "Zomato" || z.PaidByMePaise != 134000 || z.MySharePaise != 67000 || z.OthersSharePaise != 67000 || z.ShareStatus != "expected" {
		t.Errorf("zomato: %+v", z)
	}
	b := byEntry[blinkit]
	if b.Name != "Blinkit" || b.PaidByMePaise != 0 || b.MySharePaise != 6250 || b.Payer == nil || b.Payer.Name != "Rohan" || b.Payer.PaidPaise != 25000 {
		t.Errorf("blinkit: %+v %+v", b, b.Payer)
	}
	c := byEntry[cake]
	if c.Relation != "unpaired" || c.PaidByMePaise != 73500 || c.MySharePaise != 7350 || c.OthersSharePaise != 66150 || c.Payer != nil ||
		c.AmountPaise != -73500 || c.ShareStatus != "final" {
		t.Errorf("cake paid on Splitwise: %+v", c)
	}
	g := byEntry[gift]
	if g.Relation != "for_member" || g.Person != "Dad" || g.MySharePaise != 0 || g.PaidByMePaise != 50000 {
		t.Errorf("paid for dad: %+v", g)
	}
	if days[day.Format("2006-01-02")] != 54976+67000 || days[today.AddDate(0, 0, -1).Format("2006-01-02")] != 6250+7350 {
		t.Errorf("day totals: %v", days)
	}

	// The split filter runs on the server.
	must(db.AsMember(ctx, d.App, hh, kairav, func(tx pgx.Tx) error {
		p, err := home.History(ctx, tx, home.Query{BeforeDate: today.AddDate(0, 0, 1), Kind: "split"})
		if err == nil && len(p.Rows) != 4 {
			t.Errorf("split rows: %+v", p.Rows)
		}
		// Search finds the clean name too.
		p, err = home.History(ctx, tx, home.Query{BeforeDate: today.AddDate(0, 0, 1), Words: "zomato limited"})
		if err == nil && (len(p.Rows) != 1 || p.Rows[0].EntryID != zomato) {
			t.Errorf("search: %+v", p.Rows)
		}
		return err
	}))
}

func keyOf(t *testing.T, d *testdb.DB, hh, member int64, today time.Time, entry int64) string {
	t.Helper()
	var key string
	if err := db.AsMember(context.Background(), d.App, hh, member, func(tx pgx.Tx) error {
		rows, err := home.Entries(context.Background(), tx, []int64{entry})
		if err == nil && len(rows) == 1 {
			key = rows[0].Key
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return key
}
