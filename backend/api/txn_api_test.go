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

// Comments on a payment (before and after it is filed), and a split that asks who it was split
// with, offering the member's Splitwise groups and friends.
func TestCommentsAndSplitGroup(t *testing.T) {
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
	var kid int64
	if err := d.Sys.QueryRow(ctx, `SELECT id FROM member WHERE household_id = $1 AND display_name = 'Kairav'`, hh).Scan(&kid); err != nil {
		t.Fatal(err)
	}
	// Kairav's Splitwise groups and friends, as a sync would have kept them.
	if _, err := d.Sys.Exec(ctx, `INSERT INTO splitwise_contact (member_id, household_id, kind, splitwise_id, name, people) VALUES
		($1, $2, 'group', 77, 'Goa trip', '{Priya,Rohan}'), ($1, $2, 'friend', 200, 'Priya', '{}'), ($1, $2, 'friend', 300, 'Rohan', '{}')`, kid, hh); err != nil {
		t.Fatal(err)
	}

	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	ev := map[string]any{"client_id": "c1", "source": "sms", "sender": "JX-HDFCBK-S", "received_at": at,
		"text_redacted": "Txn Rs.1200.00 On HDFC Bank Card 4250 At BARBEQUE NATION",
		"parsed": map[string]any{"amount_paise": 120000, "direction": "debit", "account_last4": "4250", "account_kind": "card",
			"counterparty": "BARBEQUE NATION", "reference": "Rc1"}}
	st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	pid := int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))

	// A comment on the card before it is filed; Dad can't see Kairav's card.
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/comments", pid), map[string]any{"text": "  team dinner  "}); st != 201 || out["body"] != "team dinner" || out["author"] != "Kairav" {
		t.Fatalf("comment: %d %v", st, out)
	}
	if st, _ := kairav.json("POST", fmt.Sprintf("/proposals/%d/comments", pid), map[string]any{"text": "   "}); st != 400 {
		t.Fatalf("blank comment: %d", st)
	}
	if st, _ := dad.json("GET", fmt.Sprintf("/proposals/%d/comments", pid), nil); st != 404 {
		t.Fatalf("dad read kairav's comments: %d", st)
	}

	// The card offers the group first, then people.
	st, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/card", pid), nil)
	opts, _ := out["split_options"].([]any)
	if st != 200 || len(opts) < 3 || opts[0].(map[string]any)["key"] != "group:77" || opts[0].(map[string]any)["label"] != "Goa trip (Priya, Rohan)" ||
		opts[1].(map[string]any)["key"] != "person:Dad" {
		t.Fatalf("split options: %d %v", st, out)
	}
	// Split, in the group.
	st, out = kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change", "category": "Expenses:Food:Dining",
		"spent_for": "shared", "split_group_id": 77})
	if st != 200 {
		t.Fatalf("answer: %d %v", st, out)
	}
	_, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/card", pid), nil)
	if out["split_group"] != "Goa trip" || int64(out["split_group_id"].(float64)) != 77 || len(out["split_with"].([]any)) != 2 || out["for"] != "shared" {
		t.Fatalf("card after split: %v", out)
	}
	if st, _ := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "confirm", "split_group_id": 99}); st == 200 {
		t.Fatal("someone else's group was accepted")
	}

	// Filed: the comment is on the transaction; another one goes on its entry.
	_, out = kairav.json("GET", "/timeline", nil)
	row := out["items"].([]any)[0].(map[string]any)
	entry := int64(row["entry_id"].(float64))
	if row["comments"].(float64) != 1 {
		t.Fatalf("timeline row: %v", row)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/txn/%d/comments", entry), map[string]any{"text": "Priya paid me back in cash"}); st != 201 {
		t.Fatalf("entry comment: %d %v", st, out)
	}
	st, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/comments", pid), nil)
	list := out["comments"].([]any)
	if st != 200 || len(list) != 2 || list[0].(map[string]any)["body"] != "team dinner" || list[1].(map[string]any)["mine"] != true {
		t.Fatalf("comments: %d %v", st, out)
	}
	cid := int64(list[1].(map[string]any)["id"].(float64))
	if st, _ := dad.json("DELETE", fmt.Sprintf("/comments/%d", cid), nil); st != 403 {
		t.Fatalf("dad deleted kairav's comment: %d", st)
	}
	if st, _ := kairav.json("DELETE", fmt.Sprintf("/comments/%d", cid), nil); st != 200 {
		t.Fatalf("delete: %d", st)
	}
	_, out = kairav.json("GET", fmt.Sprintf("/txn/%d", entry), nil)
	if out["comments"].(float64) != 1 || out["splitwise"] != false || out["can_categorise"] != false || int64(out["proposal_id"].(float64)) != pid {
		t.Fatalf("txn view: %v", out)
	}
	// Only a Splitwise expense is filed through /txn/{id}/category.
	if st, _ := kairav.json("POST", fmt.Sprintf("/txn/%d/category", entry), map[string]any{"category": "Expenses:Food:Dining"}); st != 400 {
		t.Fatalf("category on a captured payment: %d", st)
	}
}
