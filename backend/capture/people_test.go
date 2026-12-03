package capture_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// shareBank makes priya a user of the shared bank account (kairav owns it, so he is its manager).
func (e *env) shareBank() {
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'user')`, e.bank.ID, e.priya)
		return err
	})
}

func (e *env) list(member int64, status string) []capture.Proposal {
	e.t.Helper()
	var out []capture.Proposal
	e.sys(func(tx pgx.Tx) (err error) {
		out, err = capture.ListProposals(e.ctx, tx, e.caller(member), status, 50)
		return
	})
	return out
}

func (e *env) nudgeStatus(pid, member int64, kind string) (status string, n int) {
	e.sys(func(tx pgx.Tx) error {
		tx.QueryRow(e.ctx, `SELECT count(*) FROM nudge WHERE proposal_id = $1 AND member_id = $2 AND kind = $3`, pid, member, kind).Scan(&n)
		tx.QueryRow(e.ctx, `SELECT status FROM nudge WHERE proposal_id = $1 AND member_id = $2 AND kind = $3 ORDER BY id DESC LIMIT 1`,
			pid, member, kind).Scan(&status)
		return nil
	})
	return
}

func TestWhoMadeThisFlow(t *testing.T) {
	e := setup(t)
	e.shareBank()

	// A bank SMS lands on kairav's phone; two people use the account, so he (the manager) is asked.
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	if r.Status != "new" || r.NudgeKind != "who_made" || r.NudgeID == nil {
		t.Fatalf("result: %+v", r)
	}
	pid := *r.ProposalID
	if _, n := e.nudgeStatus(pid, e.kairav, "who_made"); n != 1 {
		t.Fatalf("who_made nudges for kairav: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND member_id = $2`, pid, e.priya); n != 0 {
		t.Fatalf("priya has %d nudges before being asked", n)
	}
	var members []any
	e.sys(func(tx pgx.Tx) error {
		var p map[string]any
		if err := tx.QueryRow(e.ctx, `SELECT payload FROM nudge WHERE id = $1`, *r.NudgeID).Scan(&p); err != nil {
			return err
		}
		members, _ = p["members"].([]any)
		return nil
	})
	if len(members) != 3 { // Dad, Kairav, Priya
		t.Fatalf("members list: %v", members)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE id = $1 AND spent_by_member_id IS NULL AND spent_for IS NULL`, pid); n != 1 {
		t.Fatal("facts should be empty until answered")
	}
	if got := e.list(e.kairav, "pending"); len(got) != 1 || got[0].NudgeKind == nil || *got[0].NudgeKind != "who_made" {
		t.Fatalf("kairav list: %+v", got)
	}
	if got := e.list(e.priya, "pending"); len(got) != 0 {
		t.Fatalf("priya sees it before being asked: %+v", got)
	}

	// Priya can't answer before she is asked, nor can an invalid person be named.
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: pid, Action: "change", Category: groceries}); !errors.Is(err, capture.ErrNotFound) {
		t.Fatalf("priya before asked: %v", err)
	}
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: pid, Action: "who", SpentBy: &e.priya}); !errors.Is(err, capture.ErrNotFound) {
		t.Fatalf("priya answering who: %v", err)
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "who"}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("who without a member: %v", err)
	}
	nobody := int64(999999)
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "who", SpentBy: &nobody}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("who with a stranger: %v", err)
	}

	// Kairav says priya made it.
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "who", SpentBy: &e.priya})
	if err != nil || res.Status != "attributed" {
		t.Fatalf("who: %+v %v", res, err)
	}
	if s, _ := e.nudgeStatus(pid, e.kairav, "who_made"); s != "answered" {
		t.Fatalf("who_made nudge is %q", s)
	}
	if s, n := e.nudgeStatus(pid, e.priya, "details"); n != 1 || s != "pending" {
		t.Fatalf("details nudge for priya: %d %q", n, s)
	}
	if e.status(pid) != "pending" {
		t.Fatalf("a who answer must not settle the proposal: %s", e.status(pid))
	}
	// Answering again does not open a second details nudge.
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: pid, Action: "who", SpentBy: &e.priya}); err != nil {
		t.Fatal(err)
	}
	if _, n := e.nudgeStatus(pid, e.priya, "details"); n != 1 {
		t.Fatalf("details nudges for priya: %d", n)
	}
	got := e.list(e.priya, "pending")
	if len(got) != 1 || got[0].ID != pid || got[0].NudgeKind == nil || *got[0].NudgeKind != "details" ||
		got[0].SpentBy == nil || *got[0].SpentBy != e.priya {
		t.Fatalf("priya list: %+v", got)
	}

	// Priya confirms the details: it was for the family.
	res, err = e.apply(e.priya, capture.Answer{ProposalID: pid, Action: "change", Category: groceries, SpentFor: "family"})
	if err != nil || res.Status != "confirmed" || res.EntryID == nil {
		t.Fatalf("details answer: %+v %v", res, err)
	}
	var by *int64
	var spentFor string
	var forMember, asked *int64
	var inferred map[string]string
	var askedAt, answeredAt *time.Time
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT spent_by_member_id, spent_for, spent_for_member_id, inferred, asked_member_id, asked_at, answered_at
			FROM txn_attribution WHERE entry_id = $1`, *res.EntryID).Scan(&by, &spentFor, &forMember, &inferred, &asked, &askedAt, &answeredAt)
	})
	if by == nil || *by != e.priya || spentFor != "family" || forMember != nil ||
		inferred["spent_by"] != "asked" || inferred["spent_for"] != "asked" {
		t.Fatalf("attribution: by=%v for=%s/%v inferred=%v", by, spentFor, forMember, inferred)
	}
	if asked == nil || *asked != e.kairav || askedAt == nil || answeredAt == nil {
		t.Fatalf("asked/answered: %v %v %v", asked, askedAt, answeredAt)
	}
	if s, _ := e.nudgeStatus(pid, e.priya, "details"); s != "answered" {
		t.Fatalf("details nudge is %q", s)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND status <> 'answered'`, pid); n != 0 {
		t.Fatalf("%d nudges still open", n)
	}
	if b := e.balances(); b[bankName] != -45000 || b[groceries] != 45000 {
		t.Fatalf("balances: %v", b)
	}
}

func TestSpentForMemberAnswer(t *testing.T) {
	e := setup(t)
	e.shareBank()
	r := e.one(e.kairav, e.debit("c1", 0, nil))
	// The manager answers the details himself (he made it, for priya): "member" without a name is the
	// answerer; a named member must be in the household.
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: groceries,
		SpentFor: "member", SpentForMember: new(int64)}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("bad member: %v", err)
	}
	if _, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: groceries, SpentFor: "everyone"}); !errors.Is(err, capture.ErrInvalid) {
		t.Fatalf("bad spent_for: %v", err)
	}
	res, err := e.apply(e.kairav, capture.Answer{ProposalID: *r.ProposalID, Action: "change", Category: groceries,
		SpentFor: "member", SpentForMember: &e.priya})
	if err != nil {
		t.Fatal(err)
	}
	var by, forMember int64
	var spentFor string
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT spent_by_member_id, spent_for, spent_for_member_id FROM txn_attribution WHERE entry_id = $1`, *res.EntryID).
			Scan(&by, &spentFor, &forMember)
	})
	// Kairav is a user of the account, so answering the details makes him the spender.
	if by != e.kairav || spentFor != "member" || forMember != e.priya {
		t.Fatalf("attribution: %d %s %d", by, spentFor, forMember)
	}
}

func TestNotificationOnUsersPhoneGoesStraightToThem(t *testing.T) {
	e := setup(t)
	e.shareBank()
	ev := e.debit("n1", 0, nil)
	ev.Source, ev.Sender = "notification", "com.synthetic.bank"
	r := e.one(e.priya, ev)
	if r.Status != "new" || r.NudgeKind != "details" {
		t.Fatalf("result: %+v", r)
	}
	pid := *r.ProposalID
	if _, n := e.nudgeStatus(pid, e.priya, "details"); n != 1 {
		t.Fatalf("details nudge for priya: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND kind = 'who_made'`, pid); n != 0 {
		t.Fatalf("who_made nudges: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM nudge WHERE proposal_id = $1 AND member_id = $2`, pid, e.kairav); n != 0 {
		t.Fatalf("kairav was nudged: %d", n)
	}
	var by *int64
	var how, forKind string
	e.sys(func(tx pgx.Tx) error {
		return tx.QueryRow(e.ctx, `SELECT spent_by_member_id, attribution->>'spent_by', spent_for FROM txn_proposal WHERE id = $1`, pid).
			Scan(&by, &how, &forKind)
	})
	if by == nil || *by != e.priya || how != "notification" || forKind != "member" {
		t.Fatalf("facts: %v %s %s", by, how, forKind)
	}
	// The same notification arrives with an SMS on kairav's phone a minute later: one payment.
	sms := e.debit("s1", time.Minute, func(p *capture.Parsed) { p.Reference = "" })
	if d := e.one(e.kairav, sms); d.Status != "duplicate" || *d.ProposalID != pid {
		t.Fatalf("sms of the same payment: %+v", d)
	}
}

func TestStricterDuplicateRule(t *testing.T) {
	noRef := func(p *capture.Parsed) { p.Reference = "" }

	t.Run("two SMS from one phone are two payments", func(t *testing.T) {
		e := setup(t)
		a := e.one(e.kairav, e.debit("a", 0, noRef))
		b := e.one(e.kairav, e.debit("b", 5*time.Minute, noRef))
		if a.Status != "new" || b.Status != "new" || *a.ProposalID == *b.ProposalID {
			t.Fatalf("%+v %+v", a, b)
		}
		if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 2 {
			t.Fatalf("proposals: %d", n)
		}
	})
	t.Run("sms then notification is one", func(t *testing.T) {
		e := setup(t)
		a := e.one(e.kairav, e.debit("a", 0, noRef))
		n := e.debit("b", 5*time.Minute, noRef)
		n.Source, n.Sender = "notification", "com.synthetic.bank"
		b := e.one(e.kairav, n)
		if b.Status != "duplicate" || *b.ProposalID != *a.ProposalID {
			t.Fatalf("%+v", b)
		}
		if c := e.count(`SELECT count(*) FROM txn_proposal`); c != 1 {
			t.Fatalf("proposals: %d", c)
		}
	})
	t.Run("same sms seen on another phone is one", func(t *testing.T) {
		e := setup(t)
		a := e.one(e.kairav, e.debit("a", 0, noRef))
		b := e.one(e.priya, e.debit("b", 2*time.Minute, noRef))
		if b.Status != "duplicate" || *b.ProposalID != *a.ProposalID {
			t.Fatalf("%+v", b)
		}
	})
	t.Run("different references are two", func(t *testing.T) {
		e := setup(t)
		a := e.one(e.kairav, e.debit("a", 0, func(p *capture.Parsed) { p.Reference = "402912345678" }))
		b := e.one(e.kairav, e.debit("b", time.Minute, func(p *capture.Parsed) { p.Reference = "402912345679" }))
		if a.Status != "new" || b.Status != "new" || *a.ProposalID == *b.ProposalID {
			t.Fatalf("%+v %+v", a, b)
		}
	})
	t.Run("same reference is one even from the same phone", func(t *testing.T) {
		e := setup(t)
		a := e.one(e.kairav, e.debit("a", 0, nil))
		b := e.one(e.kairav, e.debit("b", time.Hour, nil))
		if b.Status != "duplicate" || *b.ProposalID != *a.ProposalID {
			t.Fatalf("%+v", b)
		}
	})
}

func TestDigestAndOverdueGoToManager(t *testing.T) {
	e := setup(t)
	e.shareBank()
	now := time.Now()
	notify := func(id string, off time.Duration, ref string) int64 {
		ev := e.debit(id, off, func(p *capture.Parsed) { p.Reference = ref })
		ev.Source, ev.Sender = "notification", "com.synthetic.bank"
		r := e.one(e.priya, ev)
		if r.NudgeKind != "details" {
			t.Fatalf("%+v", r)
		}
		return *r.ProposalID
	}
	old := notify("o", 0, "402912345001")
	recent := notify("r", time.Hour, "402912345002")
	age := func(pid int64, d time.Duration) {
		e.sys(func(tx pgx.Tx) error {
			_, err := tx.Exec(e.ctx, `UPDATE nudge SET sent_at = $2 WHERE proposal_id = $1`, pid, now.Add(-d))
			return err
		})
	}
	age(old, 4*24*time.Hour)
	age(recent, 13*time.Hour) // digested, but not yet overdue

	run := func() int {
		var n int
		e.sys(func(tx pgx.Tx) (err error) {
			n, err = capture.Digest(e.ctx, tx, e.hh, now)
			return
		})
		return n
	}
	run()
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'details_overdue' AND member_id = $1`, e.kairav); n != 1 {
		t.Fatalf("overdue items for the manager: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'details_overdue' AND member_id = $1`, e.priya); n != 0 {
		t.Fatalf("overdue items for the spender: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'details_overdue' AND payload->>'proposal_id' = $1`, itoa(old)); n != 1 {
		t.Fatalf("overdue item is not for the old proposal")
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'digest' AND member_id = $1`, e.priya); n != 1 {
		t.Fatalf("digest for priya: %d", n)
	}
	if s, _ := e.nudgeStatus(old, e.priya, "details"); s != "digested" {
		t.Fatalf("nudge status %q", s)
	}
	// Running again never duplicates the reminder.
	run()
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'details_overdue'`); n != 1 {
		t.Fatalf("overdue items after rerun: %d", n)
	}
	// Once the spender answers, nothing more is chased.
	if _, err := e.apply(e.priya, capture.Answer{ProposalID: recent, Action: "change", Category: dining}); err != nil {
		t.Fatal(err)
	}
	age(recent, 5*24*time.Hour)
	run()
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'details_overdue'`); n != 1 {
		t.Fatalf("answered proposal was chased: %d", n)
	}
}

func itoa(n int64) string { return fmt.Sprint(n) }
