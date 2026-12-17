package capture_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
)

func (e *env) reconcile() capture.StatementResult {
	e.t.Helper()
	var res capture.StatementResult
	e.sys(func(tx pgx.Tx) (err error) {
		res, err = capture.ReconcileStatements(e.ctx, tx, e.hh, e.base.Add(48*time.Hour))
		return
	})
	return res
}

// Another member's alert of a payment on the account (a joint account's SMS reaches every holder):
// the statement's import can't touch it, so the reconcile links it.
func TestReconcileOtherMembersCapture(t *testing.T) {
	e := setup(t)
	r := e.one(e.priya, e.debit("p1", 0, nil))
	if r.Status != "new" {
		t.Fatalf("capture: %+v", r)
	}
	e.importCSV("one.csv", statementCSV("02/11/2026", "402912345678"))
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND entry_id IS NULL`, *r.ProposalID); n != 1 {
		t.Fatal("import linked another member's capture (expected row-level security to stop it)")
	}
	if res := e.reconcile(); res.Linked != 1 || res.Merged != 0 || res.Repeats != 0 {
		t.Fatalf("reconcile: %+v", res)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND entry_id IS NOT NULL`, *r.ProposalID); n != 1 {
		t.Fatal("not linked")
	}
	// Answering it now categorises the statement's entry instead of booking the payment again.
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food:Groceries"}); err != nil {
		t.Fatal(err)
	}
	b := e.balances()
	if b[bankName] != 4955000 || b["Expenses:Food:Groceries"] != 45000 || b["Expenses:Uncategorized"] != 0 {
		t.Fatalf("balances: %v", b)
	}
	if res := e.reconcile(); res != (capture.StatementResult{}) {
		t.Fatalf("second run: %+v", res)
	}

}

// The alert was booked after the statement posted the line (the funds job filed it, or the member
// answered before the reconcile ran): the line is the repeat.
func TestReconcilePostedCapture(t *testing.T) {
	e := setup(t)
	r := e.one(e.priya, e.debit("p1", 0, nil))
	e.importCSV("one.csv", statementCSV("02/11/2026", "402912345678"))
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: "Expenses:Food:Groceries"}); err != nil {
		t.Fatal(err)
	}
	if b := e.balances(); b[bankName] != 4910000 {
		t.Fatalf("expected the double booking before the reconcile: %v", b)
	}
	if res := e.reconcile(); res.Merged != 1 {
		t.Fatalf("reconcile: %+v", res)
	}
	b := e.balances()
	if b[bankName] != 4955000 || b["Expenses:Food:Groceries"] != 45000 || b["Expenses:Uncategorized"] != 0 {
		t.Fatalf("balances: %v", b)
	}
	if n := e.count(`SELECT count(*) FROM raw_event_entry k JOIN txn_proposal p ON p.entry_id = k.entry_id
		WHERE p.id = $1 AND k.kind = 'statement_line'`, *r.ProposalID); n != 1 {
		t.Fatal("statement line not recorded on the capture's entry")
	}
	if res := e.reconcile(); res != (capture.StatementResult{}) {
		t.Fatalf("second run: %+v", res)
	}
	// The statement is taken back and read again: the line posts again on its raw event, and is
	// the capture's repeat again.
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `WITH line AS (SELECT l.id, l.raw_event_id, l.entry_date, l.narration FROM journal_entry l
			JOIN raw_event_entry k ON k.raw_event_id = l.raw_event_id AND k.kind = 'statement_line'
			WHERE l.household_id = $1 AND l.reverses_id IS NULL AND l.id <> k.entry_id),
		e AS (INSERT INTO journal_entry (household_id, entry_date, narration, raw_event_id, created_by)
			SELECT $1, entry_date, narration, raw_event_id, 'system' FROM line RETURNING id)
		INSERT INTO posting (entry_id, account_id, amount_paise)
			SELECT e.id, p.account_id, p.amount_paise FROM e, line JOIN posting p ON p.entry_id = line.id`, e.hh)
		return err
	})
	if b := e.balances(); b[bankName] != 4910000 {
		t.Fatalf("expected the line back: %v", b)
	}
	if res := e.reconcile(); res.Merged != 1 {
		t.Fatalf("re-read line: %+v", res)
	}
	if b := e.balances(); b[bankName] != 4955000 || b["Expenses:Uncategorized"] != 0 {
		t.Fatalf("balances after the re-read: %v", b)
	}

	// Taken back again and read by another reader whose wording differs: the line comes back on a
	// new raw event, and the old one, still void, confirms nothing.
	e.sys(func(tx pgx.Tx) error {
		for _, q := range []string{
			`CREATE TEMP TABLE old_line ON COMMIT DROP AS SELECT l.id, l.raw_event_id, l.entry_date, l.narration FROM journal_entry l
			JOIN raw_event_entry k ON k.raw_event_id = l.raw_event_id AND k.kind = 'statement_line'
			WHERE l.household_id = $1 AND l.reverses_id IS NULL AND l.id <> k.entry_id ORDER BY l.id LIMIT 1`,
			`INSERT INTO statement_void (raw_event_id, household_id, why) SELECT raw_event_id, $1, 'test' FROM old_line`,
			`CREATE TEMP TABLE new_raw ON COMMIT DROP AS SELECT r.* FROM raw_event r JOIN old_line o ON o.raw_event_id = r.id`,
			`UPDATE new_raw SET id = nextval('raw_event_id_seq'), source_ref = source_ref || ':docling'`,
			`INSERT INTO raw_event SELECT * FROM new_raw`,
			`WITH e AS (INSERT INTO journal_entry (household_id, entry_date, narration, raw_event_id, created_by)
			SELECT $1, o.entry_date, o.narration, n.id, 'system' FROM old_line o, new_raw n RETURNING id)
		INSERT INTO posting (entry_id, account_id, amount_paise)
			SELECT e.id, p.account_id, p.amount_paise FROM e, old_line o JOIN posting p ON p.entry_id = o.id`,
		} {
			if _, err := tx.Exec(e.ctx, strings.ReplaceAll(q, "$1", strconv.FormatInt(e.hh, 10))); err != nil {
				return err
			}
		}
		return nil
	})
	if b := e.balances(); b[bankName] != 4910000 {
		t.Fatalf("expected the new reading's line: %v", b)
	}
	if res := e.reconcile(); res.Merged != 1 {
		t.Fatalf("new reading's line: %+v", res)
	}
	if b := e.balances(); b[bankName] != 4955000 {
		t.Fatalf("balances after the other reading: %v", b)
	}
}

// Two alerts of one payment hours apart (HDFC's "debited" and its "PAYMENT ALERT"), one statement line.
func TestReconcileRepeatAlert(t *testing.T) {
	e := setup(t)
	a := e.one(e.kairav, e.debit("k1", 0, nil))
	b := e.one(e.priya, e.debit("p1", 5*time.Hour, func(p *capture.Parsed) { p.Reference = ""; p.Counterparty = "SHARMA TRADERS" }))
	if a.Status != "new" || b.Status != "new" {
		t.Fatalf("captures: %+v %+v", a, b)
	}
	e.importCSV("one.csv", statementCSV("02/11/2026", "402912345678"))
	if res := e.reconcile(); res.Repeats != 1 || res.Linked != 0 {
		t.Fatalf("reconcile: %+v", res)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND status = 'rejected' AND decided_by = 'duplicate'`, *b.ProposalID); n != 1 {
		t.Fatal("second alert not left out")
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND status = 'pending' AND entry_id IS NOT NULL`, *a.ProposalID); n != 1 {
		t.Fatal("first alert lost its line")
	}
	if bal := e.balances()[bankName]; bal != 4955000 {
		t.Fatalf("bank: %d", bal)
	}
}
