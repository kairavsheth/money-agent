package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// A payment on a card the household hasn't registered: the card files itself by merchant, asks only
// who it was for, can be spoken to, changed after filing, and the new account is checked on its card.
func TestCardActions(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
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
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	sms := func(id string, amount int64, kind string) map[string]any {
		at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		ev := map[string]any{"client_id": id, "source": "sms", "sender": "JX-HDFCBK-S", "received_at": at,
			"text_redacted": "Txn Rs.450.00 On HDFC Bank Card 4250 At SWIGGY",
			"parsed": map[string]any{"amount_paise": amount, "direction": "debit", "account_last4": "4250", "account_kind": kind,
				"counterparty": "SWIGGY", "reference": "R" + id}}
		st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
		if st != 200 {
			t.Fatalf("events: %d %v", st, out)
		}
		return out["results"].([]any)[0].(map[string]any)
	}
	res := sms("s1", 45000, "card")
	pid := int64(res["proposal_id"].(float64))
	if res["suggested"] != "Expenses:Food:Delivery" {
		t.Fatalf("no guess by merchant: %v", res)
	}

	st, out := kairav.json("GET", "/home", nil)
	if st != 200 {
		t.Fatalf("home: %d %v", st, out)
	}
	card := cardByID(out, fmt.Sprintf("p:%d", pid))
	txn, _ := card["txn"].(map[string]any)
	if txn == nil || txn["account"] != "HDFC card ··4250" || txn["category"] != "Expenses:Food:Delivery" || txn["guessed"] != true ||
		txn["question"] != "Who was it for?" || txn["for"] != "me" || txn["merchant"] != "SWIGGY" {
		t.Fatalf("txn: %v", card)
	}
	var acct map[string]any
	for _, c := range out["cards"].([]any) {
		if m := c.(map[string]any); m["kind"] == "registry_prompt" {
			acct = m
		}
	}
	if acct == nil || acct["title"] != "Is the HDFC card ··4250 yours?" {
		t.Fatalf("account card: %v", out["cards"])
	}
	acts := acct["actions"].([]any)
	yes := acts[0].(map[string]any)
	regPath := yes["path"].(string)
	if yes["method"] != "PATCH" || acts[1].(map[string]any)["label"] != "Dad’s" {
		t.Fatalf("account actions: %v", acts)
	}

	// Speak to the card.
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/say", pid), map[string]any{"text": "dinner, split with Rohan and Priya"})
	if st != 200 || out["for"] != "shared" || len(out["split_with"].([]any)) != 2 || out["note"] != "dinner, split with Rohan and Priya" {
		t.Fatalf("say: %d %v", st, out)
	}
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/say", pid), map[string]any{"text": "ice cream for the family"})
	if st != 200 || out["for"] != "family" || out["category"] != "Expenses:Food:Dining" {
		t.Fatalf("say family: %d %v", st, out)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/proposals/%d/say", pid), map[string]any{"text": "mine"}); st != 404 {
		t.Fatalf("dad spoke to kairav's card: %d", st)
	}

	// Save it in one go, then change it after it's filed.
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "confirm", "spent_for": "family",
		"note": "ice cream", "split_with": []string{}}); st != 200 || out["status"] != "confirmed" {
		t.Fatalf("confirm: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change", "category": "Expenses:Food:Dining",
		"note": "after the movie"}); st != 200 || out["status"] != "edited" {
		t.Fatalf("refile: %d %v", st, out)
	}
	st, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/card", pid), nil)
	if st != 200 || out["category"] != "Expenses:Food:Dining" || out["guessed"] == true || out["note"] != "after the movie" || out["for"] != "family" {
		t.Fatalf("card after refile: %d %v", st, out)
	}
	_, out = kairav.json("GET", "/timeline", nil)
	row := out["items"].([]any)[0].(map[string]any)
	if row["category"] != "Food · Dining" || int64(row["proposal_id"].(float64)) != pid || row["account"] != "HDFC-4250" {
		t.Fatalf("timeline: %v", row)
	}

	// Replying in words files it; words that don't say what it was get the question back.
	evDir := func(id, cp, last4 string, amount int64, dir string) int64 {
		at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		e := map[string]any{"client_id": id, "source": "sms", "sender": "AD-ICICIB-S", "received_at": at,
			"text_redacted": "Rs " + id + " " + dir,
			"parsed": map[string]any{"amount_paise": amount, "direction": dir, "account_last4": last4, "account_kind": "bank",
				"counterparty": cp, "reference": "R" + id}}
		_, out := kairav.json("POST", "/events", map[string]any{"events": []any{e}})
		return int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	}
	ev := func(id, cp, last4 string, amount int64) int64 { return evDir(id, cp, last4, amount, "debit") }
	p2 := ev("r1", "MR R SHARMA", "7781", 30000)
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", p2), map[string]any{"text": "hmm"}); st != 200 ||
		out["filed"] != false || out["question"] == nil {
		t.Fatalf("reply without a category: %d %v", st, out)
	}
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", p2), map[string]any{"text": "vegetables for the house"})
	if st != 200 || out["filed"] != true || out["done"] != "Filed as Food · Groceries, for the household" {
		t.Fatalf("reply: %d %v", st, out)
	}
	if st, out := kairav.json("GET", fmt.Sprintf("/proposals/%d/card", p2), nil); st != 200 || out["for"] != "family" || out["status"] != "confirmed" {
		t.Fatalf("after reply: %d %v", st, out)
	}
	p3 := ev("r2", "SOMEONE", "7781", 1000)
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", p3), map[string]any{"text": "ignore this, duplicate"}); st != 200 ||
		out["done"] != "Left out: not a payment" {
		t.Fatalf("not a payment: %d %v", st, out)
	}
	// "Self transfer" is paired with the other account's side, not dropped.
	in := evDir("r3", "KAIRAV", "1492", 2500, "credit")
	outP := ev("r4", "KAIRAV", "7781", 2500)
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", outP), map[string]any{"text": "self transfer to my other account"}); st != 200 ||
		out["done"] != "Marked as a transfer between your own accounts and matched with the other side" {
		t.Fatalf("self transfer: %d %v", st, out)
	}
	var pairs int
	if err := d.Sys.QueryRow(ctx, `SELECT count(*) FROM household_transfer t JOIN txn_proposal p ON p.entry_id = t.in_entry_id WHERE p.id = $1`, in).Scan(&pairs); err != nil || pairs != 1 {
		t.Fatalf("transfer pair: %d %v", pairs, err)
	}
	// A split is kept as names on the payment, for Splitwise matching.
	p5 := ev("r5", "TOIT", "7781", 4000)
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", p5), map[string]any{"text": "dinner, split with Rohan"}); st != 200 || out["filed"] != true {
		t.Fatalf("split reply: %d %v", st, out)
	}
	if _, out := kairav.json("GET", fmt.Sprintf("/proposals/%d/card", p5), nil); len(out["split_with"].([]any)) != 1 || out["for"] != "shared" {
		t.Fatalf("split card: %v", out)
	}
	var icici float64
	_, out = kairav.json("GET", "/accounts", nil)
	for _, a := range out["accounts"].([]any) {
		if m := a.(map[string]any); m["last4"] == "7781" {
			icici = m["id"].(float64)
		}
	}
	// Words never stop tracking an account by themselves.
	if st, out := kairav.json("POST", fmt.Sprintf("/accounts/%d/reply", int64(icici)), map[string]any{"text": "I don't know, maybe Dad's"}); st != 200 ||
		out["filed"] != false || out["done"] == nil {
		t.Fatalf("account not sure: %d %v", st, out)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/accounts/%d/reply", int64(icici)), map[string]any{"text": "not mine"}); st != 200 ||
		out["filed"] != false || out["question"] == nil {
		t.Fatalf("account not mine: %d %v", st, out)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/accounts/%d/reply", int64(icici)), map[string]any{"text": "it's Dad's"}); st != 200 ||
		out["done"] != "Marked as Dad’s" {
		t.Fatalf("account reply: %d %v", st, out)
	}

	// The account: rename and confirm from the card, fix its kind, then "not ours".
	if st, out := kairav.json("PATCH", regPath, map[string]any{"nickname": "Travel card", "verified": true}); st != 200 ||
		out["label"] != "Travel card" || out["verified"] != true {
		t.Fatalf("patch: %d %v", st, out)
	}
	if _, out := kairav.json("GET", "/home", nil); func() bool {
		for _, c := range out["cards"].([]any) {
			if c.(map[string]any)["kind"] != "registry_prompt" {
				continue
			}
			for _, a := range c.(map[string]any)["actions"].([]any) {
				if a.(map[string]any)["path"] == regPath {
					return true
				}
			}
		}
		return false
	}() {
		t.Fatal("account card still shown after confirming")
	}
	if st, out := kairav.json("PATCH", regPath, map[string]any{"kind": "bank"}); st != 200 || out["ledger_account"] != "Assets:Bank:HDFC-4250" {
		t.Fatalf("kind: %d %v", st, out)
	}
	if st, out := kairav.json("PATCH", regPath, map[string]any{"users": []int64{dadID}}); st != 200 || len(out["access"].([]any)) != 1 {
		t.Fatalf("users: %d %v", st, out)
	}
	// A joint account in words: Kairav holds it, Dad manages it.
	if st, out := kairav.json("POST", regPath+"/reply", map[string]any{"text": "Mine, Dad manages it"}); st != 200 ||
		out["done"] != "Marked as yours, Dad manages it" {
		t.Fatalf("manager reply: %d %v", st, out)
	}
	if _, out := kairav.json("GET", "/accounts", nil); func() bool {
		for _, a := range out["accounts"].([]any) {
			m := a.(map[string]any)
			if fmt.Sprint(m["ledger_account"]) != "Assets:Bank:HDFC-4250" {
				continue
			}
			for _, x := range m["access"].([]any) {
				if x := x.(map[string]any); x["role"] == "manager" && int64(x["member_id"].(float64)) == dadID {
					return true
				}
			}
		}
		return false
	}() == false {
		t.Fatal("dad is not the manager")
	}
	if st, out := kairav.json("PATCH", regPath, map[string]any{"managers": []int64{}}); st != 200 || len(out["access"].([]any)) != 1 {
		t.Fatalf("clear managers: %d %v", st, out)
	}
	if st, _ := kairav.json("PATCH", regPath, map[string]any{"last4": "12a4"}); st != 400 {
		t.Fatalf("bad digits: %d", st)
	}
	pending := sms("s1b", 7000, "bank")
	if st, _ := kairav.json("DELETE", regPath, nil); st != 200 {
		t.Fatalf("archive: %d", st)
	}
	hidden := func() bool {
		_, out := kairav.json("GET", "/home", nil)
		for _, c := range out["cards"].([]any) {
			if tx, ok := c.(map[string]any)["txn"].(map[string]any); ok && tx["proposal_id"] == pending["proposal_id"] {
				return false
			}
		}
		return true
	}
	if !hidden() {
		t.Fatal("a pending payment of an archived account is still on the home screen")
	}
	// Undo brings it and its pending payment back; then archive it for good.
	if st, out := kairav.json("POST", regPath+"/restore", nil); st != 200 || out["label"] != "Travel card" || hidden() {
		t.Fatalf("restore: %d %v", st, out)
	}
	if st, _ := kairav.json("DELETE", regPath, nil); st != 200 {
		t.Fatalf("archive again: %d", st)
	}
	if _, out := kairav.json("GET", "/accounts", nil); len(out["accounts"].([]any)) != 2 { // the two ICICI ones
		t.Fatalf("archived account listed: %v", out)
	}
	// (It is a bank account now, after the kind was fixed.)
	if res := sms("s2", 12000, "bank"); res["status"] != "ignored" {
		t.Fatalf("payment on an archived account: %v", res)
	}
	if st, _ := kairav.json("PATCH", regPath, map[string]any{"nickname": "x"}); st != 404 {
		t.Fatalf("patch archived: %d", st)
	}
}
