package home

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func types(bs []Block) string {
	var out []string
	for _, b := range bs {
		out = append(out, b.Type)
	}
	return strings.Join(out, ",")
}

func TestCardJSONIsBlocks(t *testing.T) {
	c := Card{ID: "i:1", Kind: "refund_overdue", Title: "Refund", Body: "Drafted.\n\nIf that doesn't work:\n• Call\n• Write", Txn: &Txn{ProposalID: 7}}
	c.Blocks = []Block{{Type: "countdown", Date: "2026-12-12"}}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["body"]; ok {
		t.Fatal("body sent as a field")
	}
	if _, ok := m["txn"]; ok {
		t.Fatal("txn sent as a field")
	}
	if got := types(c.AllBlocks()); got != "payment,text,bullets,countdown" {
		t.Fatalf("blocks %s", got)
	}
	if b := c.AllBlocks()[2]; len(b.Items) != 2 || b.Items[1].Label != "Write" {
		t.Fatalf("bullets %+v", b)
	}
	if a, ok := m["actions"].([]any); !ok || len(a) != 0 {
		t.Fatalf("actions %v", m["actions"])
	}
}

func TestAddBlocks(t *testing.T) {
	c := Card{}
	addBlocks(&c, "card_bill_due", map[string]any{"due_by": "2026-12-15", "total_due_paise": 4500000.0, "minimum_due_paise": 225000.0, "paid_paise": 0.0})
	if types(c.Blocks) != "countdown,amounts" || len(c.Blocks[1].Items) != 2 || *c.Blocks[1].Items[0].Paise != 4500000 {
		t.Fatalf("%+v", c.Blocks)
	}
	c = Card{}
	addBlocks(&c, "reward_points_expiring", map[string]any{"expires_on": "2026-12-31", "expiring_points": 12500.0})
	if types(c.Blocks) != "countdown,facts" || c.Blocks[1].Items[0].Value != "12,500 pts" {
		t.Fatalf("%+v", c.Blocks)
	}
	c = Card{}
	addBlocks(&c, "goal_checkin", map[string]any{"target_paise": 100.0, "saved_paise": 40.0})
	if types(c.Blocks) != "progress" || c.Blocks[0].ValuePaise != 40 {
		t.Fatalf("%+v", c.Blocks)
	}
	c = Card{}
	addBlocks(&c, "bill_jump", map[string]any{"due_on": "2026-12-20", "amount_paise": 320000.0, "previous_paise": 180000.0})
	if types(c.Blocks) != "countdown,amounts" || len(c.Blocks[1].Items) != 2 || c.Blocks[1].Items[0].Tone != "warn" {
		t.Fatalf("%+v", c.Blocks)
	}
	c = Card{}
	addBlocks(&c, "staff_payday", map[string]any{"salary_paise": 1500000.0, "leave_cut_paise": 100000.0, "net_paise": 1400000.0})
	if b := c.Blocks; types(b) != "amounts" || len(b[0].Items) != 3 || *b[0].Items[1].Paise != -100000 {
		t.Fatalf("%+v", c.Blocks)
	}
	c = Card{}
	addBlocks(&c, "staff_found", map[string]any{})
	if len(c.Blocks) != 0 {
		t.Fatalf("no figures, no block: %+v", c.Blocks)
	}
}

func TestTxnPageOrder(t *testing.T) {
	for _, tc := range []struct {
		f    PageFacts
		want string
	}{
		{PageFacts{ProposalID: 3, Pending: true}, "payment,people,comments,facts,sources"},
		{PageFacts{EntryID: 9, ProposalID: 3}, "payment,plan,people,comments,facts,sources"},
		{PageFacts{EntryID: 9, ProposalID: 3, SplitStatus: "waiting"}, "splitwise,payment,plan,people,comments,facts,sources"},
		{PageFacts{EntryID: 9, ProposalID: 3, SplitStatus: "matched"}, "payment,plan,splitwise,people,comments,facts,sources"},
		{PageFacts{EntryID: 9, SplitwiseShare: true, Row: &Row{MySharePaise: 25000, OthersSharePaise: 75000, Person: "Rohan",
			Payer: &Payer{Kind: "person", Name: "Rohan"}}}, "share_bar,category,plan,comments,facts,sources"},
	} {
		if got := types(TxnPage(tc.f)); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.f, got, tc.want)
		}
	}
	p := Paise("UPI/BAKERY", -73500)
	p.EntryID, p.Date = 44, "2026-12-01"
	cake := TxnPage(PageFacts{EntryID: 9, SplitwiseShare: true, UnpairedLink: 13, UnpairedPicks: []BlockItem{p},
		Row: &Row{Kind: "spend", PaidByMePaise: 73500, MySharePaise: 7350, OthersSharePaise: 66150, Relation: "unpaired"}})
	if types(cake) != "share_bar,pick_payment,plan,comments,facts,sources" || cake[0].Label != "You paid" || cake[0].TotalPaise != 73500 ||
		cake[1].Path != "/splitwise/items/13/match" || cake[1].Items[0].EntryID != 44 {
		t.Fatalf("cake page: %s %+v", types(cake), cake[:2])
	}
	if types(TxnPage(PageFacts{EntryID: 9, SplitwiseShare: true, UnpairedLink: 13}))[:4] != "text" {
		t.Fatal("no picks: say so")
	}
	if amt, _ := PageHead(Row{Kind: "spend", PaidByMePaise: 73500, MySharePaise: 7350}); amt != -73500 {
		t.Fatalf("head %d", amt)
	}
	b := TxnPage(PageFacts{EntryID: 1, Row: &Row{MySharePaise: 25000, OthersSharePaise: 75000, Person: "Rohan", Payer: &Payer{Name: "Rohan"}}})[0]
	if b.TotalPaise != 100000 || b.Label != "Rohan paid" || fmt.Sprint(*b.Items[1].Paise) != "75000" || b.Items[1].Label != "Rohan" {
		t.Fatalf("%+v", b)
	}
}

func TestAskBlocks(t *testing.T) {
	rows := []Row{
		{Kind: "spend", Category: "Food · Delivery", MySharePaise: 54976, PaidByMePaise: 219900},
		{Kind: "spend", Category: "Food · Delivery", MySharePaise: 45000, PaidByMePaise: 45000},
		{Kind: "spend", Category: "Transport · Cabs", MySharePaise: 30000, PaidByMePaise: 30000},
		{Kind: "income", AmountPaise: 100000},
	}
	got := AskBlocks(rows, "")
	if types(got) != "amounts,compare" || *got[0].Items[0].Paise != 129976 || got[0].Items[0].Label != "3 payments, your share" ||
		*got[0].Items[1].Paise != 294900 || got[1].Items[0].Label != "Food · Delivery" || *got[1].Items[0].Paise != 99976 {
		t.Fatalf("%+v", got)
	}
	if types(AskBlocks(rows, "list")) != "" || types(AskBlocks(rows[:1], "")) != "" || types(AskBlocks(rows, "by_category")) != "compare" {
		t.Fatal("views")
	}
}
