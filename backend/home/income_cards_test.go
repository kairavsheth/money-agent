package home

import (
	"encoding/json"
	"testing"
)

func TestIncomeCards(t *testing.T) {
	card := func(kind string, p map[string]any) Card {
		b, _ := json.Marshal(p)
		cs := inboxCards(InboxItem{ID: 7, Kind: kind, Title: "t", Payload: b}, Env{})
		if len(cs) != 1 {
			t.Fatalf("%s: %d cards", kind, len(cs))
		}
		return cs[0]
	}
	c := card("sip_missed", map[string]any{"sip_id": 3, "due_on": "2026-12-05", "body": "b"})
	if c.Tag != "SIP" || len(c.Actions) != 3 || c.Actions[1].Path != "/invest/sips/3/paid" || c.Actions[2].Path != "/invest/sips/3/stop" || c.Body != "b" {
		t.Fatalf("%+v", c)
	}
	c = card("dividend_check", map[string]any{"dividend_id": 4})
	if c.Actions[0].Path != "/invest/dividends/4/yes" || c.Actions[1].Path != "/invest/dividends/4/no" {
		t.Fatalf("%+v", c.Actions)
	}
	c = card("ipo_blocked", map[string]any{"ipo_id": 5, "stage": "quiet"})
	if len(c.Actions) != 3 || c.Actions[0].Path != "/invest/ipos/5/released" || c.Actions[2].Path != "/invest/ipos/5/withdrawn" {
		t.Fatalf("%+v", c.Actions)
	}
	c = card("ais_mismatch", map[string]any{"check_id": 6})
	if c.Actions[0].Body.(map[string]any)["right"] != "ais" || c.Actions[1].Body.(map[string]any)["right"] != "ours" || c.Actions[2].Page != "invest" {
		t.Fatalf("%+v", c.Actions)
	}
}
