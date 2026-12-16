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
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/places"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func kinds(v any) []string {
	var out []string
	for _, k := range v.([]any) {
		out = append(out, k.(string))
	}
	return out
}

func TestSourcesAndLocation(t *testing.T) {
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
	if st, out := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "2210"}); st != 201 {
		t.Fatalf("account: %d %v", st, out)
	}

	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	parsed := map[string]any{"amount_paise": 45000, "direction": "debit", "account_last4": "2210", "account_kind": "bank",
		"reference": "402912345678", "counterparty": "Swiggy", "vpa": "swiggy@icici"}
	sms := map[string]any{"client_id": "sms-1", "source": "sms", "sender": "VM-SYNBNK", "received_at": at,
		"text_redacted": "Rs.450.00 debited from a/c XX2210 to VPA swiggy@icici", "parsed": parsed,
		"location": map[string]any{"lat": 18.53621, "lon": 73.89384, "accuracy_m": 40, "at": at, "area": "Koregaon Park", "city": "Pune", "country": "IN"}}
	notif := map[string]any{"client_id": "n-1", "source": "notification", "sender": "com.phonepe.app", "received_at": at.Add(20 * time.Second),
		"text_redacted": "Paid ₹450 to Swiggy", "parsed": parsed}
	st, out := kairav.json("POST", "/events", map[string]any{"events": []any{sms, notif}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	res := out["results"].([]any)
	pid := int64(res[0].(map[string]any)["proposal_id"].(float64))
	if r := res[1].(map[string]any); r["status"] != "duplicate" || int64(r["proposal_id"].(float64)) != pid {
		t.Fatalf("notification should repeat the SMS: %v", res)
	}

	st, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/sources", pid), nil)
	if st != 200 {
		t.Fatalf("proposal sources: %d %v", st, out)
	}
	srcs := out["sources"].([]any)
	if len(srcs) != 3 {
		t.Fatalf("want sms, notification, location: %v", srcs)
	}
	first := srcs[0].(map[string]any)
	if first["kind"] != "sms" || first["role"] != "created" || first["title"] != "SMS from VM-SYNBNK" {
		t.Fatalf("origin: %v", first)
	}
	if s := srcs[1].(map[string]any); s["kind"] != "notification" || s["role"] != "confirmed" || s["title"] != "Notification from PhonePe" {
		t.Fatalf("confirming: %v", s)
	}
	if s := srcs[2].(map[string]any); s["kind"] != "location" || s["title"] != "Koregaon Park, Pune" {
		t.Fatalf("location: %v", s)
	}
	if p := out["place"].(map[string]any); p["label"] != "Koregaon Park, Pune" || p["from"] != "capture" {
		t.Fatalf("place: %v", out["place"])
	}
	st, out = kairav.json("GET", "/home", nil)
	if card := cardByID(out, fmt.Sprintf("p:%d", pid)); card == nil ||
		fmt.Sprint(kinds(cardTxn(card)["sources"])) != "[sms notification location]" {
		t.Fatalf("card badge: %v", card)
	}
	// Someone else's payment opens read-only (the family is open; Kairav, 2026-12-16).
	if st, out := dad.json("GET", fmt.Sprintf("/proposals/%d/sources", pid), nil); st != 200 || out["read_only"] != true {
		t.Fatalf("dad opens kairav's proposal sources: %d %v", st, out)
	}
	if st, out := kairav.json("GET", fmt.Sprintf("/proposals/%d/sources", pid), nil); st != 200 || out["read_only"] != nil {
		t.Fatalf("kairav's own sources: %d %v", st, out)
	}

	if st, out := kairav.json("GET", fmt.Sprintf("/proposals/%d/page", pid), nil); st != 200 || pageTypes(out) != "payment,people,comments,facts,sources" {
		t.Fatalf("pending page: %d %v", st, out)
	}
	if st, out := dad.json("GET", fmt.Sprintf("/proposals/%d/page", pid), nil); st != 200 || out["read_only"] != true || pageTypes(out) != "text,facts,sources" {
		t.Fatalf("dad opens kairav's page read-only: %d %v", st, out)
	}

	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change", "category": "Expenses:Food:Delivery"}); st != 200 {
		t.Fatalf("answer: %d %v", st, out)
	}
	st, out = kairav.json("GET", "/timeline", nil)
	if st != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("timeline: %d %v", st, out)
	}
	row := out["items"].([]any)[0].(map[string]any)
	if got := fmt.Sprint(kinds(row["sources"])); got != "[sms notification location]" || row["place"] != "Koregaon Park, Pune" {
		t.Fatalf("row badge: %v %v", row["sources"], row["place"])
	}
	entry := int64(row["entry_id"].(float64))
	if st, out := kairav.json("GET", fmt.Sprintf("/txn/%d/page", entry), nil); st != 200 || pageTypes(out) != "payment,plan,people,comments,facts,sources" ||
		int64(out["proposal_id"].(float64)) != pid {
		t.Fatalf("filed page: %d %v", st, out)
	}
	// An obligation this payment closed shows as a link.
	if _, err := d.Sys.Exec(ctx, `WITH o AS (INSERT INTO obligation (household_id, kind, counterparty, status, opened_by, closed_at)
			VALUES ($1, 'subscription', 'Swiggy One', 'closed', 'system', now()) RETURNING id)
		INSERT INTO obligation_match (obligation_id, entry_id, matched_by) SELECT id, $2, 'auto' FROM o`, hh, entry); err != nil {
		t.Fatal(err)
	}
	st, out = kairav.json("GET", fmt.Sprintf("/txn/%d/sources", entry), nil)
	if st != 200 {
		t.Fatalf("entry sources: %d %v", st, out)
	}
	if links := out["links"].([]any); len(links) != 1 || links[0].(map[string]any)["title"] != "Subscription: Swiggy One" {
		t.Fatalf("links: %v", out["links"])
	}
	if st != 200 || len(out["sources"].([]any)) != 3 || out["amount_paise"].(float64) != -45000 || len(out["entries"].([]any)) == 0 {
		t.Fatalf("entry sources: %d %v", st, out)
	}
	facts := map[string]map[string]any{}
	for _, f := range out["facts"].([]any) {
		m := f.(map[string]any)
		facts[m["label"].(string)] = m
	}
	if facts["Category"]["value"] != "Food · Delivery" || facts["Category"]["from"] != "you" ||
		facts["Account"]["from"] != "sms" || facts["Place"]["from"] != "location" {
		t.Fatalf("facts: %v", out["facts"])
	}
	// Dad can open Kairav's private payment to look at, but it stays off his History unless he asks
	// for the family's, and he can't change it.
	if st, out := dad.json("GET", fmt.Sprintf("/txn/%d/sources", entry), nil); st != 200 || out["read_only"] != true {
		t.Fatalf("dad opens kairav's entry sources: %d %v", st, out)
	}
	if st, out := dad.json("GET", fmt.Sprintf("/txn/%d/page", entry), nil); st != 200 || pageTypes(out) != "text,facts,sources" ||
		!strings.Contains(fmt.Sprint(out["blocks"]), "This is Kairav's payment") || out["amount_paise"] != nil {
		t.Fatalf("dad's read-only page: %d %v", st, out)
	}
	if st, out := dad.json("GET", "/timeline", nil); st != 200 || len(out["items"].([]any)) != 0 {
		t.Fatalf("dad's own History shows kairav's payment: %d %v", st, out)
	}
	if st, out := dad.json("GET", "/timeline?family=1", nil); st != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("dad's Family History: %d %v", st, out)
	}
	if st, _ := dad.json("POST", fmt.Sprintf("/txn/%d/comments", entry), map[string]any{"text": "nice"}); st != 404 {
		t.Fatalf("dad comments on kairav's private payment: %d", st)
	}
	if st, _ := dad.json("GET", fmt.Sprintf("/txn/%d/comments", entry), nil); st != 404 {
		t.Fatalf("dad reads comments outside the page: %d", st)
	}

	// A payment captured without a fix gets the payer's fix near its time.
	at2 := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	sms2 := map[string]any{"client_id": "sms-2", "source": "sms", "sender": "VM-SYNBNK", "received_at": at2,
		"text_redacted": "Rs.120.00 debited from a/c XX2210 to VPA cafe@upi",
		"parsed": map[string]any{"amount_paise": 12000, "direction": "debit", "account_last4": "2210", "account_kind": "bank",
			"reference": "402912345679", "counterparty": "Cafe", "vpa": "cafe@upi"}}
	st, out = kairav.json("POST", "/events", map[string]any{"events": []any{sms2}})
	if st != 200 {
		t.Fatalf("events: %d %v", st, out)
	}
	pid2 := int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	fixes := []any{
		map[string]any{"lat": 15.55012, "lon": 73.75321, "accuracy_m": 30, "at": at2.Add(-3 * time.Minute), "area": "Calangute", "city": "Goa"},
		map[string]any{"lat": 15.55013, "lon": 73.75322, "accuracy_m": 30, "at": at2.Add(-3 * time.Minute)}, // same instant: kept once
	}
	if st, out := kairav.json("POST", "/locations", map[string]any{"fixes": fixes}); st != 200 || out["stored"].(float64) != 1 {
		t.Fatalf("locations: %d %v", st, out)
	}
	if st, _ := kairav.json("POST", "/locations", map[string]any{"fixes": []any{map[string]any{"lat": 200, "lon": 1, "at": at2}}}); st != 400 {
		t.Fatalf("bad fix accepted: %d", st)
	}
	n, err := places.Enrich(ctx, d.Sys, hh, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("enrich: %d %v", n, err)
	}
	_, out = kairav.json("GET", fmt.Sprintf("/proposals/%d/sources", pid2), nil)
	if p, _ := out["place"].(map[string]any); p == nil || p["label"] != "Calangute, Goa" || p["from"] != "nearby" {
		t.Fatalf("nearby place: %v", out["place"])
	}
	// A second fix a few metres away falls in the same place.
	var places_ int
	d.Sys.QueryRow(ctx, `SELECT count(*) FROM place WHERE household_id = $1`, hh).Scan(&places_)
	if places_ != 2 {
		t.Fatalf("places: %d", places_)
	}
	if n, err := places.Purge(ctx, d.Sys, hh, time.Now().AddDate(0, 0, places.KeepDays+1)); err != nil || n != 2 {
		t.Fatalf("purge: %d %v", n, err)
	}
}

func pageTypes(out map[string]any) string {
	var ts []string
	bs, _ := out["blocks"].([]any)
	for _, b := range bs {
		ts = append(ts, fmt.Sprint(b.(map[string]any)["type"]))
	}
	return strings.Join(ts, ",")
}
