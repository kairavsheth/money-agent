package home

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/capture"
)

func ptr[T any](v T) *T { return &v }

func TestCards(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	props := []capture.Proposal{
		{ID: 1, OccurredAt: now.Add(-time.Hour), AmountPaise: 399900, Direction: "debit", Counterparty: ptr("Amazon"),
			Account: ptr("Liabilities:Card:HDFC 4417"), NudgeKind: ptr("who_made")},
		{ID: 2, OccurredAt: now, AmountPaise: 124000, Direction: "debit", Counterparty: ptr("Swiggy"),
			Suggested: ptr("Expenses:Food:Dining"), NudgeKind: ptr("details")},
		{ID: 3, OccurredAt: now, AmountPaise: 100, Direction: "debit", NudgeKind: ptr("auto_posted")},
	}
	items := []InboxItem{
		{ID: 9, Kind: "digest", Title: "Today: 3 payments", CreatedAt: now},
		{ID: 10, Kind: "context_question", Title: "Goa?", CreatedAt: now, Payload: []byte(`{"context_id":4,"context_name":"Goa trip",
			"entries":[{"entry_id":70,"amount_paise":46000,"narration":"Uber","date":"2026-12-03"},{"entry_id":71,"amount_paise":5000,"narration":"Tea"}]}`)},
		{ID: 11, Kind: "refund_overdue", Title: "MakeMyTrip refund is late", CreatedAt: now,
			Payload: []byte(`{"follow_up":{"subject":"Refund","body":"Please refund"}}`)},
	}
	cards := Cards(props, items, []Member{{ID: 5, Name: "Kairav"}, {ID: 6, Name: "Dad"}}, 5)

	ids := []string{}
	for _, c := range cards {
		ids = append(ids, c.ID)
	}
	want := []string{"p:1", "p:2", "i:10:70", "i:10:71", "i:11", "i:9"}
	if len(ids) != len(want) {
		t.Fatalf("ids %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids %v, want %v", ids, want)
		}
	}
	who := cards[0]
	if who.Tag != "Who made this?" || who.Actions[0].Label != "Me" || !who.Actions[0].Primary || who.Actions[1].Label != "Dad" ||
		who.Actions[1].Done != "Marked as Dad’s" || who.Body != "Paid from HDFC 4417 · Pick who spent it" {
		t.Fatalf("who made: %+v", who)
	}
	spend := cards[1]
	if spend.Title != "₹1,240 at Swiggy" || spend.Body != "Account not known yet · Looks like Food · Dining" || spend.Actions[0].Label != "Looks right" ||
		spend.Actions[1].Type != Change || spend.Actions[1].Primary {
		t.Fatalf("spend: %+v", spend)
	}
	q := cards[2]
	if q.Title != "₹460 · Uber" || q.Body != "Part of Goa trip? · 2026-12-03" || q.Actions[1].Method != "DELETE" || q.Actions[0].Path != "/contexts/4/tag" {
		t.Fatalf("question: %+v", q)
	}
	r := cards[4]
	if r.Actions[0].Type != Email || r.Actions[0].Subject != "Refund" || r.Actions[0].Text != "Please refund" ||
		r.Actions[1].Type != Copy || r.Actions[1].Text != "Refund\n\nPlease refund" || r.Actions[2].Path != "/inbox/11/dismiss" {
		t.Fatalf("refund: %+v", r)
	}
}

func TestShort(t *testing.T) {
	for in, want := range map[string]string{
		"Expenses:Food:Dining":      "Food · Dining",
		"Expenses:Uncategorized":    "Uncategorized",
		"Income:Salary":             "Salary",
		"Assets:Bank:HDFC 2210":     "HDFC 2210",
		"Expenses:Travel:Cab:Local": "Cab · Local",
	} {
		if got := Short(in); got != want {
			t.Errorf("Short(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTxnCard(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	env := Env{Members: []Member{{ID: 5, Name: "Kairav"}, {ID: 6, Name: "Mom"}}, Me: 5,
		Contexts:   []Option{{Key: "4", Label: "Goa trip"}},
		Categories: []string{"Expenses:Shopping:Clothes", "Income:Salary", "Expenses:Food:Groceries"}}
	p := capture.Proposal{ID: 2, OccurredAt: now, AmountPaise: 45000, Direction: "debit", Counterparty: ptr("SWIGGY"),
		Suggested: ptr("Expenses:Food:Delivery"), NudgeKind: ptr("details"), Status: "pending",
		AccountKind: ptr("card"), Institution: ptr("HDFC"), Last4: ptr("4250"), Channel: "sms", Sender: ptr("JX-HDFCBK-S")}
	cards := CardsFor([]capture.Proposal{p}, nil, env)
	tx := cards[0].Txn
	if tx == nil || tx.Account != "HDFC card ··4250" || tx.Merchant != "SWIGGY" || !tx.Guessed || tx.CategoryLabel != "Food · Delivery" ||
		tx.Question != "Who was it for?" || tx.For != "me" || !tx.Editable || tx.Via != "SMS from JX-HDFCBK-S" {
		t.Fatalf("txn: %+v", tx)
	}
	// The guess first, then its siblings, then the household's; never income on a spend.
	if tx.CategoryOptions[0].Key != "Expenses:Food:Delivery" || tx.CategoryOptions[1].Key != "Expenses:Food:Groceries" {
		t.Fatalf("options: %+v", tx.CategoryOptions)
	}
	for _, o := range tx.CategoryOptions {
		if o.Key == "Income:Salary" {
			t.Fatal("income offered on a spend")
		}
	}
	if len(tx.ForOptions) != 4 || tx.ForOptions[3].Key != "member:6" || tx.ForOptions[3].Label != "For Mom" {
		t.Fatalf("for: %+v", tx.ForOptions)
	}
	if cards[0].Reply == nil || cards[0].Reply.Path != "/proposals/2/reply" {
		t.Fatalf("reply: %+v", cards[0].Reply)
	}
	if len(tx.Contexts) != 1 || cards[0].Body != "HDFC card ··4250 · Looks like Food · Delivery" {
		t.Fatalf("card: %+v", cards[0])
	}
}

func TestAccountCard(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	env := Env{Members: []Member{{ID: 5, Name: "Kairav"}, {ID: 6, Name: "Dad"}}, Me: 5}
	items := []InboxItem{{ID: 3, Kind: "registry_prompt", Title: "Added HDFC account ending 1492", CreatedAt: now,
		Payload: []byte(`{"registry_id":12,"sender":"JD-HDFCBK-S","last4":"1492","kind":"bank","ledger_account":"Assets:Bank:HDFC-1492","auto_registered":true}`)}}
	c := CardsFor(nil, items, env)[0]
	if c.Title != "Is the HDFC account ··1492 yours?" || c.Actions[0].Method != "PATCH" || c.Actions[0].Path != "/accounts/12" ||
		c.Actions[1].Label != "Dad’s" || c.Actions[2].Type != EditAccount || c.Actions[2].AccountID != 12 || c.Actions[3].Method != "DELETE" || c.Reply == nil || c.Reply.Path != "/accounts/12/reply" {
		t.Fatalf("account card: %+v", c)
	}
}

func TestJointAccountCard(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	env := Env{Members: []Member{{ID: 5, Name: "Kairav"}, {ID: 6, Name: "Dad"}}, Me: 5}
	items := []InboxItem{{ID: 4, Kind: "registry_prompt", Title: "Dad's phone or mail also gets alerts", CreatedAt: now,
		Payload: []byte(`{"registry_id":12,"joint":true,"holder_member_id":5,"other_member_id":6,"other_name":"Dad","last4":"1492","kind":"bank","institution":"HDFC"}`)}}
	c := CardsFor(nil, items, env)[0]
	if c.Title != "Is HDFC account ··1492 held jointly with Dad?" || len(c.Actions) != 6 || c.Reply == nil {
		t.Fatalf("joint card: %+v", c)
	}
	want := []string{"Mine, I manage it", "Mine, Dad manages it", "Dad’s, Dad manages it", "Dad’s, I manage it", "Edit holders", "Not joint"}
	for i, w := range want {
		if c.Actions[i].Label != w {
			t.Fatalf("action %d: %q, want %q", i, c.Actions[i].Label, w)
		}
	}
	b, _ := json.Marshal(c.Actions[1].Body)
	if string(b) != `{"add_users":[6],"managers":[6],"verified":true}` {
		t.Fatalf("mine, dad manages: %s", b)
	}
	b, _ = json.Marshal(c.Actions[3].Body)
	if string(b) != `{"add_users":[5],"legal_owner_member_id":6,"managers":[5],"verified":true}` {
		t.Fatalf("dad's, I manage: %s", b)
	}
	b, _ = json.Marshal(c.Actions[0].Body)
	if string(b) != `{"add_users":[6],"managers":[],"verified":true}` {
		t.Fatalf("mine, I manage: %s", b)
	}
}

func TestAmountPaise(t *testing.T) {
	for in, want := range map[string]int64{"2199": 219900, "2,199": 219900, "₹2,199.5": 219950, "Rs. 2199.05": 219905,
		" inr 40 ": 4000, "swiggy": 0, "2199 swiggy": 0, "1.2.3": 0, "": 0, "₹": 0} {
		if got := AmountPaise(in); got != want {
			t.Errorf("AmountPaise(%q) = %d, want %d", in, got, want)
		}
	}
}
