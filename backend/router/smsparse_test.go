package router

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
)

const itSMS = "Rs.1,250.00 debited from A/c XX1234 on 03-12-26 to SWIGGY. UPI Ref 334455667788."

func newSMSIT(t *testing.T) *itEnv {
	e := newIT(t)
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	e.r.Cfg = cfg
	e.r.Providers = map[string]Provider{"workers_ai": e.f, "bedrock": e.f}
	return e
}

func TestIntegrationSMSParser(t *testing.T) {
	e := newSMSIT(t)
	ctx := context.Background()
	p := &SMSParser{R: e.r}
	var sawInput string
	e.f.by["gemma-4-26b-a4b"] = func(req Request) (Response, error) {
		sawInput = req.Input
		if strings.Contains(string(req.Schema), "x-literal") {
			t.Error("x-literal sent to the provider")
		}
		return Response{Output: json.RawMessage(`{"is_transaction":true,"amount":"1,250.00","direction":"debit",
			"account_last4":"1234","account_kind":"upi","reference":"334455667788","counterparty":"SWIGGY","vpa":null,
			"date":"03-12-26","confidence":0.93}`), TokensIn: 300, TokensOut: 60}, nil
	}
	got, conf, err := p.ParseTxn(ctx, e.hh, 41, "AX-HDFCBK", itSMS)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	want := capture.Parsed{AmountPaise: 125000, Direction: "debit", AccountLast4: "1234", AccountKind: "upi",
		Reference: "334455667788", Counterparty: "SWIGGY"}
	if got == nil || got.PrintedDate == nil || !got.PrintedDate.Equal(day) {
		t.Fatalf("printed date: %+v", got)
	}
	got.PrintedDate = nil
	if *got != want || conf != 0.93 {
		t.Fatalf("got %+v %v", got, conf)
	}
	if !strings.HasPrefix(sawInput, "From: AX-HDFCBK\n") {
		t.Fatalf("input %q", sawInput)
	}
	// The member confirms: the call is scored correct.
	if err := e.r.Record(ctx, SMSLabel(e.hh, 41, "AX-HDFCBK", itSMS, want, false, &e.admin)); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM model_call WHERE subject = 'raw_event:41' AND correct`); n != 1 {
		t.Fatalf("scored correct: %d", n)
	}

	// Not a transaction: nil, no error.
	e.f.by["gemma-4-26b-a4b"] = answer(`{"is_transaction":false,"amount":null,"direction":null,"account_last4":null,
		"account_kind":null,"reference":null,"counterparty":null,"vpa":null,"date":null,"confidence":0.97}`)
	if got, _, err := p.ParseTxn(ctx, e.hh, 42, "AX-HDFCBK", "Your OTP is ******. Do not share."); err != nil || got != nil {
		t.Fatalf("otp: %+v %v", got, err)
	}

	// Both models invent the amount: the owner is asked, nothing is returned.
	bad := answer(`{"is_transaction":true,"amount":"12,500.00","direction":"debit","account_last4":"1234",
		"account_kind":"bank","reference":null,"counterparty":null,"vpa":null,"date":null,"confidence":0.99}`)
	e.f.by["gemma-4-26b-a4b"], e.f.by["gpt-oss-120b"], e.f.by["claude-haiku-5-5"] = bad, bad, bad
	if got, _, err := p.ParseTxn(ctx, e.hh, 43, "AX-HDFCBK", itSMS); !errors.Is(err, ErrNeedsOwner) || got != nil {
		t.Fatalf("invented: %+v %v", got, err)
	}
}

func TestAskTitle(t *testing.T) {
	got := AskTitle("sms_parse", SMSInput("VM-HDFCBK-S", "Txn Rs.116.82\nOn HDFC Bank Card 4250\nAt *bdpg@hdfcbank"))
	want := "Couldn't read this message from VM-HDFCBK-S: “Txn Rs.116.82 On HDFC Bank Card 4250 At *bdpg@hdfcbank”"
	if got != want {
		t.Fatalf("got %q", got)
	}
	if got := AskTitle("x", ""); got != "Couldn't read this. Please check it." {
		t.Fatalf("got %q", got)
	}
}

func TestSMSOutputDate(t *testing.T) {
	out := `{"is_transaction":true,"amount":"1,250.00","direction":"debit","account_last4":"2210","account_kind":"bank",
		"reference":null,"counterparty":null,"vpa":null,"date":"01-12-25","confidence":0.9}`
	p, _, err := smsFromOutput(json.RawMessage(out))
	if err != nil {
		t.Fatal(err)
	}
	if p.PrintedDate == nil || p.PrintedDate.Format("2006-01-02") != "2025-12-01" {
		t.Fatalf("printed date: %v", p.PrintedDate)
	}
	p, _, err = smsFromOutput(json.RawMessage(strings.Replace(out, `"01-12-25"`, `null`, 1)))
	if err != nil || p.PrintedDate != nil {
		t.Fatalf("no date: %v %v", p.PrintedDate, err)
	}
}
