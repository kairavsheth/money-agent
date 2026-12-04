package contexts_test

import (
	"testing"

	"github.com/kairavsheth/money-agent/backend/contexts"
)

func TestDecide(t *testing.T) {
	group, other := int64(7701), int64(7702)
	repairs, dining := int64(41), int64(42)
	trip := contexts.Rules{Group: &group, Places: []string{"Goa"}}
	// A wedding at home: a Splitwise group, vendor terms, a linked category, no places.
	wedding := contexts.Rules{Group: &group, Terms: []string{"Caterer", "mandap decor"}, Categories: []int64{dining}}
	// A renovation: terms set by the member and words and a payee learned from their own tags.
	reno := contexts.Rules{Terms: []string{"tiles", "contractor", "woodcraft"}, MerchantKeys: []string{"vpa:carpenter@upi"},
		Categories: []int64{repairs}}

	cases := []struct {
		name    string
		c       contexts.Candidate
		r       contexts.Rules
		verdict string
		reason  string
	}{
		// a. Splitwise.
		{"splitwise group", contexts.Candidate{GroupID: &group, PlaceCity: "Pune"}, trip, contexts.VerdictTag, "splitwise"},
		{"splitwise other group falls through", contexts.Candidate{GroupID: &other, PlaceCity: "Pune"}, trip, contexts.VerdictSkip, "elsewhere"},
		{"wedding splitwise at home", contexts.Candidate{GroupID: &group, PlaceCity: "Pune"}, wedding, contexts.VerdictTag, "splitwise"},
		// b. Terms and learned payees.
		{"term in narration", contexts.Candidate{Narration: "UPI SHARMA TILES AND SANITARY"}, reno, contexts.VerdictTag, "term"},
		{"term in payee", contexts.Candidate{Narration: "UPI 4029", Counterpart: "Ravi Contractor"}, reno, contexts.VerdictTag, "term"},
		{"multi-word term", contexts.Candidate{Narration: "NEFT MANDAP DECOR STUDIO"}, wedding, contexts.VerdictTag, "term"},
		{"term only as a word", contexts.Candidate{Narration: "POS STILES CAFE"}, reno, contexts.VerdictSkip, "no_signal"},
		{"term beats elsewhere", contexts.Candidate{Narration: "UPI CATERER", PlaceCity: "Mumbai"}, wedding, contexts.VerdictTag, "term"},
		{"learned word", contexts.Candidate{Counterpart: "Woodcraft Interiors"}, reno, contexts.VerdictTag, "term"},
		{"learned payee", contexts.Candidate{Narration: "UPI 88123", MerchantKey: "vpa:carpenter@upi"}, reno, contexts.VerdictTag, "payee"},
		// c. Category.
		{"linked category asks", contexts.Candidate{Narration: "UPI HARDWARE MART", CategoryID: &repairs}, reno, contexts.VerdictAsk, "category"},
		{"other category at home", contexts.Candidate{Narration: "UPI HARDWARE MART", CategoryID: &dining}, reno, contexts.VerdictSkip, "no_signal"},
		// d. Location, only with places.
		{"in a place", contexts.Candidate{PlaceCity: "goa "}, trip, contexts.VerdictTag, "place"},
		{"elsewhere", contexts.Candidate{PlaceCity: "Pune", Narration: "POS SHACK GOA"}, trip, contexts.VerdictSkip, "elsewhere"},
		{"merchant city", contexts.Candidate{Narration: "POS SEA SHACK GOA IN"}, trip, contexts.VerdictTag, "merchant_city"},
		{"home city ignored without places", contexts.Candidate{PlaceCity: "Pune", Narration: "POS CORNER STORE"}, wedding, contexts.VerdictSkip, "no_signal"},
		// e. Nothing else.
		{"trip: date only asks", contexts.Candidate{Narration: "UPI FOODAPP ORDER"}, trip, contexts.VerdictAsk, "date"},
		{"renovation: date only skips", contexts.Candidate{Narration: "UPI FOODAPP ORDER"}, reno, contexts.VerdictSkip, "no_signal"},
		{"empty context", contexts.Candidate{Narration: "UPI FOODAPP ORDER", PlaceCity: "Pune"}, contexts.Rules{}, contexts.VerdictSkip, "no_signal"},
	}
	for _, c := range cases {
		v, why := contexts.Decide(c.c, c.r)
		if v != c.verdict || why != c.reason {
			t.Errorf("%s: %s/%s, want %s/%s", c.name, v, why, c.verdict, c.reason)
		}
	}

	// A wedding in the home city with no places: a month of ordinary home spends is neither skipped
	// as "elsewhere" nor asked about.
	for _, c := range []contexts.Candidate{
		{Narration: "UPI CORNER STORE", PlaceCity: "Pune", CategoryID: &repairs},
		{Narration: "ACH STREAMING SUB"},
		{Narration: "NEFT RENT DEC", PlaceCity: "Pune"},
		{Counterpart: "Fuel Station", PlaceCity: "Mumbai"},
	} {
		if v, why := contexts.Decide(c, wedding); v != contexts.VerdictSkip || why == "elsewhere" {
			t.Errorf("home spend %+v: %s/%s", c, v, why)
		}
	}
}

func TestNamesTerm(t *testing.T) {
	for _, c := range []struct {
		text, term string
		want       bool
	}{
		{"UPI SHARMA TILES", "tiles", true},
		{"UPI SHARMA TILES", "Sharma Tiles", true},
		{"POS STILES", "tiles", false},
		{"TILESHOP", "tiles", false},
		{"paid to tiles-r-us", "tiles", true},
		{"", "tiles", false},
		{"anything", " ", false},
		{"Kitchen: caterer.", "CATERER", true},
	} {
		if got := contexts.NamesTerm(c.text, c.term); got != c.want {
			t.Errorf("NamesTerm(%q, %q) = %v", c.text, c.term, got)
		}
	}
	if w := contexts.PayeeWords("Sharma Tiles Pvt Ltd payments 4029"); len(w) != 2 || w[0] != "sharma" || w[1] != "tiles" {
		t.Errorf("payee words %v", w)
	}
}
