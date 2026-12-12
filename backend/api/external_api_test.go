package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/parsers"
	"github.com/kairavsheth/money-agent/backend/system1"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// countingLLM is an sms_parse model that records what it was asked to read.
type countingLLM struct {
	mu    sync.Mutex
	texts []string
}

func (c *countingLLM) ParseTxn(_ context.Context, _, _ int64, _, text string) (*capture.Parsed, float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.texts = append(c.texts, text)
	return nil, 0.9, nil
}

// A backfill run with external processing sets the old leftovers aside for the backfill processor,
// which pulls them and answers through /external; live messages still go to the models.
func TestBackfillProcessor(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var dadID int64
		var err error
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
	fake := &s1Fake{}
	s := &api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		System1: &system1.Engine{Sys: d.Sys, Models: fake}}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode) // the admin: the processor signs in as one of the admin's devices
	kairav := register(t, srv, memberCode)

	n := 0
	send := func(p *phone, at time.Time, text string, parsed map[string]any) map[string]any {
		t.Helper()
		n++
		ev := map[string]any{"client_id": fmt.Sprintf("c%d", n), "source": "sms", "sender": "VM-NEWBNK",
			"received_at": at.UTC().Truncate(time.Second), "text_redacted": text, "parsed": parsed}
		st, out := p.json("POST", "/events", map[string]any{"events": []any{ev}})
		if st != 200 {
			t.Fatalf("events: %d %v", st, out)
		}
		return out["results"].([]any)[0].(map[string]any)
	}
	swiggy := func(p *phone, at time.Time) int64 {
		r := send(p, at, fmt.Sprintf("Rs 600 debited ref S%d", n+1), map[string]any{"amount_paise": 60000 + n, "direction": "debit",
			"account_last4": "1111", "account_kind": "bank", "counterparty": "SWIGGY", "reference": fmt.Sprintf("S%d", n+1)})
		return int64(r["proposal_id"].(float64))
	}
	// History before the backfill: two filed Swiggy payments.
	for i := 0; i < 2; i++ {
		pid := swiggy(kairav, time.Now().Add(-time.Duration(i+1)*time.Hour))
		if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change",
			"category": "Expenses:Food:Dining", "spent_for": "family"}); st != 200 {
			t.Fatalf("file: %d %v", st, out)
		}
	}

	st, out := kairav.json("POST", "/backfill", map[string]any{"since": time.Now().AddDate(0, -3, 0).Format("2006-01-02")})
	if st != 201 || out["run"].(map[string]any)["processing"] != "external" {
		t.Fatalf("start: %d %v", st, out)
	}
	time.Sleep(1100 * time.Millisecond) // live messages arrive after the run started

	// The backfill sends an old SMS no template reads, and an old payment the phone's engine read.
	oldText := "Your a/c XX1234 is charged INR 450.00 at BLUE TOKAI ref 998877"
	send(kairav, time.Now().AddDate(0, 0, -20), oldText, nil)
	oldPay := swiggy(kairav, time.Now().AddDate(0, 0, -21))
	// And a live one arrives.
	liveText := "Your a/c XX1234 is charged INR 99.00 at CHAAYOS ref 112233"
	send(kairav, time.Now(), liveText, nil)

	llm := &countingLLM{}
	stats, err := parsers.Fallback(ctx, d.Sys, hh, llm, time.Now(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if stats.External != 1 || len(llm.texts) != 1 || llm.texts[0] != liveText {
		t.Fatalf("only the live message goes to the model: %+v %v", stats, llm.texts)
	}
	// The old payment's System 1 decision waits for the processor (the sync's kick asked for it).
	var s1Models int
	d.Sys.QueryRow(ctx, `SELECT count(*) FROM s1_decision WHERE subject = $1`, fmt.Sprintf("proposal:%d", oldPay)).Scan(&s1Models)
	if s1Models != 0 {
		t.Fatalf("an old payment was decided by a model")
	}

	// Only the admin may pull.
	if st, _ := kairav.json("GET", "/external/items", nil); st != 403 {
		t.Fatalf("member pulled: %d", st)
	}
	st, out = dad.json("GET", "/external/status", nil)
	if st != 200 || out["open_run"] == nil {
		t.Fatalf("status: %d %v", st, out)
	}
	st, out = dad.json("GET", "/external/items?kind=sms_parse", nil)
	items := out["items"].([]any)
	if st != 200 || len(items) != 1 || out["tasks"].(map[string]any)["sms_parse"] == nil {
		t.Fatalf("sms items: %d %v", st, out)
	}
	smsItem := items[0].(map[string]any)
	if smsItem["input"].(map[string]any)["text"] != oldText {
		t.Fatalf("item: %v", smsItem)
	}
	smsID := smsItem["id"]
	reading := func(amount string, conf float64) map[string]any {
		return map[string]any{"is_transaction": true, "amount": amount, "direction": "debit", "account_last4": "1234",
			"account_kind": "bank", "reference": "998877", "counterparty": "BLUE TOKAI", "vpa": nil, "date": nil, "confidence": conf}
	}
	answer := func(id any, a any) map[string]any {
		t.Helper()
		st, out := dad.json("POST", "/external/answers", map[string]any{"answers": []any{map[string]any{"id": id, "answer": a}}})
		if st != 200 {
			t.Fatalf("answers: %d %v", st, out)
		}
		return out["results"].([]any)[0].(map[string]any)
	}
	// An amount the text doesn't print, and an unsure reading, are refused like a model's.
	if r := answer(smsID, reading("460.00", 0.95)); r["status"] != "rejected" {
		t.Fatalf("made-up amount: %v", r)
	}
	if r := answer(smsID, reading("450.00", 0.5)); r["status"] != "rejected" {
		t.Fatalf("unsure: %v", r)
	}
	if r := answer(smsID, reading("450.00", 0.95)); r["status"] != "filed" {
		t.Fatalf("good reading: %v", r)
	}
	if r := answer(smsID, reading("450.00", 0.95)); r["status"] != "rejected" {
		t.Fatalf("answered twice: %v", r)
	}
	var amount int64
	var state string
	if err := d.Sys.QueryRow(ctx, `SELECT p.amount_paise, pa.state FROM txn_proposal p JOIN parse_attempt pa ON pa.raw_event_id = p.raw_event_id
		WHERE p.counterparty = 'BLUE TOKAI'`).Scan(&amount, &state); err != nil || amount != 45000 || state != "parsed" {
		t.Fatalf("filed: %d %s %v", amount, state, err)
	}

	// System 1: the processor decides the old payment.
	st, out = dad.json("GET", "/external/items?kind=s1_decide", nil)
	items = out["items"].([]any)
	if st != 200 || len(items) != 1 {
		t.Fatalf("s1 items: %d %v", st, out)
	}
	s1 := items[0].(map[string]any)
	if s1["subject"] != fmt.Sprintf("proposal:%d", oldPay) {
		t.Fatalf("s1 item: %v", s1)
	}
	if r := answer(s1["id"], map[string]any{"decision": map[string]any{"answer": map[string]any{"zz": 1}}}); r["status"] != "rejected" {
		t.Fatalf("unknown option: %v", r)
	}
	dec := map[string]any{}
	for _, q := range s1["input"].(map[string]any)["questions"].([]any) {
		q := q.(map[string]any)
		switch q["type"] {
		case "noul":
			dec[q["name"].(string)] = map[string]any{"yes": 0.2}
		default:
			first := q["options"].([]any)[0].(map[string]any)["id"].(string)
			dec[q["name"].(string)] = map[string]any{first: 0.95}
		}
	}
	if r := answer(s1["id"], map[string]any{"decision": dec}); r["status"] != "answered" {
		t.Fatalf("decision: %v", r)
	}
	fake.mu.Lock()
	fake.tasks = nil
	fake.mu.Unlock()
	if _, err := s.RunSystem1(ctx, hh, time.Now().Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	var model string
	if err := d.Sys.QueryRow(ctx, `SELECT model FROM s1_decision WHERE subject = $1 ORDER BY id DESC LIMIT 1`,
		fmt.Sprintf("proposal:%d", oldPay)).Scan(&model); err != nil || model != system1.ExternalModel {
		t.Fatalf("decision logged: %q %v", model, err)
	}
	// No old payment reached a model (the card order still runs on the model).
	var byModel int
	if err := d.Sys.QueryRow(ctx, `SELECT count(*) FROM s1_decision d JOIN txn_proposal p ON 'proposal:' || p.id = d.subject
		WHERE p.status = 'pending' AND d.model IS DISTINCT FROM $1`, system1.ExternalModel).Scan(&byModel); err != nil || byModel != 0 {
		t.Fatalf("old payments decided by a model: %d %v", byModel, err)
	}

	// Release: what's still waiting goes back to the models.
	send(kairav, time.Now().AddDate(0, 0, -25), "Your a/c XX1234 is charged INR 77.00 at THIRD WAVE ref 445566", nil)
	if stats, err = parsers.Fallback(ctx, d.Sys, hh, llm, time.Now(), 20); err != nil || stats.External != 1 {
		t.Fatalf("set aside: %+v %v", stats, err)
	}
	st, out = dad.json("POST", "/external/release", nil)
	if st != 200 || out["released"].(float64) < 1 {
		t.Fatalf("release: %d %v", st, out)
	}
	llm.texts = nil
	if stats, err = parsers.Fallback(ctx, d.Sys, hh, llm, time.Now(), 20); err != nil || stats.External != 0 || len(llm.texts) != 1 {
		t.Fatalf("after release: %+v %v %v", stats, llm.texts, err)
	}
	if st, out = dad.json("GET", "/external/status", nil); out["open_run"] != nil {
		t.Fatalf("still open: %v", out)
	}
}
