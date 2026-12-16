package oblig

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMatcherJSONShape(t *testing.T) {
	reg := int64(7)
	m := Matcher{Direction: "credit", RegistryID: &reg, CounterpartyWords: []string{"acme"}, AmountTolerancePct: 25,
		OpenEnded: true, Recurrence: "monthly"}
	b, _ := json.Marshal(m.Map())
	var back map[string]any
	json.Unmarshal(b, &back)
	for _, k := range []string{"direction", "registry_id", "counterparty_words", "amount_tolerance_pct", "open_ended", "recurrence"} {
		if _, ok := back[k]; !ok {
			t.Fatalf("%s missing from %s", k, b)
		}
	}
	if _, ok := back["mode"]; ok {
		t.Fatalf("empty fields are omitted: %s", b)
	}
	if got := ParseMatcher(b); got.Direction != "credit" || *got.RegistryID != 7 || got.CounterpartyWords[0] != "acme" {
		t.Fatalf("%+v", got)
	}
	if w := MessageWords("Refund for Minimalist Woo.. of Rs.344 is successfully processed to your Original Payment Source.\nMeesho"); len(w) != 2 || w[0] != "meesho" || w[1] != "minimalist" {
		t.Fatalf("message words %v", w)
	}
	if w := Words("UPI-ACME Stores Pvt 12345"); len(w) != 3 || w[0] != "acme" || w[1] != "pvt" || w[2] != "stores" {
		t.Fatalf("words %v", w)
	}
}

func TestMatcherScore(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	p := func(v int64) *int64 { return &v }
	reg := int64(3)
	refund := Matcher{Direction: "credit", CounterpartyWords: Words("ACME STORES"), OpenEnded: true}
	window := Expect{Paise: p(50000), From: day(2), By: day(9)}
	sub := Matcher{Direction: "debit", MerchantKey: "name:streamflix", CounterpartyWords: Words("STREAMFLIX"),
		AmountTolerancePct: 25, Recurrence: "monthly"}
	subWindow := Expect{Paise: p(64900), From: day(18), By: day(22)}
	cases := []struct {
		name string
		m    Matcher
		x    Expect
		e    Entry
		min  float64 // score at least
		max  float64 // and at most
	}{
		{"refund credit in the window", refund, window,
			Entry{Date: day(5), Paise: 50000, Text: "NEFT CR ACME STORES REFUND"}, 1, 1},
		{"refund arriving late still matches (open ended)", refund, window,
			Entry{Date: day(28), Paise: 50000, Text: "ACME STORES"}, 1, 1},
		{"a debit never closes a refund", refund, window,
			Entry{Date: day(5), Paise: -50000, Text: "ACME STORES"}, 0, 0},
		{"another merchant's credit", refund, window,
			Entry{Date: day(5), Paise: 50000, Text: "SALARY CREDIT EMPLOYER"}, 0, 0},
		{"before the window by more than the slack", refund, window,
			Entry{Date: day(-5 + 2), Paise: 50000, Text: "ACME STORES"}, 0, 0},
		{"fee-sized difference scores below auto", refund, window,
			Entry{Date: day(5), Paise: 49800, Text: "ACME STORES"}, 0.3, 0.84},
		{"no text and no account: never", Matcher{Direction: "credit"}, window,
			Entry{Date: day(5), Paise: 50000, Text: "anything"}, 0, 0},
		{"no text but the account and exact amount", Matcher{Direction: "credit", RegistryID: &reg}, window,
			Entry{Date: day(5), Paise: 50000, RegistryID: 3}, 0.9, 0.9},
		{"wrong account", Matcher{Direction: "credit", RegistryID: &reg}, window,
			Entry{Date: day(5), Paise: 50000, RegistryID: 4}, 0, 0},
		{"card statement glues the merchant to its city", Matcher{Direction: "credit", CounterpartyWords: Words("Swiggy"), OpenEnded: true}, window,
			Entry{Date: day(5), Paise: 50000, Text: "RAZ*SwiggyBangalore"}, 1, 1},
		{"name read badly, the message names the merchant", Matcher{Direction: "credit", OpenEnded: true,
			CounterpartyWords: Words("our end It should reflect"),
			MessageWords:      MessageWords("A refund for Rs. 500.0 for your Wakefit order was successfully processed from our end. It should reflect within 3-5 working days in your bank account.")},
			window, Entry{Date: day(5), Paise: 50000, Text: "WAKEFIT COBANGALORE"}, 0.9, 1},
		{"the message's words never match a stranger", Matcher{Direction: "credit", OpenEnded: true,
			CounterpartyWords: Words("our end It should reflect"),
			MessageWords:      MessageWords("A refund for Rs. 500.0 for your Wakefit order was successfully processed from our end. It should reflect within 3-5 working days in your bank account.")},
			window, Entry{Date: day(5), Paise: 50000, Text: "NEFT CR SALARY EMPLOYER REFUND"}, 0, 0},
		{"subscription charge on the day", sub, subWindow,
			Entry{Date: day(20), Paise: -64900, Text: "POS STREAMFLIX.COM"}, 1, 1},
		{"subscription by merchant key alone", sub, subWindow,
			Entry{Date: day(21), Paise: -64900, Text: "card txn", MerchantKey: "name:streamflix"}, 1, 1},
		{"subscription price change within 25%", sub, subWindow,
			Entry{Date: day(20), Paise: -79900, Text: "STREAMFLIX.COM"}, 0.85, 0.9},
		{"subscription amount far off", sub, subWindow,
			Entry{Date: day(20), Paise: -199900, Text: "STREAMFLIX.COM"}, 0, 0},
		{"subscription a week late", sub, subWindow,
			Entry{Date: day(29), Paise: -64900, Text: "STREAMFLIX"}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := c.m.Score(c.x, c.e)
			if s < c.min || s > c.max {
				t.Fatalf("score %v, want %v..%v", s, c.min, c.max)
			}
		})
	}
}
