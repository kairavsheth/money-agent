package home

import (
	"encoding/json"
	"testing"
)

// An emailed statement's card says which mail it was and offers the accounts it could be for; a
// locked one takes the password in its reply box.
func TestStatementCards(t *testing.T) {
	pay, _ := json.Marshal(map[string]any{"attachment_id": 9, "from": "CDSL <ecas@cdslstatement.com>", "subject": "CAS for November",
		"file_name": "CAS.pdf", "reason": "no demat account in the registry matches the statement's accounts",
		"candidates": []map[string]any{{"registry_id": 4, "kind": "demat", "institution": "Zerodha", "last4": "1234"}}})
	cs := inboxCards(InboxItem{ID: 3, Kind: "statement_unmatched", Title: "Which account is this emailed CAS for?", Payload: pay}, Env{})
	c := cs[0]
	if c.Body == "" || c.Actions[0].Label != "Zerodha demat ··1234" || c.Actions[0].Path != "/email/attachments/9/import" {
		t.Fatalf("unmatched: %q %+v", c.Body, c.Actions)
	}
	pay, _ = json.Marshal(map[string]any{"attachment_id": 9, "from": "x@y.in", "candidates": []any{}})
	c = inboxCards(InboxItem{ID: 3, Kind: "statement_unmatched", Payload: pay}, Env{})[0]
	if c.Actions[0].Page != "accounts" {
		t.Fatalf("no candidates: %+v", c.Actions)
	}
	pay, _ = json.Marshal(map[string]any{"attachment_id": 9, "from": "Groww <noreply@groww.in>", "password_hint": "Your PAN in capitals"})
	c = inboxCards(InboxItem{ID: 3, Kind: "statement_locked", Payload: pay}, Env{})[0]
	if c.Reply == nil || c.Reply.Path != "/email/attachments/9/reply" || c.Body == "" {
		t.Fatalf("locked: %+v", c)
	}
}
