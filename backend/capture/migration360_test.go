package capture_test

import (
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// Migration 360 on real-looking data: an answered misdated mail payment and its unanswered SMS.
// raw_event and journal_entry refuse updates, so the migration turns those guards off for its own
// statements (the first deploy failed on it).
func TestMigration360OnData(t *testing.T) {
	e := setup(t)
	e.one(e.kairav, e.debit("s1", 0, nil))
	m := e.mail("m1", e.base.Add(40*24*time.Hour))
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from, subject, sent_at, object_key, size_bytes, kind)
			SELECT raw_event_id, household_id, member_id, 'a','b','c','s', $2, 'k', 1, 'alert' FROM txn_proposal WHERE id = $1`, *m.ProposalID, e.base.Add(time.Minute))
		return err
	})
	_, err := e.apply(e.kairav, capture.Answer{ProposalID: *m.ProposalID, Action: "change", Category: "Expenses:Food:Groceries"})
	e.must(err)
	sql, _ := os.ReadFile("../../migrations/360_email_dates.sql")
	c, err := e.d.Sys.Acquire(e.ctx)
	e.must(err)
	defer c.Release()
	_, err = c.Exec(e.ctx, "DROP TABLE email_redate")
	e.must(err)
	_, err = c.Exec(e.ctx, string(sql))
	if err != nil {
		t.Fatal(err)
	}
	var on string
	var rows int
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT min(e.entry_date)::text, count(*) FROM journal_entry e JOIN txn_proposal p ON p.raw_event_id = e.raw_event_id WHERE p.id = $1`, *m.ProposalID).Scan(&on, &rows))
	var pon string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT occurred_on::text FROM txn_proposal WHERE id = $1`, *m.ProposalID).Scan(&pon))
	t.Logf("entry %s (%d rows), proposal %s", on, rows, pon)
	if on != "2026-11-02" || pon != "2026-11-02" {
		t.Fatal("not redated")
	}
	n, err := capture.DropEmailRepeats(e.ctx, e.d.Sys, e.hh, e.base)
	e.must(err)
	if b := e.balances(); n != 1 || b["Expenses:Food:Groceries"] != 45000 || b["Assets:Bank:Synthetic-Bank-2210"] != -45000 {
		t.Fatalf("dropped %d, balances %v", n, b)
	}
}
