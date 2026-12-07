package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/allow"
	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Riya asks for ₹2,000 for books; Dad's card offers Approve & pay with her UPI ID; his debit to her
// closes it and she hears back. Pocket money falls due as a card to pay; a budget card follows
// spending.
func TestAllowancesAndRequests(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, riyaCode, momCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		if momCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Mom"}); err != nil {
			return err
		}
		riyaCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Riya Sheth"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	riya := register(t, srv, riyaCode)
	mom := register(t, srv, momCode)
	var riyaID int64
	if err := d.Sys.QueryRow(ctx, `SELECT id FROM member WHERE household_id = $1 AND display_name = 'Riya Sheth'`, hh).Scan(&riyaID); err != nil {
		t.Fatal(err)
	}
	if st, out := riya.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "7781",
		"vpa": "riya.s@oksynth"}); st != 201 {
		t.Fatalf("riya account: %d %v", st, out)
	}
	if st, out := dad.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "1002"}); st != 201 {
		t.Fatalf("dad account: %d %v", st, out)
	}

	// Asking.
	if st, out := riya.json("POST", "/money-requests", map[string]any{"amount_paise": 0, "purpose": "books"}); st != 400 {
		t.Fatalf("zero: %d %v", st, out)
	}
	if st, out := riya.json("POST", "/money-requests", map[string]any{"amount_paise": 200000, "purpose": " "}); st != 400 {
		t.Fatalf("no purpose: %d %v", st, out)
	}
	st, out := riya.json("POST", "/money-requests", map[string]any{"amount_paise": 200000, "purpose": "books"})
	if st != 201 || out["status"] != "pending" || out["approver"] != "an admin" {
		t.Fatalf("request: %d %v", st, out)
	}
	id := int64(out["id"].(float64))
	if _, again := riya.json("POST", "/money-requests", map[string]any{"amount_paise": 200000, "purpose": "Books"}); int64(again["id"].(float64)) != id {
		t.Fatalf("double tap made two requests: %v", again)
	}

	// Mom (not an admin, not named) can't see or answer it.
	if st, _ := mom.json("POST", fmt.Sprintf("/money-requests/%d/approve", id), nil); st != 404 {
		t.Fatalf("mom approved: %d", st)
	}
	if st, _ := riya.json("POST", fmt.Sprintf("/money-requests/%d/approve", id), nil); st != 403 {
		t.Fatalf("riya approved her own: %d", st)
	}

	// Dad's card: approve and pay in one tap, with Riya's UPI ID.
	_, home := dad.json("GET", "/home", nil)
	c := hasCardKind(home, "money_request")
	if c == nil {
		t.Fatalf("no request card: %v", home["cards"])
	}
	a := c["actions"].([]any)[0].(map[string]any)
	if a["type"] != "pay" || a["vpa"] != "riya.s@oksynth" || a["amount_paise"].(float64) != 200000 ||
		a["path"] != fmt.Sprintf("/money-requests/%d/approve", id) || !strings.HasPrefix(a["label"].(string), "Approve & pay") {
		t.Fatalf("pay action: %v", a)
	}
	if c["reply"] == nil {
		t.Fatal("no reply box")
	}

	// "ok but 1500" approves ₹1,500; the card turns into one to pay.
	st, out = dad.json("POST", fmt.Sprintf("/money-requests/%d/reply", id), map[string]any{"text": "ok but 1500, the rest next month"})
	if st != 200 || out["filed"] != true {
		t.Fatalf("reply: %d %v", st, out)
	}
	req := out["request"].(map[string]any)
	if req["status"] != "approved" || req["amount_paise"].(float64) != 150000 || !strings.Contains(req["upi_link"].(string), "am=1500.00") {
		t.Fatalf("approved: %v", req)
	}
	_, home = dad.json("GET", "/home", nil)
	if hasCardKind(home, "money_request") != nil || hasCardKind(home, "allowance_due") == nil {
		t.Fatalf("dad's cards after approving: %v", home["cards"])
	}
	_, home = riya.json("GET", "/home", nil)
	if c := hasCardKind(home, "money_request_answer"); c == nil || !strings.Contains(c["title"].(string), "approved ₹1,500") {
		t.Fatalf("riya's answer card: %v", home["cards"])
	}

	// Dad's debit to Riya closes it.
	ev := map[string]any{"client_id": "d1", "source": "sms", "sender": "JX-SYNBNK-S", "received_at": time.Now().UTC().Truncate(time.Second),
		"text_redacted": "Rs.1500.00 debited from A/c XX1002 to RIYA SHETH",
		"parsed": map[string]any{"amount_paise": 150000, "direction": "debit", "account_last4": "1002", "account_kind": "bank",
			"counterparty": "RIYA SHETH", "reference": "612345678901"}}
	if st, out := dad.json("POST", "/events", map[string]any{"events": []any{ev}}); st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	runAllow(t, d, hh)
	_, out = riya.json("GET", "/money-requests", nil)
	got := out["requests"].([]any)[0].(map[string]any)
	if got["status"] != "paid" || got["paid_how"] != "upi" || got["decided_by"] != "Dad" {
		t.Fatalf("paid: %v", got)
	}
	_, home = dad.json("GET", "/home", nil)
	if hasCardKind(home, "allowance_due") != nil {
		t.Fatal("pay card still open")
	}

	// A declined request.
	_, out = riya.json("POST", "/money-requests", map[string]any{"amount_paise": 500000, "purpose": "concert", "approver_member_id": dadID})
	id2 := int64(out["id"].(float64))
	if st, out := dad.json("POST", fmt.Sprintf("/money-requests/%d/decline", id2), map[string]any{"note": "not this month"}); st != 200 || out["status"] != "declined" {
		t.Fatalf("decline: %d %v", st, out)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/money-requests/%d/approve", id2), nil); st != 409 {
		t.Fatalf("approve after decline: %d", st)
	}

	// Pocket money: Mom can't set one up that Dad pays; Dad can. It falls due today.
	wd := int(time.Now().In(allow.IST).Weekday())
	if wd == 0 {
		wd = 7
	}
	if st, _ := mom.json("POST", "/allowances", map[string]any{"member_id": riyaID, "payer_member_id": dadID, "amount_paise": 50000, "period": "weekly"}); st != 403 {
		t.Fatalf("mom set dad's allowance: %d", st)
	}
	st, out = dad.json("POST", "/allowances", map[string]any{"member_id": riyaID, "amount_paise": 50000, "period": "weekly", "day": wd,
		"budget_paise": 40000})
	if st != 201 || out["instalment"] != "approved" || out["payer"] != "Dad" {
		t.Fatalf("allowance: %d %v", st, out)
	}
	aid := int64(out["id"].(float64))
	_, home = dad.json("GET", "/home", nil)
	c = hasCardKind(home, "allowance_due")
	if c == nil || !strings.Contains(c["title"].(string), "pocket money is due: ₹500") {
		t.Fatalf("pocket money card: %v", home["cards"])
	}
	var skip string
	for _, x := range c["actions"].([]any) {
		if m := x.(map[string]any); m["label"] == "Skip this time" {
			skip = m["path"].(string)
		}
	}
	if st, out := dad.json("POST", skip, nil); st != 200 || out["status"] != "cancelled" {
		t.Fatalf("skip: %d %v", st, out)
	}
	runAllow(t, d, hh) // skipped stays skipped
	_, out = riya.json("GET", "/allowances", nil)
	al := out["allowances"].([]any)[0].(map[string]any)
	if al["instalment"] != "cancelled" || al["budget_paise"].(float64) != 40000 {
		t.Fatalf("allowance view: %v", al)
	}
	if st, _ := riya.json("PATCH", fmt.Sprintf("/allowances/%d", aid), map[string]any{"amount_paise": 99900}); st != 403 {
		t.Fatalf("riya raised her own allowance: %d", st)
	}
	if st, out := dad.json("PATCH", fmt.Sprintf("/allowances/%d", aid), map[string]any{"status": "paused"}); st != 200 || out["status"] != "paused" {
		t.Fatalf("pause: %d %v", st, out)
	}

	// Budget: Riya spends ₹350 of her ₹400 on herself; she hears at 80%.
	if st, out := dad.json("PATCH", fmt.Sprintf("/allowances/%d", aid), map[string]any{"status": "active"}); st != 200 {
		t.Fatalf("resume: %d %v", st, out)
	}
	ev = map[string]any{"client_id": "r1", "source": "sms", "sender": "JX-SYNBNK-S", "received_at": time.Now().UTC().Truncate(time.Second),
		"text_redacted": "Rs.350.00 debited from A/c XX7781 to CAFE BLUE",
		"parsed": map[string]any{"amount_paise": 35000, "direction": "debit", "account_last4": "7781", "account_kind": "bank",
			"counterparty": "CAFE BLUE", "reference": "612345678999"}}
	st, out = riya.json("POST", "/events", map[string]any{"events": []any{ev}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	pid := int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	if st, out := riya.json("POST", fmt.Sprintf("/proposals/%d/reply", pid), map[string]any{"text": "coffee for me"}); st != 200 {
		t.Fatalf("file: %d %v", st, out)
	}
	runAllow(t, d, hh)
	_, home = riya.json("GET", "/home", nil)
	if c := hasCardKind(home, "allowance_budget"); c == nil || !strings.Contains(c["title"].(string), "₹350 of your ₹400") {
		t.Fatalf("budget card: %v", home["cards"])
	}
}

func runAllow(t *testing.T, d *testdb.DB, hh int64) {
	t.Helper()
	if err := db.InTx(context.Background(), d.Sys, func(tx pgx.Tx) error {
		_, err := allow.Run(context.Background(), tx, hh, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
