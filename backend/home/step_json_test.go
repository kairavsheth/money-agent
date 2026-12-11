package home

import (
	"encoding/json"
	"strings"
	"testing"
)

// A step with nothing to offer must still send "chips":[]: the app crashed on null.
func TestStepNilChipsIsEmptyList(t *testing.T) {
	b, err := json.Marshal([]Step{{Slot: SlotSplit, Multi: true}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"chips":null`) {
		t.Fatalf("null chips: %s", b)
	}
	if !strings.Contains(string(b), `"chips":[]`) {
		t.Fatalf("got %s", b)
	}
}
