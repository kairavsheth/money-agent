package parsers_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/parsers"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestSenderPattern(t *testing.T) {
	a, b := parsers.SenderPattern("AD-ABCBNK"), parsers.SenderPattern("VM-ABCBNK-S")
	if a != b {
		t.Fatalf("patterns differ: %q vs %q", a, b)
	}
	re := regexp.MustCompile(a)
	for _, s := range []string{"AD-ABCBNK", "VM-ABCBNK-S", "JD-ABCBNK-T"} {
		if !re.MatchString(s) {
			t.Errorf("%q should match", s)
		}
	}
	for _, s := range []string{"AD-OTHBNK", "ABCBNK", "AD-ABCBNK-SS"} {
		if re.MatchString(s) {
			t.Errorf("%q should not match", s)
		}
	}
	pkg := parsers.SenderPattern("com.synthetic.bank")
	pre := regexp.MustCompile(pkg)
	if !pre.MatchString("COM.SYNTHETIC.BANK") || pre.MatchString("com.synthetic.bankx") || pre.MatchString("comXsyntheticXbank") {
		t.Fatalf("package pattern %q should be exact", pkg)
	}
}

type fakeLLM struct {
	calls int
	fn    func(sender, text string) (*capture.Parsed, float64, error)
}

func (f *fakeLLM) ParseTxn(_ context.Context, _, _ int64, sender, text string) (*capture.Parsed, float64, error) {
	f.calls++
	return f.fn(sender, text)
}

// upiModel is a stand-in model that reads the wording below (the server redacts the long
// reference number, so it is not part of the reading).
var upiRe = regexp.MustCompile(`Sent Rs\.(\d+) from A/c XX2210 to (\S+) on \S+\. UPI Ref \S+\.`)

func upiModel(sender, text string) (*capture.Parsed, float64, error) {
	m := upiRe.FindStringSubmatch(text)
	if m == nil {
		return nil, 0, nil
	}
	rupees, _ := strconv.Atoi(m[1])
	return &capture.Parsed{AmountPaise: int64(rupees) * 100, Direction: "debit", AccountLast4: "2210", AccountKind: "bank",
		VPA: m[2]}, 0.99, nil
}

type env struct {
	t      *testing.T
	d      *testdb.DB
	ctx    context.Context
	hh, me int64
	dev    int64
	n      int
}

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background()}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i) + 7
	}
	e.must(db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(e.ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		e.hh = hh
		code, err := household.CreateInvite(e.ctx, tx, hh, &dad, household.InviteRequest{DisplayName: "Kairav"})
		if err != nil {
			return err
		}
		dev, err := household.RegisterDevice(e.ctx, tx, code, key, "phone", nil)
		if err != nil {
			return err
		}
		e.me, e.dev = dev.MemberID, dev.DeviceID
		return nil
	}))
	e.must(db.AsMember(e.ctx, d.App, e.hh, e.me, func(tx pgx.Tx) error {
		l4 := "2210"
		_, err := household.CreateAccount(e.ctx, tx, e.hh, e.me, household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: &l4})
		return err
	}))
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) caller() capture.Caller {
	return capture.Caller{HouseholdID: e.hh, MemberID: e.me, DeviceID: e.dev}
}

// unparsed ingests a message with no phone parse and returns its raw event id.
func (e *env) unparsed(sender, text string) int64 {
	e.t.Helper()
	e.n++
	var res []capture.Result
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) (err error) {
		res, err = capture.Ingest(e.ctx, tx, e.caller(), []capture.Event{{ClientID: fmt.Sprintf("u%d", e.n), Source: "sms",
			Sender: sender, TextRedacted: text, ReceivedAt: time.Date(2026, 11, 2, 9, 0, 0, 0, capture.IST).Add(time.Duration(e.n) * 3 * time.Hour)}})
		return
	}))
	if res[0].Status != "unparsed" {
		e.t.Fatalf("expected unparsed: %+v", res[0])
	}
	var id int64
	e.q(`SELECT raw_event_id FROM parse_attempt ORDER BY raw_event_id DESC LIMIT 1`, nil, &id)
	return id
}

func (e *env) q(sql string, args []any, dest ...any) {
	e.t.Helper()
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error { return tx.QueryRow(e.ctx, sql, args...).Scan(dest...) }))
}

func (e *env) count(sql string, args ...any) (n int) {
	e.t.Helper()
	e.q(sql, args, &n)
	return
}

func (e *env) fallback(llm parsers.LLM) parsers.Stats {
	e.t.Helper()
	st, err := parsers.Fallback(e.ctx, e.d.Sys, e.hh, llm, time.Now().Add(time.Minute), 20)
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

const sender = "VM-SYNBNK"

func upiText(rupees int, vpa string, ref int) string {
	return fmt.Sprintf("Sent Rs.%d from A/c XX2210 to %s on 03-11-26. UPI Ref %012d. Not you? SMS BLOCK", rupees, vpa, ref)
}

func TestFallbackLLMParseDraftsCandidate(t *testing.T) {
	e := setup(t)
	ev := e.unparsed(sender, upiText(450, "shop.one@okaxis", 411111111111))
	if n := e.count(`SELECT count(*) FROM parse_attempt WHERE raw_event_id = $1 AND state = 'pending'`, ev); n != 1 {
		t.Fatal("attempt should be pending")
	}
	llm := &fakeLLM{fn: upiModel}
	st := e.fallback(llm)
	if st.LLM != 1 || st.Drafted != 1 || llm.calls != 1 {
		t.Fatalf("stats %+v calls %d", st, llm.calls)
	}
	var conf float64
	var tid *int64
	var amount int64
	e.q(`SELECT confidence::float8, drafted_template_id, amount_paise FROM txn_proposal WHERE raw_event_id = $1`, []any{ev}, &conf, &tid, &amount)
	if conf > 0.9 || conf <= 0 || tid == nil || amount != 45000 {
		t.Fatalf("conf %v tid %v amount %d", conf, tid, amount)
	}
	var status, origin string
	e.q(`SELECT status, origin FROM parser_template WHERE id = $1`, []any{*tid}, &status, &origin)
	if status != "candidate" || origin != "llm" {
		t.Fatalf("template %s/%s", status, origin)
	}
	if n := e.count(`SELECT count(*) FROM parse_attempt WHERE raw_event_id = $1 AND state = 'parsed'`, ev); n != 1 {
		t.Fatal("attempt should be parsed")
	}
	// Nothing left to do: a second run is a no-op.
	if st := e.fallback(llm); st != (parsers.Stats{}) || llm.calls != 1 {
		t.Fatalf("rerun %+v calls %d", st, llm.calls)
	}
}

func TestFallbackRejectsAmountNotInText(t *testing.T) {
	e := setup(t)
	ev := e.unparsed(sender, upiText(450, "shop.one@okaxis", 411111111111))
	llm := &fakeLLM{fn: func(_, _ string) (*capture.Parsed, float64, error) {
		return &capture.Parsed{AmountPaise: 99999_00, Direction: "debit", AccountLast4: "2210", AccountKind: "bank"}, 0.99, nil
	}}
	st := e.fallback(llm)
	if st.Failed != 1 || st.LLM != 0 {
		t.Fatalf("stats %+v", st)
	}
	if n := e.count(`SELECT count(*) FROM parse_attempt WHERE raw_event_id = $1 AND state = 'failed' AND last_error LIKE '%amount%'`, ev); n != 1 {
		t.Fatal("attempt should be failed with a reason")
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 0 {
		t.Fatalf("proposals: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM parser_template WHERE origin = 'llm'`); n != 0 {
		t.Fatalf("templates: %d", n)
	}
}

func TestFallbackNotATransaction(t *testing.T) {
	e := setup(t)
	ev := e.unparsed(sender, "Your OTP is [redacted]. Do not share it.")
	llm := &fakeLLM{fn: func(_, _ string) (*capture.Parsed, float64, error) { return nil, 0, nil }}
	if st := e.fallback(llm); st.NotTxn != 1 {
		t.Fatalf("stats %+v", st)
	}
	if n := e.count(`SELECT count(*) FROM parse_attempt WHERE raw_event_id = $1 AND state = 'not_txn'`, ev); n != 1 {
		t.Fatal("attempt should be not_txn")
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 0 {
		t.Fatal("no proposal expected")
	}
}

func TestFallbackLLMErrorStaysPending(t *testing.T) {
	e := setup(t)
	ev := e.unparsed(sender, upiText(450, "shop.one@okaxis", 411111111111))
	llm := &fakeLLM{fn: func(_, _ string) (*capture.Parsed, float64, error) { return nil, 0, errors.New("model unavailable") }}
	st := e.fallback(llm)
	if llm.calls != 1 {
		t.Fatalf("calls %d: an erroring event must not be retried in the same run", llm.calls)
	}
	if st.Failed != 0 {
		t.Fatalf("stats %+v", st)
	}
	var state string
	var attempts int
	var lastErr *string
	e.q(`SELECT state, attempts, last_error FROM parse_attempt WHERE raw_event_id = $1`, []any{ev}, &state, &attempts, &lastErr)
	if state != "pending" || attempts != 1 || lastErr == nil || !strings.Contains(*lastErr, "unavailable") {
		t.Fatalf("%s %d %v", state, attempts, lastErr)
	}
}

func TestFallbackWithoutLLMLeavesPending(t *testing.T) {
	e := setup(t)
	e.unparsed(sender, upiText(450, "shop.one@okaxis", 411111111111))
	e.unparsed(sender, upiText(120, "shop.one@okaxis", 422222222222))
	st, err := parsers.Fallback(e.ctx, e.d.Sys, e.hh, nil, time.Now().Add(time.Minute), 20)
	if err != nil {
		t.Fatal(err)
	}
	if st.Waiting != 2 {
		t.Fatalf("stats %+v", st)
	}
	if n := e.count(`SELECT count(*) FROM parse_attempt WHERE state = 'pending' AND attempts = 0`); n != 2 {
		t.Fatalf("pending: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal`); n != 0 {
		t.Fatal("no proposals expected")
	}
}

func (e *env) answer(pid int64, a capture.Answer) {
	e.t.Helper()
	a.ProposalID = pid
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := capture.Apply(e.ctx, tx, e.caller(), a, time.Now())
		return err
	}))
}

func (e *env) proposalOf(ev int64) (pid int64) {
	e.q(`SELECT id FROM txn_proposal WHERE raw_event_id = $1`, []any{ev}, &pid)
	return
}

func TestTemplatePromotedAfterFiveConfirmationsThenParsesWithoutLLM(t *testing.T) {
	e := setup(t)
	vpas := []string{"shop.one@okaxis", "cafe-two@ybl", "milk.man@paytm", "bus.pass@icici", "book.store@okhdfc"}
	rupees := []int{450, 120, 75, 300, 80}
	var evs []int64
	for i := range vpas {
		evs = append(evs, e.unparsed(sender, upiText(rupees[i], vpas[i], 400000000001+i)))
	}
	llm := &fakeLLM{fn: upiModel}
	if st := e.fallback(llm); st.LLM != 5 || st.Drafted != 5 {
		t.Fatalf("stats %+v", st)
	}
	if n := e.count(`SELECT count(DISTINCT drafted_template_id) FROM txn_proposal`); n != 1 {
		t.Fatalf("same wording must draft one template, got %d", n)
	}
	var tid int64
	e.q(`SELECT drafted_template_id FROM txn_proposal LIMIT 1`, nil, &tid)
	status := func() (s string, c int) {
		e.q(`SELECT status, confirmations FROM parser_template WHERE id = $1`, []any{tid}, &s, &c)
		return
	}
	for i, ev := range evs {
		if s, c := status(); s != "candidate" || c != i {
			t.Fatalf("before confirmation %d: %s/%d", i+1, s, c)
		}
		e.answer(e.proposalOf(ev), capture.Answer{Action: "change", Category: "Expenses:Food:Dining"})
	}
	if s, c := status(); s != "active" || c != 5 {
		t.Fatalf("after five: %s/%d", s, c)
	}

	// A new message of the same wording is now read by the template; the model is not asked.
	calls := llm.calls
	ev := e.unparsed(sender, upiText(999, "new.shop@okaxis", 499999999999))
	st := e.fallback(llm)
	if st.Templates != 1 || st.LLM != 0 || llm.calls != calls {
		t.Fatalf("stats %+v calls %d->%d", st, calls, llm.calls)
	}
	var parser *int64
	var conf float64
	var amount int64
	e.q(`SELECT parser_id, confidence::float8, amount_paise FROM txn_proposal WHERE raw_event_id = $1`, []any{ev}, &parser, &conf, &amount)
	if parser == nil || *parser != tid || conf != 1 || amount != 99900 {
		t.Fatalf("parser %v conf %v amount %d", parser, conf, amount)
	}
}

func TestTemplateRetiredAfterTwoRejections(t *testing.T) {
	e := setup(t)
	a := e.unparsed(sender, upiText(450, "shop.one@okaxis", 411111111111))
	b := e.unparsed(sender, upiText(120, "cafe-two@ybl", 422222222222))
	c := e.unparsed(sender, upiText(75, "milk.man@paytm", 433333333333))
	e.fallback(&fakeLLM{fn: upiModel})
	var tid int64
	e.q(`SELECT drafted_template_id FROM txn_proposal WHERE raw_event_id = $1`, []any{a}, &tid)
	status := func() (s string, f int) {
		e.q(`SELECT status, failures FROM parser_template WHERE id = $1`, []any{tid}, &s, &f)
		return
	}
	e.answer(e.proposalOf(a), capture.Answer{Action: "reject"})
	if s, f := status(); s != "candidate" || f != 1 {
		t.Fatalf("after one rejection: %s/%d", s, f)
	}
	e.answer(e.proposalOf(b), capture.Answer{Action: "reject"})
	if s, f := status(); s != "retired" || f != 2 {
		t.Fatalf("after two rejections: %s/%d", s, f)
	}
	// A retired template never comes back, even with confirmations.
	e.answer(e.proposalOf(c), capture.Answer{Action: "change", Category: "Expenses:Food:Dining"})
	if s, _ := status(); s != "retired" {
		t.Fatalf("status %s", s)
	}
}

// Wordings the app missed are read by the seed templates without a model; notices about money the
// bank reports separately are set aside; a "couldn't read" card left from an earlier try closes.
func TestFallbackSeedsAndNotices(t *testing.T) {
	e := setup(t)
	card := e.unparsed("JX-HDFCBK-S", "Txn Rs.116.82\nOn HDFC Bank Card 4250\nAt *bdpg@hdfcbank")
	e.unparsed("VM-HDFCBK-S", "PAYMENT ALERT!\nINR 5000.00 deducted from HDFC Bank A/C No 9270 towards NJ INDIA INVEST PVT LTD UMRN: HDFCXX5088")
	sip := e.unparsed("AX-NJGRUP-S", "Dear Client, Your 1 SIP transaction(s) of Rs. 5000 has been processed on 25.11.26. Pls refer email for details. NJ")
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `INSERT INTO inbox_item (household_id, kind, dedupe_key, title) VALUES ($1, 'model_ask', $2, 'x')`,
			e.hh, fmt.Sprintf("model_ask:sms_parse:raw_event:%d", card))
		return err
	}))
	st := e.fallback(nil)
	if st.Templates != 2 || st.NotTxn != 1 || st.Waiting != 0 {
		t.Fatalf("stats %+v", st)
	}
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE raw_event_id = $1 AND amount_paise = 11682 AND account_last4 = '4250'`, card); n != 1 {
		t.Fatal("card payment not proposed")
	}
	if n := e.count(`SELECT count(*) FROM parse_attempt WHERE raw_event_id = $1 AND state = 'not_txn'`, sip); n != 1 {
		t.Fatal("SIP notice not set aside")
	}
	// The fund house's confirmation is filed as evidence on the bank's mandate debit.
	if n := e.count(`SELECT count(*) FROM proposal_evidence v JOIN txn_proposal p ON p.id = v.proposal_id
		WHERE v.raw_event_id = $1 AND v.kind = 'investment_confirmation' AND p.amount_paise = 500000`, sip); n != 1 {
		t.Fatal("SIP notice not linked to the debit")
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'model_ask' AND status = 'open'`); n != 0 {
		t.Fatal("old card still open")
	}
	// Seeding twice stores nothing new; phones are served the seeds.
	e.fallback(nil)
	if n := e.count(`SELECT count(*) FROM parser_template WHERE origin = 'human' AND status = 'active'`); n != len(parsers.Seeds) {
		t.Fatalf("seed templates: %d", n)
	}
}

// The run's limit caps model calls only: messages that need no model (here: no model configured, so
// they wait) don't use it up. Bank alert mails come after phone messages, so a backfill's old mail
// never holds a live SMS back.
func TestFallbackLimitCountsModelCallsAndSMSGoFirst(t *testing.T) {
	e := setup(t)
	for i := 0; i < 3; i++ {
		e.unparsed(sender, upiText(100+i, "shop.one@okaxis", 430000000000+i))
	}
	st, err := parsers.Fallback(e.ctx, e.d.Sys, e.hh, nil, time.Now().Add(time.Minute), 1)
	if err != nil {
		t.Fatal(err)
	}
	if st.Waiting != 3 || st.Asked != 0 {
		t.Fatalf("stats %+v", st)
	}

	// An old bank alert mail waiting since before the SMS: the SMS is read first.
	var mail int64
	e.q(`INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, (SELECT min(id) FROM member WHERE household_id = $1), 'email', 'alert-1', now() - interval '30 days', 'alerts@bank.example', 'Rs.5 debited', 'x')
		RETURNING id`, []any{e.hh}, &mail)
	_, err = e.d.Sys.Exec(e.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
		subject, sent_at, object_key, size_bytes, kind) SELECT id, household_id, member_id, sender, 'k@example.com', sender, 'x', now(), 'mail/raw/x', 100, 'alert'
		FROM raw_event WHERE id = $1`, mail)
	e.must(err)
	_, err = e.d.Sys.Exec(e.ctx, `INSERT INTO parse_attempt (raw_event_id, household_id, member_id, updated_at)
		SELECT id, household_id, member_id, now() - interval '1 day' FROM raw_event WHERE id = $1`, mail)
	e.must(err)
	var seen []string
	llm := &fakeLLM{fn: func(s, text string) (*capture.Parsed, float64, error) {
		seen = append(seen, s)
		return nil, 0, nil
	}}
	st, err = parsers.Fallback(e.ctx, e.d.Sys, e.hh, llm, time.Now().Add(2*time.Minute), 1) // past the waiting ones' look-again time
	if err != nil {
		t.Fatal(err)
	}
	if st.Asked != 1 || llm.calls != 1 || len(seen) != 1 || seen[0] != sender {
		t.Fatalf("stats %+v, read %v", st, seen)
	}
}
