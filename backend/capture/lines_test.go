package capture_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/sources"
)

// A payment re-filed again and again keeps every move in the books, but its page shows only where
// the money sits now (the bank and the current category), the trail apart, and History one row.
func TestRefiledPaymentShowsCurrentLines(t *testing.T) {
	e := setup(t)
	pid := *e.one(e.kairav, e.debit("c1", 0, nil)).ProposalID
	for _, c := range []string{"Expenses:Food:Groceries", "Expenses:Food:Dining", "Expenses:Food:Groceries", "Expenses:Food:Delivery"} {
		if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "change", Category: c}); err != nil {
			t.Fatal(c, err)
		}
	}
	e.importCSV("s.csv", statementCSV("02/11/2026", "402912345678")) // the statement line links, posts nothing
	var entry int64
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT entry_id FROM txn_proposal WHERE id = $1`, pid).Scan(&entry)
	})
	var d *sources.Detail
	e.sys(func(tx pgx.Tx) (err error) { d, err = sources.ForEntry(e.ctx, tx, e.hh, entry); return })

	if len(d.Entries) != 1 || d.Entries[0].ID != entry {
		t.Fatalf("entries: %+v", d.Entries)
	}
	var lines []string
	for _, p := range d.Entries[0].Postings {
		lines = append(lines, fmt.Sprintf("%s %d", p.Account, p.AmountPaise))
	}
	if strings.Join(lines, "; ") != bankName+" -45000; Expenses:Food:Delivery 45000" {
		t.Fatalf("current lines: %q", lines)
	}
	var labels []string
	for _, c := range d.Changes {
		labels = append(labels, c.Label)
	}
	want := "Recorded|Category Food · Groceries → Food · Dining|Category Food · Dining → Food · Groceries|Category Food · Groceries → Food · Delivery"
	if strings.Join(labels, "|") != want {
		t.Fatalf("changes: %q", labels)
	}
	if b := e.balances(); b["Expenses:Food:Groceries"] != 0 || b["Expenses:Food:Dining"] != 0 || b["Expenses:Food:Delivery"] != 45000 {
		t.Fatalf("balances: %v", b)
	}
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) error {
		rows, err := home.Timeline(e.ctx, tx, e.base.AddDate(0, -1, 0), e.base.AddDate(0, 1, 0), "", 0)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].EntryID != entry || rows[0].Category == "" || rows[0].MySharePaise != 45000 {
			t.Fatalf("History: %+v", rows)
		}
		return nil
	}))
}
