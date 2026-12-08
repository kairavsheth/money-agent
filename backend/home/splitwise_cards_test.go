package home

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSplitwiseCards(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{"expect_id": 4, "entry_id": 70, "amount_paise": 120000,
		"draft":  map[string]any{"ready": true, "summary": "₹600 Rohan, ₹600 you", "unresolved": []string{}},
		"nearby": []any{map[string]any{"splitwise_link_id": 9, "description": "Dinner at Toit", "amount_paise": 120000}}})
	cs := inboxCards(InboxItem{ID: 1, Kind: "splitwise_expected", Title: "t", Payload: payload, CreatedAt: time.Now()}, Env{})
	a := cs[0].Actions
	if len(a) != 4 || a[0].Label != "Add to Splitwise" || a[0].Path != "/txn/70/splitwise/add" || !a[0].Primary ||
		a[1].Path != "/txn/70/splitwise/match" || a[1].Label != "It's “Dinner at Toit” ₹1,200" || a[2].Label != "Not splitting" {
		t.Fatalf("expected card: %+v", a)
	}
	if cs[0].Body != "Add it as: ₹600 Rohan, ₹600 you." {
		t.Fatalf("body %q", cs[0].Body)
	}
	payload, _ = json.Marshal(map[string]any{"entry_id": 70, "draft": map[string]any{"ready": false, "unresolved": []string{"Anu"}}})
	cs = inboxCards(InboxItem{ID: 1, Kind: "splitwise_expected", Payload: payload}, Env{})
	if cs[0].Actions[0].Label != "Not splitting" || cs[0].Body != "Anu isn't among your Splitwise friends, so it can't be added from here." {
		t.Fatalf("unresolved: %q %+v", cs[0].Body, cs[0].Actions)
	}
	payload, _ = json.Marshal(map[string]any{"splitwise_link_id": 5, "candidates": []any{
		map[string]any{"entry_id": 80, "narration": "UPI/ROHAN", "date": "2026-11-21"},
		map[string]any{"proposal_id": 81, "narration": "Rohan Mehta", "date": "2026-11-22"},
		map[string]any{"entry_id": 82, "narration": "x", "date": "2026-11-22"}}})
	cs = inboxCards(InboxItem{ID: 2, Kind: "splitwise_unmatched", Payload: payload}, Env{})
	a = cs[0].Actions
	if len(a) != 3 || a[0].Label != "It's UPI/ROHAN on 21 Nov" || a[0].Path != "/splitwise/items/5/match" ||
		a[1].Body.(map[string]any)["proposal_id"] != int64(81) || a[2].Label != "None of these" {
		t.Fatalf("unmatched card: %+v", a)
	}
}
