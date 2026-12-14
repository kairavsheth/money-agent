package medical_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/medical"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t        *testing.T
	d        *testdb.DB
	ctx      context.Context
	hh       int64
	dad, mom int64
	bankAcc  int64
	regID    int64
	n        int
}

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background()}
	e.must(db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		return tx.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Mom', 'member') RETURNING id`, e.hh).Scan(&e.mom)
	}))
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.dad, func(tx pgx.Tx) error {
		last4 := "2210"
		a, err := household.CreateAccount(e.ctx, tx, e.hh, e.dad, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &last4})
		if err != nil {
			return err
		}
		e.regID = a.ID
		return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(&e.bankAcc)
	}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func at(date string) time.Time {
	d, _ := time.Parse("2006-01-02", date)
	return time.Date(d.Year(), d.Month(), d.Day(), 9, 0, 0, 0, medical.IST)
}

func (e *env) sms(member int64, sender, text, date string) {
	e.n++
	_, err := e.d.Sys.Exec(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'sms', $3, $4, $5, $6, $3)`, e.hh, member, fmt.Sprintf("t:%d", e.n), at(date), sender, text)
	e.must(err)
}

// post books money on the bank account against an account by name (a category, or income).
func (e *env) post(date string, paise int64, other, narration string) int64 {
	e.t.Helper()
	var id int64
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		kind := "expense"
		if paise > 0 {
			kind = "income"
		}
		acc, err := ledger.EnsureAccount(e.ctx, tx, e.hh, other, kind, nil)
		if err != nil {
			return err
		}
		d, _ := time.Parse("2006-01-02", date)
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: d, Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: e.bankAcc, Paise: paise}, {AccountID: acc, Paise: -paise}}})
		return err
	}))
	return id
}

func (e *env) run(date string) medical.Result {
	e.t.Helper()
	// The one pass over raw_event hands claim messages to medical.File; then the daily part.
	var res medical.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		c, err := classify.Run(e.ctx, tx, e.hh, at(date))
		if err != nil {
			return err
		}
		if res, err = medical.Run(e.ctx, tx, e.hh, at(date)); err != nil {
			return err
		}
		res.Notices += c.Claims.Notices
		res.Claims += c.Claims.Claims
		res.Moved += c.Claims.Moved
		res.Owed += c.Claims.Owed
		return nil
	}))
	return res
}

func (e *env) claims() []medical.Claim {
	e.t.Helper()
	var list []medical.Claim
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { list, err = medical.Claims(e.ctx, tx, e.hh); return }))
	return list
}

func TestHospitalBillToClaimToReimbursement(t *testing.T) {
	e := setup(t)
	// Without health cover a hospital payment isn't asked about.
	bill := e.post("2026-11-10", -4850000, "Expenses:Health:Medical", "UPI/SUNRISE MULTISPECIALITY HOSPITAL/IPD")
	if r := e.run("2026-11-11"); r.Bills != 0 {
		t.Fatalf("asked without cover: %+v", r)
	}
	// A premium paid earlier is health cover; the next day's scan asks.
	e.post("2026-04-01", -2200000, "Expenses:Health:Insurance", "STAR HEALTH PREMIUM")
	r := e.run("2026-11-12")
	if r.Bills != 1 {
		t.Fatalf("run: %+v", r)
	}
	cs := e.claims()
	if len(cs) != 1 || cs[0].Status != medical.Asked || cs[0].EntryID == nil || *cs[0].EntryID != bill || *cs[0].BillPaise != 4850000 ||
		cs[0].Hospital != "Sunrise Multispeciality Hospital" || cs[0].MemberID == nil || *cs[0].MemberID != e.dad {
		t.Fatalf("asked claim %+v", cs)
	}
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := medical.AnswerBill(e.ctx, tx, e.hh, cs[0].ID, medical.AnswerClaim, at("2026-11-12"))
		return err
	}))
	// The insurer registers the claim (Mom's phone gets the SMS): it is the same bill, now filed and owed.
	e.sms(e.mom, "VM-STARHL", "Dear Customer, your reimbursement claim intimation is registered. Claim No: CLI/2026/481122 for patient Ramesh Shah at Sunrise Multispeciality Hospital. Claimed amount Rs.48,500.00 -Star Health", "2026-11-14")
	r = e.run("2026-11-14")
	cs = e.claims()
	if r.Notices != 1 || r.Claims != 0 || r.Owed != 1 || len(cs) != 1 || cs[0].ClaimRef != "CLI2026481122" || cs[0].Status != medical.Filed ||
		cs[0].Insurer != "Star Health" || cs[0].Patient != "Ramesh Shah" || cs[0].OwedPaise == nil || *cs[0].OwedPaise != 4850000 {
		t.Fatalf("filed: %+v %+v", r, cs)
	}
	// Approved for less: the money owed follows.
	e.sms(e.mom, "VM-STARHL", "Claim No: CLI/2026/481122 has been approved for Rs 41,200. Amount will be credited to your account. Star Health", "2026-11-20")
	e.run("2026-11-20")
	cs = e.claims()
	if cs[0].Status != medical.Approved || *cs[0].ApprovedPaise != 4120000 || *cs[0].OwedPaise != 4120000 {
		t.Fatalf("approved: %+v", cs[0])
	}
	// Re-running reads nothing twice.
	if r := e.run("2026-11-20"); r.Notices != 0 || r.Moved != 0 {
		t.Fatalf("rerun %+v", r)
	}
	// The bank credit closes the reimbursement; the claim is settled.
	e.post("2026-11-24", 4120000, "Income:Uncategorized", "NEFT CR STAR HEALTH AND ALLIED INSURANCE CO LTD CLAIM")
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { _, err := oblig.Run(e.ctx, tx, e.hh, at("2026-11-24")); return err }))
	e.run("2026-11-24")
	cs = e.claims()
	if cs[0].Status != medical.Settled || cs[0].SettledPaise == nil || *cs[0].SettledPaise != 4120000 || cs[0].OwedPaise != nil {
		t.Fatalf("settled: %+v", cs[0])
	}
}

func TestRejectedClaimCancelsReimbursement(t *testing.T) {
	e := setup(t)
	e.sms(e.dad, "VM-NIVABU", "Your reimbursement claim no. NB-77120 for Rs 12,000 has been registered. Niva Bupa Health", "2026-11-01")
	e.run("2026-11-01")
	cs := e.claims()
	if len(cs) != 1 || cs[0].OwedPaise == nil || *cs[0].OwedPaise != 1200000 {
		t.Fatalf("filed %+v", cs)
	}
	e.sms(e.dad, "VM-NIVABU", "Claim no. NB-77120 has been rejected as the treatment is excluded under the policy. Niva Bupa", "2026-11-09")
	e.run("2026-11-09")
	cs = e.claims()
	var status string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT status FROM obligation WHERE household_id = $1 AND kind = 'reimbursement'`, e.hh).Scan(&status))
	if cs[0].Status != medical.Rejected || cs[0].OwedPaise != nil || status != "cancelled" {
		t.Fatalf("rejected %+v, obligation %s", cs[0], status)
	}
}

func TestEmergencyListFoundAndEdited(t *testing.T) {
	e := setup(t)
	e.sms(e.dad, "VM-STARHL", "Claim No: CLI/2026/1188 registered for patient Asha Shah. Star Health", "2026-11-01")
	e.run("2026-11-01")
	var items []medical.Item
	list := func() {
		e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) { items, err = medical.Items(e.ctx, tx, e.hh); return }))
	}
	list()
	if len(items) != 2 || items[0].Kind != "account" || items[0].RefHint != "2210" || items[0].Holder != "Dad" || !items[0].Found ||
		items[1].Kind != "policy" || items[1].Institution != "Star Health" {
		t.Fatalf("found %+v", items)
	}
	// Mom notes the nominee and where the passbook is; it survives the next sync.
	nominee, where := "Mom", "Steel cupboard, top shelf"
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := medical.UpdateItem(e.ctx, tx, e.hh, e.mom, items[0].ID, medical.ItemInput{Nominee: &nominee, KeptWhere: &where})
		return err
	}))
	// A locker added by hand; a full number is cut to its last 4 digits.
	kind, title, ref := "locker", "Bank locker", "123456789"
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := medical.AddItem(e.ctx, tx, e.hh, e.mom, medical.ItemInput{Kind: &kind, Title: &title, RefHint: &ref})
		return err
	}))
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { _, err := medical.SyncEmergency(e.ctx, tx, e.hh); return err }))
	list()
	if len(items) != 3 || items[0].Nominee != "Mom" || items[0].NomineeStatus != "set" || items[0].KeptWhere != where || items[0].UpdatedBy != "Mom" ||
		items[1].Kind != "policy" || items[2].Kind != "locker" || items[2].RefHint != "6789" {
		t.Fatalf("edited %+v", items)
	}
	// Every member reads it under row-level security.
	var n int
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.mom, func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT count(*) FROM emergency_item`).Scan(&n)
	}))
	if n != 3 {
		t.Fatalf("mom sees %d", n)
	}
	// A found row removed stays hidden after the next sync.
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { return medical.RemoveItem(e.ctx, tx, e.hh, e.dad, items[1].ID) }))
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { _, err := medical.SyncEmergency(e.ctx, tx, e.hh); return err }))
	list()
	if len(items) != 2 {
		t.Fatalf("after remove %+v", items)
	}
}

// A hospital payment first posted as uncategorised and moved to Medical later (the member's
// answer posts a category move on the same raw event) is asked about like one filed there at once.
func TestHospitalBillFiledLater(t *testing.T) {
	e := setup(t)
	e.post("2026-04-01", -2200000, "Expenses:Health:Insurance", "STAR HEALTH PREMIUM")
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var raw int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, source, source_ref, received_at, body_redacted, content_sha256)
			VALUES ($1, 'csv', 'stmt:h1', now(), 'UPI/SUNRISE MULTISPECIALITY HOSPITAL/IPD', 'h1') RETURNING id`, e.hh).Scan(&raw); err != nil {
			return err
		}
		uncat, err := ledger.SystemAccount(e.ctx, tx, e.hh, ledger.KeyUncategorizedExpense)
		if err != nil {
			return err
		}
		med, err := ledger.EnsureAccount(e.ctx, tx, e.hh, "Expenses:Health:Medical", "expense", nil)
		if err != nil {
			return err
		}
		d, _ := time.Parse("2006-01-02", "2026-11-10")
		if _, err := ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: d, Narration: "UPI/SUNRISE MULTISPECIALITY HOSPITAL/IPD",
			RawEventID: &raw, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: e.bankAcc, Paise: -4850000}, {AccountID: uncat, Paise: 4850000}}}); err != nil {
			return err
		}
		_, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: d, Narration: "Categorised: hospital",
			RawEventID: &raw, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: uncat, Paise: -4850000}, {AccountID: med, Paise: 4850000}}})
		return err
	}))
	if r := e.run("2026-11-12"); r.Bills != 1 {
		t.Fatalf("re-filed hospital payment not asked: %+v", r)
	}
	if cs := e.claims(); len(cs) != 1 || *cs[0].BillPaise != 4850000 {
		t.Fatalf("claims %+v", cs)
	}
}
