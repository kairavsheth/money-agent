package attrib_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t                  *testing.T
	d                  *testdb.DB
	ctx                context.Context
	hh                 int64
	dad, kairav, priya int64
	seq                int
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, d: testdb.New(t), ctx: context.Background()}
	if err := e.d.Sys.QueryRow(e.ctx, `INSERT INTO household (name) VALUES ('Test') RETURNING id`).Scan(&e.hh); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		id         *int64
		name, role string
	}{{&e.dad, "Dad", "admin"}, {&e.kairav, "Kairav", "member"}, {&e.priya, "Priya", "member"}} {
		if err := e.d.Sys.QueryRow(e.ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1,$2,$3) RETURNING id`,
			e.hh, m.name, m.role).Scan(m.id); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.d.Sys.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

// reg registers a bank account (ledger account plus registry row) owned by owner.
func (e *env) reg(owner int64, last4, spendDefault string, family bool) (regID, accID int64) {
	e.t.Helper()
	var err error
	accID, err = ledger.EnsureAccount(e.ctx, e.d.Sys, e.hh, "Assets:Bank:Synthetic-Bank-"+last4, "asset", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	err = e.d.Sys.QueryRow(e.ctx, `INSERT INTO account_registry (household_id, account_id, kind, institution, last4,
		legal_owner_member_id, spend_default, is_family_account) VALUES ($1,$2,'bank','Synthetic Bank',$3,$4,$5,$6) RETURNING id`,
		e.hh, accID, last4, owner, spendDefault, family).Scan(&regID)
	if err != nil {
		e.t.Fatal(err)
	}
	return
}

func (e *env) access(reg, member int64, role string) {
	e.exec(`INSERT INTO account_access (registry_id, member_id, role) VALUES ($1,$2,$3)`, reg, member, role)
}

func (e *env) load(reg int64) attrib.Account {
	e.t.Helper()
	a, err := attrib.LoadAccount(e.ctx, e.d.Sys, reg)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) infer(a attrib.Account, s attrib.Signals) attrib.Facts {
	e.t.Helper()
	f, err := attrib.Infer(e.ctx, e.d.Sys, e.hh, a, s)
	if err != nil {
		e.t.Fatal(err)
	}
	return f
}

// debit posts a 100.00 debit on the account against Uncategorized and returns the entry id.
func (e *env) debit(accID int64) int64 {
	e.t.Helper()
	e.seq++
	unc, err := ledger.SystemAccount(e.ctx, e.d.Sys, e.hh, ledger.KeyUncategorizedExpense)
	if err != nil {
		e.t.Fatal(err)
	}
	var id int64
	err = db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC),
			Narration: "x", CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: accID, Paise: -10000}, {AccountID: unc, Paise: 10000}}})
		return
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// answered seeds a posted debit whose proposal carried the merchant and whose facts a person gave.
func (e *env) answered(reg, accID int64, merchant string, by int64, spentFor string, forMember *int64) {
	e.t.Helper()
	entry := e.debit(accID)
	var raw int64
	if err := e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, body_redacted, content_sha256)
		VALUES ($1,$2,'manual',$3,now(),'x','x') RETURNING id`, e.hh, e.kairav, fmt.Sprint("seed", e.seq)).Scan(&raw); err != nil {
		e.t.Fatal(err)
	}
	e.exec(`INSERT INTO txn_proposal (household_id, raw_event_id, dedupe_key, occurred_on, amount_paise, direction, merchant_key,
		confidence, status, entry_id, registry_id) VALUES ($1,$2,$3,'2026-11-02',10000,'debit',$4,1,'confirmed',$5,$6)`,
		e.hh, raw, fmt.Sprint("k", e.seq), merchant, entry, reg)
	f := attrib.Facts{SpentBy: &by, SpentFor: spentFor, SpentForMember: forMember,
		Inferred: map[string]string{"spent_by": attrib.Asked, "spent_for": attrib.Asked}}
	if err := attrib.Record(e.ctx, e.d.Sys, e.hh, entry, reg, f, &e.kairav, true); err != nil {
		e.t.Fatal(err)
	}
}

func wantBy(t *testing.T, f attrib.Facts, by int64, how string) {
	t.Helper()
	if f.SpentBy == nil || *f.SpentBy != by || f.Inferred["spent_by"] != how {
		t.Fatalf("spent_by = %v (%s), want %d (%s)", f.SpentBy, f.Inferred["spent_by"], by, how)
	}
}

func TestLoadAccount(t *testing.T) {
	e := setup(t)
	reg, _ := e.reg(e.kairav, "2210", "owner", false)
	e.access(reg, e.priya, "user")
	e.access(reg, e.dad, "viewer")
	a := e.load(reg)
	if len(a.Users) != 2 || a.Users[0] != e.kairav || a.Users[1] != e.priya {
		t.Fatalf("users %v (viewer must not count)", a.Users)
	}
	if len(a.Managers) != 1 || a.Managers[0] != e.kairav {
		t.Fatalf("managers default to the owner: %v", a.Managers)
	}
	e.access(reg, e.priya, "manager")
	if a = e.load(reg); len(a.Managers) != 1 || a.Managers[0] != e.priya {
		t.Fatalf("named manager replaces the owner default: %v", a.Managers)
	}
}

func TestInferSoleUser(t *testing.T) {
	e := setup(t)
	reg, _ := e.reg(e.kairav, "2210", "owner", false)
	f := e.infer(e.load(reg), attrib.Signals{Channel: "sms"})
	wantBy(t, f, e.kairav, attrib.SoleUser)
	if f.SpentFor != "member" || f.SpentForMember == nil || *f.SpentForMember != e.kairav || f.Inferred["spent_for"] != attrib.Default {
		t.Fatalf("spent_for: %+v", f)
	}
	if f.ForFirm() {
		t.Fatal("a default is not firm")
	}
}

func TestInferNotificationAndSMS(t *testing.T) {
	e := setup(t)
	reg, _ := e.reg(e.kairav, "2210", "owner", false)
	e.access(reg, e.priya, "user")
	a := e.load(reg)

	wantBy(t, e.infer(a, attrib.Signals{PhoneMember: e.priya, Channel: "notification"}), e.priya, attrib.Notification)
	// A notification on a phone of someone who doesn't use the account says nothing.
	if f := e.infer(a, attrib.Signals{PhoneMember: e.dad, Channel: "notification"}); f.SpentBy != nil || f.SpentFor != "" {
		t.Fatalf("outsider notification: %+v", f)
	}
	// A bank SMS goes to the registered number's phone (the manager's): not decisive with two users.
	f := e.infer(a, attrib.Signals{PhoneMember: e.kairav, Channel: "sms"})
	if f.SpentBy != nil || f.SpentFor != "" || len(f.Inferred) != 0 {
		t.Fatalf("sms with two users: %+v", f)
	}
}

func TestInferPattern(t *testing.T) {
	e := setup(t)
	reg, acc := e.reg(e.kairav, "2210", "owner", false)
	e.access(reg, e.priya, "user")
	a := e.load(reg)
	sig := attrib.Signals{PhoneMember: e.kairav, Channel: "sms", MerchantKey: "vpa:swiggy@icici"}

	e.answered(reg, acc, "vpa:swiggy@icici", e.priya, "member", &e.priya)
	e.answered(reg, acc, "vpa:swiggy@icici", e.priya, "member", &e.priya)
	if f := e.infer(a, sig); f.SpentBy != nil {
		t.Fatalf("two answers are not a pattern: %+v", f)
	}
	e.answered(reg, acc, "vpa:swiggy@icici", e.priya, "member", &e.priya)
	wantBy(t, e.infer(a, sig), e.priya, attrib.Pattern)
	// Another merchant has no history.
	other := sig
	other.MerchantKey = "vpa:zomato@icici"
	if f := e.infer(a, other); f.SpentBy != nil {
		t.Fatalf("other merchant: %+v", f)
	}
	// 3 of 4 is 75%: below the 80% share.
	e.answered(reg, acc, "vpa:swiggy@icici", e.kairav, "member", &e.kairav)
	if f := e.infer(a, sig); f.SpentBy != nil {
		t.Fatalf("75%% is not a pattern: %+v", f)
	}
	// 4 of 5 is exactly 80%.
	e.answered(reg, acc, "vpa:swiggy@icici", e.priya, "member", &e.priya)
	wantBy(t, e.infer(a, sig), e.priya, attrib.Pattern)

	// A pattern is per account: the same merchant on another account has none.
	reg2, _ := e.reg(e.kairav, "3344", "owner", false)
	e.access(reg2, e.priya, "user")
	if f := e.infer(e.load(reg2), sig); f.SpentBy != nil {
		t.Fatalf("other account: %+v", f)
	}
}

func TestInferForVariants(t *testing.T) {
	e := setup(t)
	// A family default account (spend_default family) and one that backs the pool.
	famDflt, _ := e.reg(e.kairav, "1111", "family", false)
	pool, _ := e.reg(e.dad, "2222", "owner", true)
	for _, reg := range []int64{famDflt, pool} {
		f := e.infer(e.load(reg), attrib.Signals{Channel: "sms"})
		if f.SpentBy == nil || f.SpentFor != "family" || f.SpentForMember != nil || f.Inferred["spent_for"] != attrib.AccountDflt || !f.ForFirm() {
			t.Fatalf("family default: %+v", f)
		}
	}

	// Past answers for the spender and merchant beat the default.
	reg, acc := e.reg(e.kairav, "3333", "owner", false)
	e.access(reg, e.priya, "user")
	a := e.load(reg)
	for i := 0; i < 3; i++ {
		e.answered(reg, acc, "vpa:bigbasket@icici", e.priya, "family", nil)
	}
	by := e.priya
	f := attrib.Facts{SpentBy: &by, Inferred: map[string]string{}}
	if err := attrib.InferFor(e.ctx, e.d.Sys, e.hh, a, "vpa:bigbasket@icici", &f); err != nil {
		t.Fatal(err)
	}
	if f.SpentFor != "family" || f.Inferred["spent_for"] != attrib.Pattern || !f.ForFirm() {
		t.Fatalf("pattern: %+v", f)
	}
	// For someone else the pattern doesn't apply: default member (the spender).
	by = e.kairav
	f = attrib.Facts{SpentBy: &by, Inferred: map[string]string{}}
	if err := attrib.InferFor(e.ctx, e.d.Sys, e.hh, a, "vpa:bigbasket@icici", &f); err != nil {
		t.Fatal(err)
	}
	if f.SpentFor != "member" || *f.SpentForMember != e.kairav || f.Inferred["spent_for"] != attrib.Default {
		t.Fatalf("default: %+v", f)
	}
	// A member-valued pattern carries the member.
	for i := 0; i < 3; i++ {
		e.answered(reg, acc, "vpa:toy@icici", e.priya, "member", &e.kairav)
	}
	by = e.priya
	f = attrib.Facts{SpentBy: &by, Inferred: map[string]string{}}
	if err := attrib.InferFor(e.ctx, e.d.Sys, e.hh, a, "vpa:toy@icici", &f); err != nil {
		t.Fatal(err)
	}
	if f.SpentFor != "member" || f.SpentForMember == nil || *f.SpentForMember != e.kairav || f.Inferred["spent_for"] != attrib.Pattern {
		t.Fatalf("member pattern: %+v", f)
	}
}

func TestRecordKeepsAskedAndAnsweredAt(t *testing.T) {
	e := setup(t)
	reg, acc := e.reg(e.kairav, "2210", "owner", false)
	entry := e.debit(acc)
	type row struct {
		asked          *int64
		askedAt, ansAt *time.Time
		by             *int64
		spentFor       *string
	}
	read := func() (r row) {
		if err := e.d.Sys.QueryRow(e.ctx, `SELECT asked_member_id, asked_at, answered_at, spent_by_member_id, spent_for
			FROM txn_attribution WHERE entry_id = $1`, entry).Scan(&r.asked, &r.askedAt, &r.ansAt, &r.by, &r.spentFor); err != nil {
			t.Fatal(err)
		}
		return
	}
	rec := func(f attrib.Facts, asked *int64, answered bool) {
		if err := attrib.Record(e.ctx, e.d.Sys, e.hh, entry, reg, f, asked, answered); err != nil {
			t.Fatal(err)
		}
	}
	rec(attrib.Facts{}, &e.kairav, false)
	r := read()
	if r.asked == nil || *r.asked != e.kairav || r.askedAt == nil || r.ansAt != nil || r.by != nil || r.spentFor != nil {
		t.Fatalf("asked: %+v", r)
	}
	firstAsked := *r.askedAt

	by := e.priya
	rec(attrib.Facts{SpentBy: &by, SpentFor: "family", Inferred: map[string]string{"spent_by": attrib.Asked}}, nil, true)
	r = read()
	if r.asked == nil || *r.asked != e.kairav || !r.askedAt.Equal(firstAsked) || r.ansAt == nil ||
		r.by == nil || *r.by != e.priya || *r.spentFor != "family" {
		t.Fatalf("answered: %+v", r)
	}
	firstAns := *r.ansAt

	// A later write that isn't an answer, and a later asker, change neither timestamp.
	rec(attrib.Facts{SpentBy: &by, SpentFor: "family"}, &e.priya, false)
	r = read()
	if !r.askedAt.Equal(firstAsked) || !r.ansAt.Equal(firstAns) || *r.asked != e.priya {
		t.Fatalf("upsert: %+v", r)
	}
}

func TestBackfill(t *testing.T) {
	e := setup(t)
	reg, acc := e.reg(e.kairav, "2210", "owner", false)
	reg2, acc2 := e.reg(e.priya, "5566", "owner", false)

	plain := e.debit(acc)                          // statement-only debit: attributed
	linked := e.debit(acc)                         // a phone proposal explains it: skipped
	xferOut, xferIn := e.debit(acc2), e.debit(acc) // part of a household transfer: skipped
	_ = xferIn
	var raw int64
	if err := e.d.Sys.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, body_redacted, content_sha256)
		VALUES ($1,$2,'manual','r1',now(),'x','x') RETURNING id`, e.hh, e.kairav).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO txn_proposal (household_id, raw_event_id, dedupe_key, occurred_on, amount_paise, direction,
		confidence, status, entry_id, registry_id) VALUES ($1,$2,'k',  '2026-11-02',10000,'debit',1,'pending',$3,$4)`, e.hh, raw, linked, reg)
	e.exec(`INSERT INTO household_transfer (household_id, out_entry_id, in_entry_id, from_registry_id, to_registry_id, amount_paise, method)
		VALUES ($1,$2,$3,$4,$5,10000,'auto')`, e.hh, xferOut, xferIn, reg2, reg)

	n, err := attrib.Backfill(e.ctx, e.d.Sys, e.hh)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("backfilled %d, want 1", n)
	}
	var by *int64
	var inferred map[string]string
	if err := e.d.Sys.QueryRow(e.ctx, `SELECT spent_by_member_id, inferred FROM txn_attribution WHERE entry_id = $1`, plain).Scan(&by, &inferred); err != nil {
		t.Fatal(err)
	}
	if by == nil || *by != e.kairav || inferred["spent_by"] != attrib.SoleUser {
		t.Fatalf("plain: %v %v", by, inferred)
	}
	var rows int
	e.d.Sys.QueryRow(e.ctx, `SELECT count(*) FROM txn_attribution WHERE entry_id IN ($1,$2,$3)`, linked, xferOut, xferIn).Scan(&rows)
	if rows != 0 {
		t.Fatalf("%d skipped entries were attributed", rows)
	}
	// With two users the statement alone can't say who: the facts stay empty, and a rerun does nothing.
	e.access(reg, e.priya, "user")
	two := e.debit(acc)
	if n, err = attrib.Backfill(e.ctx, e.d.Sys, e.hh); err != nil || n != 1 {
		t.Fatalf("second run: %d %v", n, err)
	}
	if err := e.d.Sys.QueryRow(e.ctx, `SELECT spent_by_member_id FROM txn_attribution WHERE entry_id = $1`, two).Scan(&by); err != nil || by != nil {
		t.Fatalf("two users: %v %v", by, err)
	}
	if n, _ = attrib.Backfill(e.ctx, e.d.Sys, e.hh); n != 0 {
		t.Fatalf("third run: %d", n)
	}
}
