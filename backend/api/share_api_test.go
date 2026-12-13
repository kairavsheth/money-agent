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
	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/orders"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func cardFor(out map[string]any, id string) map[string]any {
	cards, _ := out["cards"].([]any)
	for _, c := range cards {
		m := c.(map[string]any)
		if m["id"] == id {
			return m
		}
	}
	return nil
}

func hasCardKind(out map[string]any, kind string) map[string]any {
	cards, _ := out["cards"].([]any)
	for _, c := range cards {
		m := c.(map[string]any)
		if m["kind"] == kind {
			return m
		}
	}
	return nil
}

// "Ask Dad" about one payment, and the order email in Dad's mailbox matched to Kairav's card
// payment: both share the payment with Dad, who sees it, comments and files it; Kairav hears back.
func TestSharedPayments(t *testing.T) {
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
	spend := func(ref string, paise int64, payee string, at time.Time) int64 {
		t.Helper()
		ev := map[string]any{"client_id": ref, "source": "sms", "sender": "JX-HDFCBK-S", "received_at": at,
			"text_redacted": fmt.Sprintf("Txn Rs.%d.00 On HDFC Bank Card 4250 At %s", paise/100, payee),
			"parsed": map[string]any{"amount_paise": paise, "direction": "debit", "account_last4": "4250", "account_kind": "card",
				"counterparty": payee, "reference": ref}}
		st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
		if st != 200 {
			t.Fatalf("events: %d %v", st, out)
		}
		return int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	}
	seesAsDad := func(pid int64) bool {
		t.Helper()
		var n int
		if err := db.AsMember(ctx, d.App, hh, dadID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM txn_proposal WHERE id = $1`, pid).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	pid := spend("Rs1", 120000, "CROMA RETAIL", at)
	if seesAsDad(pid) {
		t.Fatal("dad sees kairav's payment before being asked")
	}
	if st, _ := dad.json("GET", fmt.Sprintf("/proposals/%d/card", pid), nil); st != 404 {
		t.Fatalf("dad read the card: %d", st)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/proposals/%d/ask", pid), map[string]any{"member_id": kid}); st != 404 {
		t.Fatalf("dad asked about a payment he can't see: %d", st)
	}

	// Kairav's card offers "Ask Dad".
	_, out := kairav.json("GET", "/home", nil)
	c := cardFor(out, fmt.Sprintf("p:%d", pid))
	var ask map[string]any
	for _, a := range c["actions"].([]any) {
		if a.(map[string]any)["label"] == "Ask Dad" {
			ask = a.(map[string]any)
		}
	}
	if ask == nil || ask["path"] != fmt.Sprintf("/proposals/%d/ask", pid) {
		t.Fatalf("no Ask Dad on the card: %v", c)
	}
	if st, _ := kairav.json("POST", fmt.Sprintf("/proposals/%d/ask", pid), map[string]any{"member_id": kid}); st != 400 {
		t.Fatalf("asked himself: %d", st)
	}
	st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/ask", pid), map[string]any{"member_id": dadID, "text": "Is this your new phone?"})
	if st != 200 || out["members"].([]any)[0].(map[string]any)["status"] != "pending" {
		t.Fatalf("ask: %d %v", st, out)
	}
	if !seesAsDad(pid) {
		t.Fatal("dad can't see the payment he was asked about")
	}

	// Dad's phone: a card, the question as a comment, the sources.
	_, out = dad.json("GET", "/home", nil)
	c = cardFor(out, fmt.Sprintf("p:%d", pid))
	if c == nil || c["kind"] != "shared_payment" || c["tag"] != "Kairav asks" || !strings.Contains(cardText(c), "Is this your new phone?") {
		t.Fatalf("dad's card: %v", c)
	}
	if st, out := dad.json("GET", fmt.Sprintf("/proposals/%d/comments", pid), nil); st != 200 || len(out["comments"].([]any)) != 1 {
		t.Fatalf("dad's comments: %d %v", st, out)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/proposals/%d/comments", pid), map[string]any{"text": "Yes, for me"}); st != 201 {
		t.Fatalf("dad comment: %d", st)
	}
	if st, _ := dad.json("GET", fmt.Sprintf("/proposals/%d/sources", pid), nil); st != 200 {
		t.Fatalf("dad sources: %d", st)
	}
	// Dad files it, for himself; Kairav hears back.
	st, out = dad.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change", "category": "Expenses:Shopping:Electronics",
		"spent_for": "member", "spent_for_member_id": dadID})
	if st != 200 || out["status"] != "edited" && out["status"] != "confirmed" {
		t.Fatalf("dad's answer: %d %v", st, out)
	}
	_, out = kairav.json("GET", "/home", nil)
	if c := hasCardKind(out, "shared_answer"); c == nil || !strings.Contains(c["title"].(string), "Dad filed ₹1,200 at CROMA RETAIL as Shopping · Electronics") {
		t.Fatalf("kairav's answer card: %v", out["cards"])
	}
	_, out = dad.json("GET", "/home", nil)
	if cardFor(out, fmt.Sprintf("p:%d", pid)) != nil {
		t.Fatal("dad's card stayed after he answered")
	}

	// Asking about a filed payment shows it on Dad's phone again.
	if st, _ := kairav.json("POST", fmt.Sprintf("/proposals/%d/ask", pid), map[string]any{"member_id": dadID}); st != 200 {
		t.Fatalf("ask again: %d", st)
	}
	_, out = dad.json("GET", "/home", nil)
	if c := cardFor(out, fmt.Sprintf("p:%d", pid)); c == nil || c["tag"] != "Kairav asks" {
		t.Fatalf("asked again: %v", out["cards"])
	}

	// Kairav's card paid an order on Dad's Amazon account: the order email is in Dad's mailbox.
	opid := spend("Rs2", 249900, "AMAZON PAY INDIA", at)
	other := spend("Rs3", 249900, "SWIGGY", at.Add(-26*time.Hour)) // same amount, another shop
	var ev int64
	if err := d.Sys.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'gmail', 'g-1', $3, 'auto-confirm@amazon.in', $4, 'x') RETURNING id`, hh, dadID, at,
		"Hello Dad, thanks for your order.\nOrder ID 408-1234567-7654321\nItem Subtotal: ₹2,350.00\nOrder Total: ₹2,499.00").Scan(&ev); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Sys.Exec(ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
		subject, sent_at, object_key, size_bytes, kind) VALUES ($1, $2, $3, 'auto-confirm@amazon.in', 'dad@example.com',
		'Amazon.in <auto-confirm@amazon.in>', 'Your Amazon.in order of 1 item', $4, 'mail/raw/x', 100, 'other')`, ev, hh, dadID, at); err != nil {
		t.Fatal(err)
	}
	stats, err := processOrders(ctx, d, hh)
	if err != nil || stats.Matched != 1 {
		t.Fatalf("orders: %+v %v", stats, err)
	}
	if !seesAsDad(opid) || seesAsDad(other) {
		var dump string
		d.Sys.QueryRow(ctx, `SELECT string_agg(proposal_id||':'||member_id||':'||kind||':'||status, ' ') FROM nudge`).Scan(&dump)
		t.Fatalf("the order shared the wrong payment: %v %v %d %d %s", seesAsDad(opid), seesAsDad(other), opid, other, dump)
	}
	_, out = dad.json("GET", "/home", nil)
	if c := cardFor(out, fmt.Sprintf("p:%d", opid)); c == nil || c["tag"] != "Your order" {
		t.Fatalf("dad's order card: %v", out["cards"])
	}
	st, out = dad.json("GET", fmt.Sprintf("/proposals/%d/sources", opid), nil)
	found := false
	for _, s := range out["sources"].([]any) {
		m := s.(map[string]any)
		if m["kind"] == "email" && m["member"] == "Dad" {
			found = true
		}
	}
	if st != 200 || !found {
		t.Fatalf("order email not among the sources: %d %v", st, out)
	}
	// Kairav sees who else knows about it.
	_, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/asks", opid), nil)
	if m := out["members"].([]any)[0].(map[string]any); m["why"] != "order" || m["status"] != "pending" {
		t.Fatalf("asks: %v", out)
	}
	// An order of the same amount as Kairav's private payment to a friend, from a shop the payee
	// doesn't name: never matched across members on amount alone.
	friend := spend("Rs4", 49900, "RAHUL SHARMA", at.Add(-50*time.Hour))
	var ev2 int64
	if err := d.Sys.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'gmail', 'g-2', $3, 'orders@nykaa.com', 'Order No: 99887766\nOrder Total: ₹499.00', 'y') RETURNING id`,
		hh, dadID, at.Add(-50*time.Hour)).Scan(&ev2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Sys.Exec(ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to, header_from,
		subject, sent_at, object_key, size_bytes, kind) VALUES ($1, $2, $3, 'orders@nykaa.com', 'dad@example.com',
		'Nykaa <orders@nykaa.com>', 'Your Nykaa order', $4, 'mail/raw/y', 100, 'other')`, ev2, hh, dadID, at.Add(-50*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if stats, err := processOrders(ctx, d, hh); err != nil || stats.Read != 1 || stats.Matched != 0 {
		t.Fatalf("amount-only order: %+v %v", stats, err)
	}
	if seesAsDad(friend) {
		t.Fatal("an amount-only match shared kairav's private payment with dad")
	}

	// Running again changes nothing.
	if stats, err := processOrders(ctx, d, hh); err != nil || stats.Read != 0 || stats.Matched != 0 {
		t.Fatalf("second run: %+v %v", stats, err)
	}
}

// processOrders runs what the tick does for order mail: the classifier pass keeps new mail, then
// orders.Process matches it. Read counts the mail the pass kept.
func processOrders(ctx context.Context, d *testdb.DB, hh int64) (orders.Stats, error) {
	var read classify.Result
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		read, err = classify.Run(ctx, tx, hh, time.Now())
		return
	}); err != nil {
		return orders.Stats{}, err
	}
	st, err := orders.Process(ctx, d.Sys, hh, time.Now(), 50)
	st.Read, st.WithTotal = read.Orders.Read, read.Orders.WithTotal
	return st, err
}
