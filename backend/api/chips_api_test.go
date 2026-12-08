package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// A payee filed the same way three times gets one whole-answer chip; a reply in words on top of
// taps gets the next question, and files once nothing is left to ask.
func TestCardChipsFromHistory(t *testing.T) {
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
	register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	// Above the auto-post cap, so every payment gets a card.
	n := int64(0)
	pay := func(id, cp string) int64 {
		n++
		at := time.Now().Add(-time.Duration(n) * time.Hour).UTC().Truncate(time.Second)
		ev := map[string]any{"client_id": id, "source": "sms", "sender": "AD-ICICIB-S", "received_at": at,
			"text_redacted": "Rs 6000 debited " + id,
			"parsed": map[string]any{"amount_paise": 600000 + n*100, "direction": "debit", "account_last4": "1111", "account_kind": "bank",
				"counterparty": cp, "reference": "R" + id}}
		st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
		if st != 200 {
			t.Fatalf("events: %d %v", st, out)
		}
		return int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	}
	for i := 0; i < 3; i++ {
		pid := pay(fmt.Sprintf("g%d", i), "NATURES BASKET")
		if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change",
			"category": "Expenses:Food:Groceries", "spent_for": "family"}); st != 200 {
			t.Fatalf("file: %d %v", st, out)
		}
	}
	pid := pay("g9", "NATURES BASKET")
	_, out := kairav.json("GET", "/home", nil)
	card := cardByID(out, fmt.Sprintf("p:%d", pid))
	if card == nil {
		t.Fatalf("no card for %d: %v", pid, out["cards"])
	}
	ask, _ := card["txn"].(map[string]any)["ask"].(map[string]any)
	if ask == nil {
		t.Fatalf("no ask: %v", card)
	}
	chips := ask["chips"].([]any)
	if len(chips) != 1 || chips[0].(map[string]any)["label"] != "Yes, Groceries · Household" || ask["question"] != "Same as usual?" {
		t.Fatalf("chips: %v", ask)
	}

	// A new payee: words that only say the split keep it, and ask what it was.
	other := pay("n1", "SOME NEW CAFE")
	st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", other), map[string]any{"text": "split with Dad", "fills": map[string]any{}})
	if st != 200 || out["filed"] == true {
		t.Fatalf("reply: %d %v", st, out)
	}
	fills, _ := out["fills"].(map[string]any)
	next, _ := out["next"].(map[string]any)
	if fills["for"] != "shared" || fills["split"] != "person:Dad" || next["slot"] != "category" {
		t.Fatalf("partial reply: %v", out)
	}
	// The tap on the category, sent with the next words, files it all.
	fills["category"] = "Expenses:Food:Dining"
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", other), map[string]any{"text": "coffee", "fills": fills})
	if st != 200 || out["filed"] != true {
		t.Fatalf("filed: %d %v", st, out)
	}
	st, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/card", other), nil)
	if st != 200 || out["category"] != "Expenses:Food:Dining" || out["for"] != "shared" || len(out["split_with"].([]any)) != 1 {
		t.Fatalf("after: %v", out)
	}

	// Contacts from the phone, with nicknames: a partial name two people share is asked about.
	h := func(c byte) string { return strings.Repeat(string(c), 64) }
	if st, out := kairav.json("POST", "/contacts", map[string]any{"contacts": []any{
		map[string]any{"name": "Rohan Shah", "phone_sha256": h('a')},
		map[string]any{"name": "Rohan Mehta", "phone_sha256": h('b'), "nicknames": []string{"Ronnie"}},
	}}); st != 200 {
		t.Fatalf("contacts: %d %v", st, out)
	}
	third := pay("n2", "ANOTHER CAFE")
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", third), map[string]any{"text": "split with Dad and rohan", "fills": map[string]any{}})
	next, _ = out["next"].(map[string]any)
	if st != 200 || next["question"] != "Which Rohan?" || len(next["chips"].([]any)) != 2 {
		t.Fatalf("which rohan: %d %v", st, out)
	}
	if f := next["chips"].([]any)[0].(map[string]any)["fills"].(map[string]any); !strings.HasPrefix(f["split"].(string), "person:Dad|person:Rohan ") {
		t.Fatalf("choice keeps Dad: %v", f)
	}
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", third), map[string]any{"text": "split with ronnie", "fills": map[string]any{}})
	if fills, _ := out["fills"].(map[string]any); st != 200 || fills["split"] != "person:Rohan Mehta" {
		t.Fatalf("nickname: %d %v", st, out)
	}

	// An uneven split: the shares must add up to the payment, and the card shows them back.
	uneven := pay("u1", "DINNER PLACE")
	amount := int64(600000 + n*100)
	if st, _ := kairav.json("POST", "/answers", map[string]any{"proposal_id": uneven, "action": "change", "category": "Expenses:Food:Dining",
		"spent_for": "shared", "split_with": []string{"Rohan Mehta"}, "split_shares": map[string]int64{"me": 100, "Rohan Mehta": 100}}); st != 400 {
		t.Fatalf("shares that don't add up: %d", st)
	}
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": uneven, "action": "change", "category": "Expenses:Food:Dining",
		"spent_for": "shared", "split_with": []string{"Rohan Mehta"}, "split_shares": map[string]int64{"me": amount - 200000, "Rohan Mehta": 200000}}); st != 200 {
		t.Fatalf("uneven: %d %v", st, out)
	}
	_, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/card", uneven), nil)
	if sh, _ := out["split_shares"].(map[string]any); sh["Rohan Mehta"] != float64(200000) {
		t.Fatalf("shares on the card: %v", out)
	}

	// The ledger's holding accounts are never offered as categories.
	_, out = kairav.json("GET", "/categories", nil)
	for _, c := range out["expense"].([]any) {
		if c == "Expenses:Splitwise:Uncategorized" || c == "Expenses:Uncategorized" {
			t.Fatalf("offered %v", c)
		}
	}
}
