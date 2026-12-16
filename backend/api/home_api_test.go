package api_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func cardByID(out map[string]any, id string) map[string]any {
	cards, _ := out["cards"].([]any)
	for _, c := range cards {
		m := c.(map[string]any)
		if m["id"] == id {
			return m
		}
	}
	return nil
}

func TestHomeAPI(t *testing.T) {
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
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	if st, _ := (&phone{t: t, srv: srv}).json("GET", "/home", nil); st != 401 {
		t.Fatalf("unsigned: %d", st)
	}
	if st, out := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"}); st != 201 {
		t.Fatalf("account: %d %v", st, out)
	}

	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	ev := map[string]any{"client_id": "sms-1", "source": "sms", "sender": "VM-SYNBNK", "received_at": at,
		"text_redacted": "Rs.450.00 debited from a/c XX2210 to VPA swiggy@icici",
		"parsed": map[string]any{"amount_paise": 45000, "direction": "debit", "account_last4": "2210", "account_kind": "bank",
			"reference": "402912345678", "counterparty": "Swiggy", "vpa": "swiggy@icici"}}
	st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	pid := int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))

	st, out = kairav.json("GET", "/home", nil)
	if st != 200 {
		t.Fatalf("home: %d %v", st, out)
	}
	card := cardByID(out, fmt.Sprintf("p:%d", pid))
	if card == nil || card["title"] != "₹450 at Swiggy" || card["tag"] != "New spend" {
		t.Fatalf("proposal card: %v", out["cards"])
	}
	labels := map[string]map[string]any{}
	for _, a := range card["actions"].([]any) {
		m := a.(map[string]any)
		labels[m["label"].(string)] = m
	}
	if labels["Change"]["type"] != "change" || int64(labels["Change"]["proposal_id"].(float64)) != pid ||
		labels["Not a payment"]["path"] != "/answers" {
		t.Fatalf("actions: %v", card["actions"])
	}
	glance := map[string]map[string]any{}
	for _, g := range out["glance"].([]any) {
		m := g.(map[string]any)
		glance[m["key"].(string)] = m
	}
	if glance["month"] == nil || glance["people"] == nil || glance["people"]["note"] != "all square" {
		t.Fatalf("glance: %v", out["glance"])
	}
	// Dad isn't asked about Kairav's payment.
	if _, out := dad.json("GET", "/home", nil); cardByID(out, fmt.Sprintf("p:%d", pid)) != nil {
		t.Fatalf("dad sees kairav's card: %v", out)
	}

	// Every card says why it is where it is.
	if c := cardByID(out, fmt.Sprintf("p:%d", pid)); c == nil || c["why"] == nil || c["why"] == "" || c["fixed"] == true {
		t.Fatalf("ranked card: %v", c)
	}
	// Card events: a snooze holds on the server (home leaves the card out), a resend is kept once,
	// and a bad event is refused.
	cid := fmt.Sprintf("p:%d", pid)
	until := time.Now().Add(3 * time.Hour).UTC()
	evs := []any{map[string]any{"client_id": "c1", "card_id": cid, "card_kind": "proposal", "event": "shown", "at": at},
		map[string]any{"client_id": "c2", "card_id": cid, "card_kind": "proposal", "event": "snooze", "until": until, "ms_to_act": 4200, "at": at}}
	if st, out := kairav.json("POST", "/cards/events", map[string]any{"events": evs}); st != 200 || out["recorded"].(float64) != 2 {
		t.Fatalf("card events: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/cards/events", map[string]any{"events": evs}); st != 200 || out["recorded"].(float64) != 0 {
		t.Fatalf("resent card events: %d %v", st, out)
	}
	if _, out := kairav.json("GET", "/home", nil); cardByID(out, cid) != nil {
		t.Fatalf("snoozed card still shown: %v", out["cards"])
	}
	if st, _ := kairav.json("POST", "/cards/events", map[string]any{"events": []any{map[string]any{"client_id": "c3", "card_id": cid, "event": "snooze", "at": at}}}); st != 400 {
		t.Fatalf("snooze without until: %d", st)
	}

	// Answer it the way the phone runs a "call" action, then it's in History and not on the home screen.
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change", "category": "Expenses:Food:Groceries"}); st != 200 {
		t.Fatalf("answer: %d %v", st, out)
	}
	if _, out := kairav.json("GET", "/home", nil); cardByID(out, fmt.Sprintf("p:%d", pid)) != nil {
		t.Fatalf("answered card still shown: %v", out["cards"])
	}
	st, out = kairav.json("GET", "/timeline", nil)
	items, _ := out["items"].([]any)
	if st != 200 || len(items) != 1 {
		t.Fatalf("timeline: %d %v", st, out)
	}
	row := items[0].(map[string]any)
	if row["kind"] != "spend" || row["amount_paise"].(float64) != -45000 || row["category"] != "Food · Groceries" ||
		row["name"] != "Swiggy" || row["my_share_paise"].(float64) != 45000 || row["paid_by_me_paise"].(float64) != 45000 ||
		row["key"] != fmt.Sprintf("e%d", int64(row["entry_id"].(float64))) {
		t.Fatalf("row: %v", row)
	}
	if _, out := kairav.json("GET", "/timeline?q=groceries", nil); len(out["items"].([]any)) != 1 {
		t.Fatalf("search by category: %v", out)
	}
	if _, out := kairav.json("GET", "/timeline?kind=income", nil); len(out["items"].([]any)) != 0 {
		t.Fatalf("kind filter: %v", out)
	}
	if st, out := kairav.json("GET", "/timeline", nil); st != 200 || len(out["days"].(map[string]any)) != 1 {
		t.Fatalf("days: %v", out)
	}
	if _, out := kairav.json("GET", "/timeline?q=petrol", nil); len(out["items"].([]any)) != 0 {
		t.Fatalf("search miss: %v", out)
	}
	if _, out := dad.json("GET", "/timeline", nil); len(out["items"].([]any)) != 0 {
		t.Fatalf("dad sees kairav's private account: %v", out)
	}
	if st, _ := kairav.json("GET", "/timeline?cursor=3-12-2026", nil); st != 400 {
		t.Fatalf("bad date: %d", st)
	}

	// The weekly review counts it; Dad's private view doesn't.
	st, out = kairav.json("GET", "/review/week", nil)
	if st != 200 || out["spent_paise"].(float64) != 45000 || out["payments"].(float64) != 1 || len(out["biggest"].([]any)) != 1 {
		t.Fatalf("review: %d %v", st, out)
	}
	if cats := out["categories"].([]any); len(cats) != 1 || cats[0].(map[string]any)["name"] != "Food · Groceries" {
		t.Fatalf("review categories: %v", out["categories"])
	}
	soon := time.Now().AddDate(0, 0, 3).Format("2006-01-02")
	if st, out := dad.json("POST", "/deadlines", map[string]any{"kind": "puc", "title": "Car PUC", "due_on": soon}); st != 201 {
		t.Fatalf("deadline: %d %v", st, out)
	}
	if st, out := dad.json("POST", "/obligations", map[string]any{"kind": "refund", "title": "Flipkart refund", "counterparty": "Flipkart",
		"expected_paise": 99900, "due_by": soon}); st != 201 {
		t.Fatalf("obligation: %d %v", st, out)
	}
	_, out = kairav.json("GET", "/review/week", nil)
	if due := out["due"].([]any); len(due) != 1 || due[0].(map[string]any)["title"] != "Car PUC" || due[0].(map[string]any)["who"] != "Dad" {
		t.Fatalf("kairav's due: %v", out["due"])
	}
	_, out = dad.json("GET", "/review/week", nil)
	if due := out["due"].([]any); len(due) != 2 || due[1].(map[string]any)["incoming"] != true {
		t.Fatalf("dad's due: %v", out["due"])
	}
	if _, out := dad.json("GET", "/review/week", nil); out["spent_paise"].(float64) != 0 {
		t.Fatalf("dad's review: %v", out)
	}
	// Each Coming up row opens its detail; Dad's own refund is his alone.
	var dadRef, kidRef string
	for _, it := range out["due"].([]any) {
		m := it.(map[string]any)
		if m["kind"] == "refund" {
			dadRef = m["ref"].(string)
		} else {
			kidRef = m["ref"].(string)
		}
	}
	if st, out := dad.json("GET", "/due/"+dadRef, nil); st != 200 || out["title"] != "Flipkart refund" || out["incoming"] != true ||
		out["can_cancel"] != true || out["status"] != "open" {
		t.Fatalf("dad's refund detail: %d %v", st, out)
	}
	if st, _ := kairav.json("GET", "/due/"+dadRef, nil); st != 404 {
		t.Fatalf("kairav reads dad's refund: %d", st)
	}
	if st, out := kairav.json("GET", "/due/"+kidRef, nil); st != 200 || out["title"] != "Car PUC" || out["page"] != "bills" {
		t.Fatalf("deadline detail: %d %v", st, out)
	}
	if st, _ := kairav.json("GET", "/due/nothing/1", nil); st != 404 {
		t.Fatalf("unknown due kind: %d", st)
	}
	// A refund email with no failure notice: the detail finds the Swiggy payment it likely refunds.
	today := time.Now().Format("2006-01-02")
	st, created := kairav.json("POST", "/obligations", map[string]any{"kind": "refund", "title": "Refund from Swiggy: ₹450",
		"counterparty": "Swiggy", "expected_paise": 45000, "due_from": today, "due_by": soon})
	if st != 201 {
		t.Fatalf("swiggy refund: %d %v", st, created)
	}
	st, det := kairav.json("GET", fmt.Sprintf("/due/obligation/%d", int64(created["id"].(float64))), nil)
	pays, _ := det["payments"].([]any)
	if st != 200 || len(pays) != 1 || pays[0].(map[string]any)["title"] != "The payment it likely refunds" ||
		len(pays[0].(map[string]any)["rows"].([]any)) != 1 {
		t.Fatalf("swiggy refund detail: %d %v", st, det)
	}
	// An answer's citations come back as the same rows, only to who may see them.
	entryID := int64(row["entry_id"].(float64))
	for who, want := range map[int64]int{kid0(t, d, hh, dadID): 1, dadID: 0} {
		if err := db.AsMember(ctx, d.App, hh, who, func(tx pgx.Tx) error {
			got, err := home.Entries(ctx, tx, []int64{entryID, entryID, 999999})
			if err == nil && len(got) != want {
				t.Errorf("entries as %d: %v", who, got)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Inbox items become cards; "Got it" dismisses only the member's own.
	var kid int64
	var deadline, settleUp int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT id FROM member WHERE household_id = $1 AND id <> $2`, hh, dadID).Scan(&kid); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO inbox_item (household_id, member_id, kind, dedupe_key, title)
			VALUES ($1, $2, 'deadline_due', 'd1', 'Car insurance renews on 9 Dec') RETURNING id`, hh, kid).Scan(&deadline); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO inbox_item (household_id, member_id, kind, dedupe_key, title, payload)
			VALUES ($1, $2, 'settle_up', 's1', 'Pay Dad ₹2,150 to settle up',
			        '{"vpa":"dad@okbank","creditor_name":"Dad","amount_paise":215000}') RETURNING id`, hh, kid).Scan(&settleUp)
	}); err != nil {
		t.Fatal(err)
	}
	_, out = kairav.json("GET", "/home", nil)
	dl := cardByID(out, fmt.Sprintf("i:%d", deadline))
	su := cardByID(out, fmt.Sprintf("i:%d", settleUp))
	if dl == nil || dl["tag"] != "Deadline" || su == nil {
		t.Fatalf("inbox cards: %v", out["cards"])
	}
	pay := su["actions"].([]any)[0].(map[string]any)
	if pay["type"] != "pay" || pay["vpa"] != "dad@okbank" || pay["amount_paise"].(float64) != 215000 || pay["label"] != "Pay ₹2,150" {
		t.Fatalf("pay action: %v", pay)
	}
	got := dl["actions"].([]any)[0].(map[string]any)
	path := got["path"].(string)
	if st, _ := dad.json("POST", path, nil); st != 404 {
		t.Fatalf("dad dismissing kairav's item: %d", st)
	}
	if st, out := kairav.json(got["method"].(string), path, nil); st != 200 || out["status"] != "dismissed" {
		t.Fatalf("dismiss: %d %v", st, out)
	}
	if _, out := kairav.json("GET", "/home", nil); cardByID(out, fmt.Sprintf("i:%d", deadline)) != nil {
		t.Fatalf("dismissed card still shown")
	}
}

func kid0(t *testing.T, d *testdb.DB, hh, dad int64) int64 {
	var id int64
	if err := d.Sys.QueryRow(context.Background(), `SELECT id FROM member WHERE household_id = $1 AND id <> $2`, hh, dad).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// cardTxn is a card's payment block's txn, nil when it has none.
func cardTxn(card map[string]any) map[string]any {
	bs, _ := card["blocks"].([]any)
	for _, b := range bs {
		if m, _ := b.(map[string]any); m["type"] == "payment" {
			t, _ := m["txn"].(map[string]any)
			return t
		}
	}
	return nil
}

// cardText is a card's text blocks, joined.
func cardText(card map[string]any) string {
	var out []string
	bs, _ := card["blocks"].([]any)
	for _, b := range bs {
		if m, _ := b.(map[string]any); m["type"] == "text" {
			out = append(out, fmt.Sprint(m["text"]))
		}
	}
	return strings.Join(out, "\n")
}
