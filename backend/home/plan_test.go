package home

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPlanCards(t *testing.T) {
	pl, _ := json.Marshal(map[string]any{"short_paise": 500000, "short_on": "2026-12-18",
		"due":     []map[string]any{{"label": "Rent", "amount_paise": 3000000, "on": "2026-12-10"}, {"label": "Card bill", "amount_paise": 2000000, "on": "2026-12-18"}},
		"next_in": map[string]any{"label": "From ACME", "amount_paise": 10000000, "on": "2027-01-01"}})
	c := inboxCards(InboxItem{ID: 9, Kind: "forecast_short", Title: "Your accounts may run ₹5,000 short around 18 Dec", Payload: pl}, Env{})[0]
	if c.Tag != "Money ahead" || c.Reply == nil || c.Reply.Path != "/forecast/reply" || !strings.Contains(c.Body, "Rent ₹30,000 10 Dec and Card bill") ||
		!strings.Contains(c.Body, "From ACME ₹1,00,000 expected around 1 Jan") || c.Actions[0].Page != "ahead" {
		t.Fatalf("short: %+v", c)
	}
	pl, _ = json.Marshal(map[string]any{"goal_id": 4, "name": "Car insurance", "monthly_paise": 450000, "why": "due every year"})
	c = inboxCards(InboxItem{ID: 10, Kind: "goal_found", Title: "Car insurance", Payload: pl}, Env{})[0]
	if len(c.Actions) != 2 || c.Actions[0].Label != "Yes, ₹4,500 a month" || c.Actions[0].Path != "/goals/4/accept" || c.Reply.Path != "/goals/4/reply" {
		t.Fatalf("found: %+v", c)
	}
	pl, _ = json.Marshal(map[string]any{"goal_id": 4, "amount_paise": 450000, "saved_paise": 0, "target_paise": 1800000, "due_on": "2027-03-12"})
	c = inboxCards(InboxItem{ID: 11, Kind: "goal_checkin", Title: "Set aside", Payload: pl}, Env{})[0]
	if c.Actions[0].Path != "/goals/4/contribute" || c.Actions[1].Path != "/goals/4/skip" || !strings.Contains(c.Body, "₹0 of ₹18,000 saved for 12 Mar") {
		t.Fatalf("checkin: %+v", c)
	}
}
