package agent

import (
	"testing"

	"github.com/kairavsheth/money-agent/backend/router"
)

// Every tool and output schema the agent sends must compile in the router: one unsupported keyword
// fails the whole tool loop before any model is called (a 500 on /ask, 2026-12-14).
func TestSchemasCompileInRouter(t *testing.T) {
	s := &session{cards: true}
	for _, tl := range s.tools() {
		if err := router.CheckSchema(tl.Schema); err != nil {
			t.Errorf("tool %s: %v", tl.Name, err)
		}
	}
	for name, sch := range map[string][]byte{"chat": chatSchema, "reply": replySchema, "pass": passSchema} {
		if err := router.CheckSchema(sch); err != nil {
			t.Errorf("%s schema: %v", name, err)
		}
	}
}
