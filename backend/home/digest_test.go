package home

import (
	"strings"
	"testing"
)

// The digest names its payment with its date and opens it, instead of only "Got it" (Kairav
// 2026-12-17: a ₹5,539 Swiggy payment from April read as "from today").
func TestDigestCardOpensItsPayment(t *testing.T) {
	one := InboxItem{ID: 7, Kind: "digest", Title: "1 transaction(s) from today need a category (5539.00 spent)",
		Payload: []byte(`{"items":[{"direction":"debit","occurred_at":"2026-04-14T18:18:04Z","proposal_id":2872,"amount_paise":553900,"counterparty":"CAS*Swiggy"}]}`)}
	c := inboxCards(one, Env{})[0]
	if !strings.Contains(c.Title, "14 Apr 2026") || strings.Contains(c.Title, "today") || !strings.Contains(c.Title, "CAS*Swiggy") {
		t.Fatalf("title %q", c.Title)
	}
	if len(c.Actions) != 2 || c.Actions[0].Type != Open || c.Actions[0].Page != "payment" || c.Actions[0].ProposalID != 2872 {
		t.Fatalf("actions %+v", c.Actions)
	}
	many := InboxItem{ID: 8, Kind: "digest", Payload: []byte(`{"items":[
		{"direction":"debit","proposal_id":1,"amount_paise":100,"counterparty":"A"},{"direction":"credit","proposal_id":2,"amount_paise":200},
		{"direction":"debit","proposal_id":3,"amount_paise":300},{"direction":"debit","proposal_id":4,"amount_paise":400}]}`)}
	c = inboxCards(many, Env{})[0]
	if !strings.HasPrefix(c.Title, "4 payments") || len(c.Actions) != 4 || c.Actions[3].Label != "Got it" {
		t.Fatalf("many: %q %+v", c.Title, c.Actions)
	}
}
