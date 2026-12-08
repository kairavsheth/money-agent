package home

import (
	"encoding/json"
	"testing"
)

func TestFoundAndCalendarCards(t *testing.T) {
	env := Env{Me: 2, Members: []Member{{ID: 2, Name: "Mom"}, {ID: 1, Name: "Dad"}}}
	pl, _ := json.Marshal(map[string]any{"found_id": 9, "what": "bill"})
	cs := inboxCards(InboxItem{ID: 5, Kind: "bill_found", Title: "Found a Tata Power electricity bill", Payload: pl}, env)
	if len(cs) != 1 || cs[0].Reply == nil || cs[0].Reply.Path != "/found/9/reply" || cs[0].Tag != "New bill?" {
		t.Fatalf("found card %+v", cs)
	}
	a := cs[0].Actions
	if len(a) != 3 || a[0].Label != "Me" || !a[0].Primary || a[1].Label != "Dad" || a[1].Path != "/found/9/accept" || a[2].Path != "/found/9/ignore" {
		t.Fatalf("actions %+v", a)
	}
	pl, _ = json.Marshal(map[string]any{"deadline_id": 3, "due_on": "2027-01-15"})
	cs = inboxCards(InboxItem{ID: 6, Kind: "deadline_due", Title: "LIC premium is due in 7 days", Payload: pl}, env)
	if len(cs[0].Actions) != 2 || cs[0].Actions[1].Type != Calendar || cs[0].Actions[1].Date != "2027-01-15" {
		t.Fatalf("calendar %+v", cs[0].Actions)
	}
}
