package spending

import (
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/home"
)

func TestDefaultClass(t *testing.T) {
	for acct, want := range map[string]Class{
		"Expenses:Food:Delivery":               Spend,
		"Expenses:Food:Groceries":              Spend,
		"Expenses:Shopping:Clothes":            Spend,
		"Expenses:Health:Insurance":            Obligation,
		"Expenses:Health:Medical":              Obligation,
		"Expenses:Health:Fitness":              Spend,
		"Expenses:Utilities:Electricity":       Obligation,
		"Expenses:Home:Rent":                   Obligation,
		"Expenses:Home:Staff":                  Obligation,
		"Expenses:Home:Repairs":                Spend,
		"Expenses:Education:Fees":              Obligation,
		"Expenses:Education:Books":             Spend,
		"Expenses:Insurance:Car":               Obligation,
		"Expenses:Investments:Asha:STT":        Obligation,
		"Expenses:Taxes":                       Obligation,
		"Expenses:Entertainment:Subscriptions": Spend,
		"Expenses:Car:Insurance-Premium":       Obligation,
	} {
		if got := DefaultClass(acct); got != want {
			t.Errorf("%s: %s, want %s", acct, got, want)
		}
	}
	cs := Classes{"Expenses:Food": Obligation, "Expenses:Food:Delivery": Spend, "Expenses:Health:Medical": Spend}
	for acct, want := range map[string]Class{"Expenses:Food:Groceries": Obligation, "Expenses:Food:Delivery": Spend,
		"Expenses:Health:Medical": Spend, "Expenses:Home:Rent": Obligation} {
		if got, _ := cs.Of(acct); got != want {
			t.Errorf("override %s: %s, want %s", acct, got, want)
		}
	}
}

func day(t time.Time) string { return t.Format("2006-01-02") }

// spend makes a History spend row of the member's share.
func spend(id int64, d time.Time, acct string, paise int64, ctx ...string) home.Row {
	return home.Row{EntryID: id, Date: day(d), Kind: "spend", Name: "Payee", CategoryAccount: acct, MySharePaise: paise, Contexts: ctx}
}

func TestComputeWeek(t *testing.T) {
	today := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	var rows []home.Row
	id := int64(0)
	add := func(d time.Time, acct string, p int64, ctx ...string) {
		id++
		rows = append(rows, spend(id, d, acct, p, ctx...))
	}
	// Ten weeks back: food ₹2,000 a week (two payments), groceries ₹3,000, rent ₹30,000 once a month.
	for w := 1; w <= 10; w++ {
		end := today.AddDate(0, 0, -7*w)
		add(end.AddDate(0, 0, -1), "Expenses:Food:Delivery", 100000)
		add(end.AddDate(0, 0, -3), "Expenses:Food:Dining", 100000)
		add(end.AddDate(0, 0, -2), "Expenses:Food:Groceries", 300000)
		if w%4 == 0 {
			add(end, "Expenses:Home:Rent", 3000000)
		}
	}
	// This week: food jumps to ₹5,500 over three payments, groceries about usual, rent, a trip, a
	// big one-off shopping payment (one payment: not a category trend).
	add(today, "Expenses:Food:Delivery", 250000)
	add(today.AddDate(0, 0, -1), "Expenses:Food:Dining", 200000)
	add(today.AddDate(0, 0, -2), "Expenses:Food:Delivery", 100000)
	add(today.AddDate(0, 0, -3), "Expenses:Food:Groceries", 290000)
	add(today.AddDate(0, 0, -4), "Expenses:Home:Rent", 3000000)
	add(today.AddDate(0, 0, -5), "Expenses:Food:Dining", 900000, "Goa trip")
	add(today.AddDate(0, 0, -2), "Expenses:Shopping:Electronics", 400000)
	first := day(today.AddDate(0, 0, -80))

	r := Compute(Week, today, rows, Classes{}, Links{}, first)
	if r.Learning || r.From != "2026-12-08" || r.To != "2026-12-14" {
		t.Fatalf("window %s..%s learning %v", r.From, r.To, r.Learning)
	}
	if r.SpendPaise != 250000+200000+100000+290000+400000 {
		t.Errorf("spend %d", r.SpendPaise)
	}
	if r.UsualPaise != 500000 {
		t.Errorf("usual %d, want 500000", r.UsualPaise)
	}
	if r.ObligationPaise != 3000000 || r.BudgetPaise != 900000 || len(r.Budgets) != 1 || r.Budgets[0].Name != "Goa trip" {
		t.Errorf("obligations %d budgets %d %+v", r.ObligationPaise, r.BudgetPaise, r.Budgets)
	}
	if r.Verdict != "up" {
		t.Errorf("verdict %s", r.Verdict)
	}
	lines := map[string]Line{}
	for _, l := range r.Groups {
		lines[l.Name] = l
	}
	food := lines["Food"]
	// Food includes groceries: ₹8,400 against ₹5,000 is 1.68× and ₹3,400 more: up.
	if food.Paise != 840000 || food.UsualPaise != 500000 || food.Change != "up" {
		t.Errorf("food %+v", food)
	}
	if lines["Shopping"].Change != "" {
		t.Errorf("one big shopping payment is not a trend: %+v", lines["Shopping"])
	}
	if len(food.Subs) != 3 || len(food.Biggest) != 3 || food.Biggest[0].Paise != 290000 {
		t.Errorf("food detail %+v %+v", food.Subs, food.Biggest)
	}
	if len(r.Obligations) != 1 || r.Obligations[0].Name != "Home" {
		t.Errorf("obligations %+v", r.Obligations)
	}
	if len(r.Trend) != 9 || r.Trend[8] != r.SpendPaise || r.Trend[0] != 500000 {
		t.Errorf("trend %v", r.Trend)
	}

	// The household says food is an obligation: nothing is up any more, and it moves across.
	r = Compute(Week, today, rows, Classes{"Expenses:Food": Obligation}, Links{}, first)
	for _, l := range r.Groups {
		if l.Name == "Food" {
			t.Errorf("food still a spend")
		}
	}
	// A payment that paid a known bill is an obligation whatever its category.
	r = Compute(Week, today, rows, Classes{}, Links{Entries: map[int64]bool{id: true}}, first)
	for _, l := range r.Groups {
		if l.Name == "Shopping" {
			t.Errorf("linked payment still a spend")
		}
	}
	// Not enough history: learning, nothing flagged.
	r = Compute(Week, today, rows, Classes{}, Links{}, day(today.AddDate(0, 0, -20)))
	if !r.Learning || r.Verdict != "learning" {
		t.Errorf("learning %v %s", r.Learning, r.Verdict)
	}
	for _, l := range r.Groups {
		if l.Change != "" {
			t.Errorf("flagged while learning: %+v", l)
		}
	}
}

func TestComputeMonthDown(t *testing.T) {
	end := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) // a whole month: November
	var rows []home.Row
	id := int64(0)
	for m := 1; m <= 3; m++ {
		s := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).AddDate(0, -m, 0)
		for d := 0; d < 20; d += 2 {
			id++
			rows = append(rows, spend(id, s.AddDate(0, 0, d), "Expenses:Food:Dining", 200000)) // ₹20,000 a month
		}
	}
	for d := 0; d < 20; d += 4 {
		id++
		rows = append(rows, spend(id, end.AddDate(0, 0, -d), "Expenses:Food:Dining", 200000)) // ₹10,000
	}
	r := Compute(Month, end, rows, Classes{}, Links{}, "2026-07-01")
	if r.From != "2026-11-01" || r.UsualPaise != 2000000 || r.SpendPaise != 1000000 || r.Verdict != "down" {
		t.Fatalf("%s usual %d spend %d %s", r.From, r.UsualPaise, r.SpendPaise, r.Verdict)
	}
	if r.Groups[0].Change != "down" {
		t.Errorf("food %+v", r.Groups[0])
	}
	// Mid-month compares the same days of earlier months: 1–10 Dec against 1–10 of each month.
	cur, base := windows(Month, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	if day(cur.from) != "2026-12-01" || day(base[0].to) != "2026-11-10" || day(base[2].from) != "2026-09-01" {
		t.Errorf("windows %v %v", cur, base)
	}
	// 31 March compares with whole months (February is shorter).
	_, base = windows(Month, time.Date(2027, 3, 30, 0, 0, 0, 0, time.UTC))
	if day(base[0].to) != "2027-02-28" {
		t.Errorf("feb %v", base[0])
	}
}

func TestMedianRatio(t *testing.T) {
	if median([]int64{5, 1, 9, 3}) != 4 || median([]int64{7}) != 7 || median(nil) != 0 {
		t.Error("median")
	}
	if ratio(1000, 1.5) != 1500 || ratio(1000, 0.6) != 600 {
		t.Error("ratio")
	}
	if pct(130, 100) != 30 || pct(70, 100) != -30 {
		t.Error("pct")
	}
}
