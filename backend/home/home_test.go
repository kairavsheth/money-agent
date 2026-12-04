package home

import (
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
	if spend.Title != "₹1,240 at Swiggy" || spend.Body != "Looks like Food · Dining" || spend.Actions[0].Label != "Looks right" ||
		spend.Actions[1].Type != Change || spend.Actions[1].Primary {
		t.Fatalf("spend: %+v", spend)
	}
	q := cards[2]
	if q.Title != "₹460 · Uber" || q.Body != "Part of Goa trip? · 2026-12-03" || q.Actions[1].Method != "DELETE" || q.Actions[0].Path != "/contexts/4/tag" {
		t.Fatalf("question: %+v", q)
	}
	r := cards[4]
	if r.Actions[0].Type != Copy || r.Actions[0].Text != "Refund\n\nPlease refund" || r.Actions[1].Path != "/inbox/11/dismiss" {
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
