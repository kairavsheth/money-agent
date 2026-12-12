package cards

import (
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/home"
)

func ids(cs []home.Card) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.ID)
	}
	return strings.Join(out, ",")
}

func TestRank(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	big := int64(4500000)
	bill := home.Card{ID: "bill", Kind: "card_bill_due", At: now.Add(-48 * time.Hour),
		Blocks: []home.Block{{Type: "countdown", Date: "2026-12-12"}, {Type: "amounts", Items: []home.BlockItem{{Label: "Total", Paise: &big}}}}}
	insight := home.Card{ID: "ins", Kind: "agent_insight", At: now}
	goal := home.Card{ID: "goal", Kind: "goal_found", At: now.Add(-time.Hour)}
	pay := home.Card{ID: "p:1", Kind: "new_spend", At: now, Txn: &home.Txn{AmountPaise: 120000}}
	empty := Stats{ShownDays: map[string]int{}, Acted: map[string]bool{}, Mine: map[string]KindStat{}, House: map[string]KindStat{}, NotUseful: map[string]int{}}

	got := Rank([]home.Card{insight, goal, pay, bill}, empty, now)
	if ids(got) != "bill,p:1,ins,goal" {
		t.Fatalf("fixed order: %s", ids(got))
	}
	if !got[0].Fixed || !strings.Contains(got[0].Why, "Due tomorrow") && !strings.Contains(got[0].Why, "Due in 1 day") {
		t.Fatalf("bill why: %+v", got[0])
	}
	if got[2].Fixed {
		t.Fatal("an insight isn't fixed")
	}

	// An insight ignored for 5 days fades below the goal; "Not useful" 3 times mutes the kind.
	st := empty
	st.ShownDays = map[string]int{"ins": 5}
	if got := Rank([]home.Card{insight, goal}, st, now); ids(got) != "goal,ins" || !strings.Contains(got[1].Why, "shown on 5 days") {
		t.Fatalf("fade: %s %q", ids(got), got[1].Why)
	}
	st.NotUseful = map[string]int{"agent_insight": 3, "card_bill_due": 5}
	if got := Rank([]home.Card{insight, bill}, st, now); ids(got) != "bill" {
		t.Fatalf("mute: %s", ids(got))
	}

	// A safety card never fades, whatever was done with it.
	st = empty
	st.ShownDays = map[string]int{"bill": 30}
	st.Mine = map[string]KindStat{"card_bill_due": {Shown: 40, Acted: 0}}
	if got := Rank([]home.Card{pay, bill}, st, now); ids(got) != "bill,p:1" {
		t.Fatalf("safety faded: %s", ids(got))
	}

	// Learning only starts after LearnAfter events, then reorders close calls.
	st = empty
	st.Mine = map[string]KindStat{"goal_checkin": {Shown: 4, Acted: 0}}
	if _, ok := st.Mine["goal_checkin"].Rate(); ok {
		t.Fatal("4 events is too few to learn from")
	}
	st.House = map[string]KindStat{"goal_checkin": {Shown: 20, Acted: 19}}
	st.Mine = map[string]KindStat{}
	c := home.Card{ID: "c", Kind: "goal_checkin", At: now}
	d := home.Card{ID: "d", Kind: "goal_checkin_other", At: now}
	if got := Rank([]home.Card{d, c}, st, now); ids(got) != "c,d" || !strings.Contains(got[0].Why, "usually act") {
		t.Fatalf("household prior: %s %q", ids(got), got[0].Why)
	}
}

func TestMoneyTerm(t *testing.T) {
	if moneyTerm(0) != 0 || moneyTerm(10_000_000) != 1 || moneyTerm(100_000) <= moneyTerm(10_000) {
		t.Fatal("money term")
	}
}

// Below the pinned safety band System 1 alone orders; a card it hasn't scored keeps its rule score.
func TestApplyS1PinsSafety(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	list := Rank([]home.Card{
		{ID: "bill", Kind: "bill_due", At: now},
		{ID: "goal", Kind: "goal_found", At: now},
		{ID: "pay", Kind: "new_spend", At: now},
		{ID: "new", Kind: "context_proposed", At: now},
	}, Stats{}, now)
	out := ApplyS1(list, S1Order{Scores: map[string]float64{"goal": 0.95, "pay": 0.1}, Why: map[string]string{"goal": "Needs you now"}})
	var ids []string
	for _, c := range out {
		ids = append(ids, c.ID)
	}
	if ids[0] != "bill" || ids[1] != "goal" || ids[len(ids)-1] != "pay" || out[1].Why != "Needs you now" {
		t.Fatalf("order %v", ids)
	}
	if got := ApplyS1(list, S1Order{}); got[0].ID != list[0].ID || len(got) != len(list) {
		t.Fatal("no scores must keep the rules' order")
	}
}
