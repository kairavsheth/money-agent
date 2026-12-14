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

// Kairav invites his dad Nitin. "Dad" then means Nitin in Kairav's words, and Nitin is asked who
// Kairav is to him with the worked-out answer as chips. "Dad spent it" hands a payment to Nitin.
func TestFamilyRelations(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, kID int64
	var kCode, nCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, kID, err = household.Create(ctx, tx, "Sheth", "Kairav Sheth"); err != nil {
			return err
		}
		if kCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &kID}); err != nil {
			return err
		}
		if _, err = household.CreateInvite(ctx, tx, hh, &kID, household.InviteRequest{DisplayName: "X", Relation: "martian"}); err == nil {
			return fmt.Errorf("unknown relation accepted")
		}
		nCode, err = household.CreateInvite(ctx, tx, hh, &kID, household.InviteRequest{DisplayName: "Nitin Sheth", Relation: "papa"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}).Handler())
	defer srv.Close()
	kairav := register(t, srv, kCode)
	nitin := register(t, srv, nCode)

	st, fam := kairav.json("GET", "/family", nil)
	if st != 200 {
		t.Fatalf("family: %d %v", st, fam)
	}
	var nID int64
	for _, m := range fam["members"].([]any) {
		if mm := m.(map[string]any); mm["name"] == "Nitin Sheth" {
			nID = int64(mm["id"].(float64))
			if mm["relation"] != "dad" || mm["set_by"] != "member" || mm["their_relation"] != "child" {
				t.Fatalf("Kairav's view of Nitin: %v", mm)
			}
		}
	}
	if nID == 0 || fam["is_admin"] != true {
		t.Fatalf("family: %v", fam)
	}

	// Kairav has placed everyone; Nitin is asked, with son and daughter as the likely answers.
	_, out := kairav.json("GET", "/home", nil)
	if c := cardByID(out, fmt.Sprintf("kin:%d", nID)); c != nil {
		t.Fatalf("Kairav asked about Nitin: %v", c)
	}
	_, out = nitin.json("GET", "/home", nil)
	c := cardByID(out, fmt.Sprintf("kin:%d", kID))
	if c == nil || c["title"] != "Who is Kairav Sheth to you?" {
		t.Fatalf("Nitin's relation card: %v", out["cards"])
	}
	acts := c["actions"].([]any)
	if acts[0].(map[string]any)["label"] != "Son" || acts[1].(map[string]any)["label"] != "Daughter" {
		t.Fatalf("chips: %v", acts)
	}
	if st, out := nitin.json("POST", fmt.Sprintf("/family/members/%d/reply", kID), map[string]any{"text": "he is my son, I call him Kaku"}); st != 200 ||
		out["filed"] != true || !strings.Contains(out["done"].(string), "son") {
		t.Fatalf("relation reply: %d %v", st, out)
	}
	_, out = nitin.json("GET", "/home", nil)
	if c := cardByID(out, fmt.Sprintf("kin:%d", kID)); c != nil {
		t.Fatalf("still asked: %v", c)
	}
	if st, out := nitin.json("PUT", fmt.Sprintf("/family/members/%d/nicknames", nID), map[string]any{"nicknames": []string{"Nitinbhai"}}); st != 200 {
		t.Fatalf("nicknames: %d %v", st, out)
	}
	if st, _ := nitin.json("PUT", fmt.Sprintf("/family/members/%d/relation", nID), map[string]any{"relation": "dad", "for_member_id": kID}); st != 403 {
		t.Fatalf("non-admin set someone else's side: %d", st)
	}

	// A payment on Kairav's phone: chips say "For Dad", and "dad spent it" hands it to Nitin.
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	ev := map[string]any{"client_id": "k1", "source": "sms", "sender": "JX-HDFCBK-S", "received_at": at,
		"text_redacted": "Txn Rs.800.00 On HDFC Bank Card 4250 At CROMA",
		"parsed": map[string]any{"amount_paise": 80000, "direction": "debit", "account_last4": "4250", "account_kind": "card",
			"counterparty": "CROMA", "reference": "Rk1"}}
	st, out = kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	pid := int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	_, out = kairav.json("GET", "/home", nil)
	txn := cardTxn(cardByID(out, fmt.Sprintf("p:%d", pid)))
	forDad := false
	for _, o := range txn["for_options"].([]any) {
		if o.(map[string]any)["label"] == "For Dad" {
			forDad = true
		}
	}
	if !forDad {
		t.Fatalf("for options: %v", txn["for_options"])
	}
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/say", pid), map[string]any{"text": "bought for papa"})
	if st != 200 || out["for"] != fmt.Sprintf("member:%d", nID) {
		t.Fatalf("say for papa: %d %v", st, out)
	}
	st, out = kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", pid), map[string]any{"text": "Dad spent it"})
	if st != 200 || out["filed"] != true || !strings.Contains(out["done"].(string), "Nitin Sheth (Dad)") {
		t.Fatalf("dad spent it: %d %v", st, out)
	}
	_, out = nitin.json("GET", "/home", nil)
	if cardByID(out, fmt.Sprintf("p:%d", pid)) == nil {
		t.Fatalf("Nitin not asked about the payment: %v", out["cards"])
	}
	_, out = kairav.json("GET", "/home", nil)
	if cardByID(out, fmt.Sprintf("p:%d", pid)) != nil {
		t.Fatalf("Kairav still asked")
	}
	var by int64
	if err := d.Sys.QueryRow(ctx, `SELECT spent_by_member_id FROM txn_proposal WHERE id = $1`, pid).Scan(&by); err != nil || by != nID {
		t.Fatalf("spent by: %d %v", by, err)
	}
}
