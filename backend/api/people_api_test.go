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
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Money lent to a friend from the bank is filed from its card; the friend's payment back is offered
// as one sure chip; a month later a gentle reminder offers a message to send, "paid in cash" and
// "let it go". A payment and the same amount back are found as a loan. Gifts noted by hand show on
// the next gift card. Loans are private to the member.
func TestPeopleLedgerLoansAndGifts(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, kairavCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		kairavCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}).Handler())
	defer srv.Close()
	dad := register(t, srv, adminCode)
	kairav := register(t, srv, kairavCode)
	if st, out := kairav.json("POST", "/accounts", map[string]any{"kind": "bank", "institution": "Synthetic Bank", "last4": "1111",
		"vpa": "kairav@oksynth"}); st != 201 {
		t.Fatalf("account: %d %v", st, out)
	}

	n := 0
	move := func(dir string, amount int64, cp, vpa, text string, daysAgo int) int64 {
		t.Helper()
		n++
		at := time.Now().Add(-time.Duration(daysAgo)*24*time.Hour - time.Duration(n)*time.Minute).UTC().Truncate(time.Second)
		ev := map[string]any{"client_id": fmt.Sprintf("m%d", n), "source": "sms", "sender": "AD-SYNBNK-S", "received_at": at,
			"text_redacted": text,
			"parsed": map[string]any{"amount_paise": amount, "direction": dir, "account_last4": "1111", "account_kind": "bank",
				"counterparty": cp, "vpa": vpa, "reference": fmt.Sprintf("61234567%04d", n)}}
		st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
		if st != 200 {
			t.Fatalf("events: %d %v", st, out)
		}
		return int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	}
	askOf := func(pid int64) map[string]any {
		t.Helper()
		_, out := kairav.json("GET", "/home", nil)
		card := cardByID(out, fmt.Sprintf("p:%d", pid))
		if card == nil {
			t.Fatalf("no card for %d: %v", pid, out["cards"])
		}
		return cardTxn(card)["ask"].(map[string]any)
	}
	ledger := func(p *phone) []any {
		t.Helper()
		st, out := p.json("GET", "/people/ledger", nil)
		if st != 200 {
			t.Fatalf("ledger: %d %v", st, out)
		}
		return out["people"].([]any)
	}
	lentKey := "Assets:Loans:Kairav:Ravi-Kumar"

	// ₹5,000 to Ravi: a person, so the category step offers the loan and the gift.
	out1 := move("debit", 500000, "RAVI KUMAR", "ravi.k@oksynth", "Rs 5000 debited from A/c XX1111 to RAVI KUMAR", 40)
	ask := askOf(out1)
	var step map[string]any
	for _, s := range ask["steps"].([]any) {
		if s.(map[string]any)["slot"] == "category" {
			step = s.(map[string]any)
			break
		}
	}
	chips := step["chips"].([]any)
	if c := chips[0].(map[string]any); c["label"] != "Lent to Ravi" || c["fills"].(map[string]any)["category"] != lentKey {
		t.Fatalf("category step: %v", chips)
	}
	// Someone else's loan account is refused.
	if st, _ := kairav.json("POST", "/answers", map[string]any{"proposal_id": out1, "action": "change",
		"category": "Assets:Loans:Dad:Ravi-Kumar"}); st != 400 {
		t.Fatalf("dad's loan account: %d", st)
	}
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": out1, "action": "change", "category": lentKey,
		"spent_for": "member"}); st != 200 {
		t.Fatalf("file loan: %d %v", st, out)
	}
	list := ledger(kairav)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "Ravi Kumar" || list[0].(map[string]any)["lent_paise"] != float64(500000) {
		t.Fatalf("ledger after lending: %v", list)
	}
	// Dad sees none of it.
	if l := ledger(dad); len(l) != 0 {
		t.Fatalf("dad sees kairav's loans: %v", l)
	}

	// Ravi sends ₹2,000 back: one sure chip.
	back := move("credit", 200000, "RAVI KUMAR", "ravi.k@oksynth", "Rs 2000 credited to A/c XX1111 from RAVI KUMAR", 30)
	ask = askOf(back)
	chips = ask["chips"].([]any)
	if len(chips) != 1 || chips[0].(map[string]any)["label"] != "Yes, Ravi paid back" || ask["question"] != "Ravi paying you back?" ||
		!strings.Contains(ask["note"].(string), "₹5,000") {
		t.Fatalf("repayment chips: %v", ask)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", back), map[string]any{"text": "x",
		"fills": chips[0].(map[string]any)["fills"]}); st != 200 || out["filed"] != true {
		t.Fatalf("file repayment: %d %v", st, out)
	}
	if p := ledger(kairav)[0].(map[string]any); p["lent_paise"] != float64(300000) {
		t.Fatalf("after repayment: %v", p)
	}
	// The loan account's balance is the ledger's.
	var bal int64
	if err := d.Sys.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0) FROM posting p JOIN account a ON a.id = p.account_id
		WHERE a.name = $1`, lentKey).Scan(&bal); err != nil || bal != 300000 {
		t.Fatalf("loan account balance %d: %v", bal, err)
	}

	// A month after lending: a gentle reminder with a message to send.
	runPeople(t, d, hh, time.Now())
	_, home := kairav.json("GET", "/home", nil)
	rem := hasCardKind(home, "loan_reminder")
	if rem == nil || !strings.Contains(rem["title"].(string), "Ravi Kumar still owes you ₹3,000") {
		t.Fatalf("reminder: %v", home["cards"])
	}
	share := rem["actions"].([]any)[0].(map[string]any)
	if share["type"] != "share" || !strings.Contains(share["text"].(string), "kairav@oksynth") {
		t.Fatalf("share: %v", share)
	}
	itemID := strings.TrimPrefix(rem["id"].(string), "i:")
	st, out := kairav.json("POST", "/people/cards/"+itemID+"/reply", map[string]any{"text": "he paid 1000 in cash"})
	if st != 200 || out["filed"] != true || !strings.Contains(out["done"].(string), "₹2,000 still open") {
		t.Fatalf("cash reply: %d %v", st, out)
	}
	_, home = kairav.json("GET", "/home", nil)
	if hasCardKind(home, "loan_reminder") != nil {
		t.Fatal("reminder still open")
	}
	if st, out := kairav.json("POST", "/people/forgive", map[string]any{"person": "Ravi"}); st != 200 || out["amount_paise"] != float64(200000) {
		t.Fatalf("forgive: %d %v", st, out)
	}
	if p := ledger(kairav)[0].(map[string]any); p["lent_paise"] != float64(0) || len(p["events"].([]any)) != 4 {
		t.Fatalf("after letting go: %v", p)
	}

	// ₹1,500 to Priya filed as food, and ₹1,500 back from her: found as a loan.
	out2 := move("debit", 150000, "PRIYA SHAH", "priya.s@oksynth", "Rs 1500 debited to PRIYA SHAH", 10)
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": out2, "action": "change",
		"category": "Expenses:Food:Dining", "spent_for": "member"}); st != 200 {
		t.Fatalf("file food: %d %v", st, out)
	}
	move("credit", 150000, "PRIYA SHAH", "priya.s@oksynth", "Rs 1500 credited from PRIYA SHAH", 2)
	runPeople(t, d, hh, time.Now())
	_, home = kairav.json("GET", "/home", nil)
	found := hasCardKind(home, "loan_found")
	if found == nil {
		t.Fatalf("no loan_found: %v", home["cards"])
	}
	yes := found["actions"].([]any)[0].(map[string]any)
	if st, out := kairav.json(yes["method"].(string), yes["path"].(string), nil); st != 200 || out["filed"] != true {
		t.Fatalf("yes, a loan: %d %v", st, out)
	}
	var priya map[string]any
	for _, p := range ledger(kairav) {
		if p.(map[string]any)["name"] == "Priya Shah" {
			priya = p.(map[string]any)
		}
	}
	if priya == nil || priya["lent_paise"] != float64(0) || len(priya["events"].([]any)) != 2 {
		t.Fatalf("priya: %v", priya)
	}

	// A gift the household got at a wedding, noted by hand; the next payment to them shows it.
	if st, out := kairav.json("POST", "/people/gifts", map[string]any{"person": "Neha Mehta", "direction": "received",
		"amount_paise": 510000, "occasion": "wedding", "household": true}); st != 201 {
		t.Fatalf("gift: %d %v", st, out)
	}
	if l := ledger(dad); len(l) != 1 || l[0].(map[string]any)["they_gave_paise"] != float64(510000) {
		t.Fatalf("household gift for dad: %v", l)
	}
	g := move("debit", 210000, "NEHA MEHTA", "neha.m@oksynth", "Rs 2100 debited to NEHA MEHTA shagun", 0)
	ask = askOf(g)
	if c := ask["chips"].([]any); len(c) != 1 || c[0].(map[string]any)["label"] != "Yes, Gift to Neha" ||
		!strings.Contains(ask["note"].(string), "Neha gave you ₹5,100 at the wedding") {
		t.Fatalf("gift chips: %v", ask)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/proposals/%d/reply", g), map[string]any{"text": "shagun for her brother's wedding"}); st != 200 || out["filed"] != true {
		t.Fatalf("gift words: %d %v", st, out)
	}
	for _, p := range ledger(kairav) {
		if m := p.(map[string]any); m["name"] == "Neha Mehta" && m["gave_them_paise"] != float64(210000) {
			t.Fatalf("gift given: %v", m)
		}
	}

	// Cash and earlier loans the member states, and the agent's card to record one.
	if st, out := kairav.json("POST", "/people/loans", map[string]any{"person": "Amit", "kind": "borrowed", "amount_paise": 300000,
		"how": "earlier", "on": "2026-03-01"}); st != 201 {
		t.Fatalf("earlier: %d %v", st, out)
	}
	if st, _ := kairav.json("POST", "/people/loans", map[string]any{"person": "Amit", "kind": "repaid_by_me", "amount_paise": 400000,
		"how": "cash"}); st != 400 {
		t.Fatalf("paying back more than open: %d", st)
	}
	var cardID int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		var kid int64
		if err := tx.QueryRow(ctx, `SELECT id FROM member WHERE display_name = 'Kairav'`).Scan(&kid); err != nil {
			return err
		}
		cardID, err = people.ConfirmCard(ctx, tx, hh, kid, people.LoanInput{Person: "Amit", Kind: "repaid_by_me", AmountPaise: 100000, How: "cash"}, time.Now())
		return
	}); err != nil {
		t.Fatal(err)
	}
	if st, out := kairav.json("POST", fmt.Sprintf("/people/confirm/%d", cardID), nil); st != 200 || out["kind"] != "repaid_by_me" {
		t.Fatalf("confirm: %d %v", st, out)
	}
	for _, p := range ledger(kairav) {
		if m := p.(map[string]any); m["name"] == "Amit" && (m["owe_paise"] != float64(200000) || m["owe_since"] != "2026-03-01") {
			t.Fatalf("amit: %v", m)
		}
	}

	// Said out loud: cash lent, and an envelope the household got.
	if st, out := kairav.json("POST", "/dictation", map[string]any{"client_id": "d1", "transcript": "lent Sunil 2500 cash"}); st != 200 ||
		out["status"] != "done" || out["outcome"] != "people" {
		t.Fatalf("dictated loan: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/dictation", map[string]any{"client_id": "d2", "transcript": "the Shahs gave 1100 shagun at the wedding"}); st != 200 ||
		out["status"] != "done" {
		t.Fatalf("dictated gift: %d %v", st, out)
	}
	var sunil, shahs bool
	for _, p := range ledger(kairav) {
		m := p.(map[string]any)
		sunil = sunil || m["name"] == "Sunil" && m["lent_paise"] == float64(250000)
		shahs = shahs || m["name"] == "Shahs" && m["they_gave_paise"] == float64(110000)
	}
	if !sunil || !shahs {
		t.Fatalf("dictated: %v", ledger(kairav))
	}

	// How a gift was paid. Cash is booked from the wallet and shows in History; deleting it gives the
	// money back to the wallet.
	history := func(narr string) []map[string]any {
		t.Helper()
		st, out := kairav.json("GET", "/timeline?limit=100", nil)
		if st != 200 {
			t.Fatalf("timeline: %d %v", st, out)
		}
		var got []map[string]any
		for _, r := range out["items"].([]any) {
			if m := r.(map[string]any); strings.Contains(m["narration"].(string), narr) {
				got = append(got, m)
			}
		}
		return got
	}
	walletPaise := func() int64 {
		t.Helper()
		var bal int64
		if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT COALESCE(sum(p.amount_paise), 0) FROM posting p JOIN account a ON a.id = p.account_id
				WHERE a.name = 'Assets:Cash:Kairav'`).Scan(&bal)
		}); err != nil {
			t.Fatal(err)
		}
		return bal
	}
	before := walletPaise()
	if st, out := kairav.json("POST", "/people/gifts", map[string]any{"person": "Meera", "direction": "given", "amount_paise": 210000,
		"how": "cash", "occasion": "wedding"}); st != 201 || out["how"] != "cash" || out["entry_id"] == nil {
		t.Fatalf("cash gift: %d %v", st, out)
	}
	if w := walletPaise(); w != before-210000 {
		t.Fatalf("wallet after cash gift: %d, was %d", w, before)
	}
	if h := history("Gift to Meera"); len(h) != 1 || h[0]["amount_paise"] != float64(-210000) || h[0]["kind"] != "spend" {
		t.Fatalf("cash gift in history: %v", h)
	}
	var meeraID float64
	for _, p := range ledger(kairav) {
		if m := p.(map[string]any); m["name"] == "Meera" {
			meeraID = m["events"].([]any)[0].(map[string]any)["id"].(float64)
		}
	}
	if st, out := kairav.json("DELETE", fmt.Sprintf("/people/gifts/%d", int64(meeraID)), nil); st != 200 {
		t.Fatalf("delete cash gift: %d %v", st, out)
	}
	if w := walletPaise(); w != before {
		t.Fatalf("wallet after deleting: %d, want %d", w, before)
	}
	if st, _ := kairav.json("POST", "/people/gifts", map[string]any{"person": "Meera", "direction": "given", "how": "cash", "item": "a saree"}); st != 400 {
		t.Fatalf("cash with no amount: %d", st)
	}

	// UPI: the payment that already came in is offered and linked; it is filed as the gift once.
	upi := move("credit", 310000, "ROHIT VERMA", "rohit.v@oksynth", "Rs 3100 credited to A/c XX1111 from ROHIT VERMA", 2)
	st, out = kairav.json("GET", "/people/gifts/matches?direction=received&amount_paise=310000&person=Rohit", nil)
	ms, _ := out["matches"].([]any)
	if st != 200 || len(ms) != 1 || ms[0].(map[string]any)["proposal_id"] != float64(upi) || ms[0].(map[string]any)["same_person"] != true {
		t.Fatalf("matches: %d %v", st, out)
	}
	if st, out := kairav.json("POST", "/people/gifts", map[string]any{"person": "Rohit Verma", "direction": "received", "how": "bank",
		"proposal_id": upi, "occasion": "birthday"}); st != 201 || out["proposal_id"] != float64(upi) || out["occasion"] != "birthday" {
		t.Fatalf("link gift: %d %v", st, out)
	}
	if st, out := kairav.json("GET", "/people/gifts/matches?direction=received&amount_paise=310000", nil); st != 200 || len(out["matches"].([]any)) != 0 {
		t.Fatalf("linked payment offered again: %v", out)
	}
	var rows int
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM person_money WHERE person_key = $1`, people.Key("Rohit Verma")).Scan(&rows)
	}); err != nil || rows != 1 {
		t.Fatalf("rohit rows: %d %v", rows, err)
	}
	// The wrong way round is refused.
	if st, _ := kairav.json("POST", "/people/gifts", map[string]any{"person": "Rohit", "direction": "given", "how": "bank", "proposal_id": upi}); st != 400 {
		t.Fatalf("given on a credit: %d", st)
	}

	// UPI before the payment shows: a note, which the payment takes over when filed as a gift.
	if st, out := kairav.json("POST", "/people/gifts", map[string]any{"person": "Kavya Rao", "direction": "given", "amount_paise": 150000,
		"how": "bank", "occasion": "housewarming"}); st != 201 || out["how"] != "bank" || out["entry_id"] != nil {
		t.Fatalf("bank note: %d %v", st, out)
	}
	later := move("debit", 150000, "KAVYA RAO", "kavya.r@oksynth", "Rs 1500 debited from A/c XX1111 to KAVYA RAO", 0)
	if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": later, "action": "change", "category": "Expenses:Gifts",
		"spent_for": "member"}); st != 200 {
		t.Fatalf("file gift: %d %v", st, out)
	}
	for _, p := range ledger(kairav) {
		if m := p.(map[string]any); m["name"] == "Kavya Rao" {
			evs := m["events"].([]any)
			e := evs[0].(map[string]any)
			if len(evs) != 1 || m["gave_them_paise"] != float64(150000) || e["occasion"] != "housewarming" || e["entry_id"] == nil {
				t.Fatalf("kavya: %v", m)
			}
		}
	}

	// The agent's cash gift is a card; tapping it books the cash.
	var giftCard int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		var kid int64
		if err := tx.QueryRow(ctx, `SELECT id FROM member WHERE display_name = 'Kairav'`).Scan(&kid); err != nil {
			return err
		}
		giftCard, err = people.GiftConfirmCard(ctx, tx, hh, kid, people.GiftInput{Person: "Anil", Direction: "received", AmountPaise: 50000}, time.Now())
		return
	}); err != nil {
		t.Fatal(err)
	}
	before = walletPaise()
	if st, out := kairav.json("POST", fmt.Sprintf("/people/confirm/%d", giftCard), nil); st != 200 || out["kind"] != "gift_received" || out["how"] != "cash" {
		t.Fatalf("confirm gift: %d %v", st, out)
	}
	if w := walletPaise(); w != before+50000 {
		t.Fatalf("wallet after received cash gift: %d", w)
	}
}

func runPeople(t *testing.T, d *testdb.DB, hh int64, now time.Time) {
	t.Helper()
	if err := db.InTx(context.Background(), d.Sys, func(tx pgx.Tx) error {
		_, err := people.Run(context.Background(), tx, hh, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
