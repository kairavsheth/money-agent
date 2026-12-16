package settle

import (
	"reflect"
	"testing"
)

func TestParsePurpose(t *testing.T) {
	for text, want := range map[string]string{
		"birthday gift":                      "gift",
		"Diwali shagun":                      "gift",
		"pocket money for December":          "pocket_money",
		"monthly allowance":                  "pocket_money",
		"it's a loan":                        "loan",
		"he'll return it next month":         "loan",
		"lent for the car":                   "loan",
		"paying back the loan":               "paying_back",
		"returned what I owed":               "paying_back",
		"my share of the dinner":             "paying_back",
		"for household expenses":             "family",
		"for the maid and groceries":         "family",
		"my own money from the FD":           "own_money",
		"college fees":                       "support",
		"not a transfer, I bought something": "not_transfer",
		"for the new phone":                  "other",
	} {
		if got, note := ParsePurpose(text); got != want || note != text {
			t.Errorf("ParsePurpose(%q) = %q, %q; want %q", text, got, note, want)
		}
	}
}

func TestSuggestPurposes(t *testing.T) {
	if got := SuggestPurposes(nil, false); !reflect.DeepEqual(got[:3], []string{"loan", "pocket_money", "gift"}) {
		t.Errorf("no history: %v", got)
	}
	if got := SuggestPurposes(nil, true); got[0] != "paying_back" {
		t.Errorf("owes: %v", got)
	}
	got := SuggestPurposes([]string{"gift", "pocket_money", "pocket_money", "other"}, false)
	if !reflect.DeepEqual(got[:3], []string{"pocket_money", "gift", "loan"}) {
		t.Errorf("history: %v", got)
	}
	for _, k := range got {
		if _, ok := PurposeOf(k); !ok {
			t.Errorf("unknown %q", k)
		}
	}
}
