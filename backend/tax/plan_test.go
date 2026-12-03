package tax

import (
	"context"
	"errors"
	"testing"
)

func planRules() *MemRules {
	m := seedRules()
	m.Add(13, "advance_tax.instalments",
		`{"instalments":[{"due":"06-15","cumulative_pct":15},{"due":"09-15","cumulative_pct":45},{"due":"12-15","cumulative_pct":75},{"due":"03-15","cumulative_pct":100}]}`,
		"2016-04-01", "")
	m.SetLookup("advance_tax.instalments", LookupTaxYear)
	return m
}

func TestAdvanceTaxStatus(t *testing.T) {
	ctx := context.Background()
	ds := []Disposal{
		sale(1, "2025-01-10", "2025-06-01", 11000000, 10000000), // short-term gain 1L
		sale(2, "2025-01-10", "2025-10-01", 99000000, 10000000), // after the day: not counted
	}
	st, err := AdvanceTax(ctx, planRules(), d("2025-09-08"), ds)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Instalments) != 4 || !st.Instalments[3].Due.Equal(d("2026-03-15")) {
		t.Fatalf("instalments %+v", st.Instalments)
	}
	if st.Next == nil || !st.Next.Due.Equal(d("2025-09-15")) || st.Next.CumulativePct != 45 {
		t.Fatalf("next %+v", st.Next)
	}
	if got := i64(st.CapitalGains.TotalTaxPaise); got != 208000 { // 20% of 1L + 4% cess
		t.Fatalf("tax so far %d, want 208000", got)
	}
	if st.Trace[0].RuleVersionID != 13 || len(st.RuleVersionIDs) < 2 {
		t.Fatalf("trace %+v ids %v", st.Trace, st.RuleVersionIDs)
	}
	// On a due date that instalment is still next; after the last there is none.
	if st, _ := AdvanceTax(ctx, planRules(), d("2025-12-15"), nil); st.Next == nil || st.Next.CumulativePct != 75 {
		t.Fatalf("on the due date: %+v", st.Next)
	}
	if st, _ := AdvanceTax(ctx, planRules(), d("2026-03-20"), nil); st.Next != nil {
		t.Fatalf("after the last: %+v", st.Next)
	}
	// No approved schedule: an error, never a default.
	if _, err := AdvanceTax(ctx, seedRules(), d("2025-09-08"), ds); !errors.Is(err, ErrNoRule) {
		t.Fatalf("missing rule: %v", err)
	}
}

func lot(id, pool, inst int64, name, bought, qty string, cost int64) OpenLot {
	return OpenLot{LotID: id, PoolID: pool, Pool: "Demat", InstrumentID: inst, Instrument: name, Facts: equity,
		AcquiredOn: d(bought), Qty: qty, CostPaise: cost}
}

func TestHarvestPlan(t *testing.T) {
	ctx := context.Background()
	on := d("2026-03-10")
	realised := []Disposal{
		sale(1, "2023-01-10", "2025-08-01", 15000000, 10000000), // long-term 50k, exempt
		sale(2, "2025-06-10", "2025-09-01", 11000000, 10000000), // short-term 10k, taxed
	}
	lots := []OpenLot{
		// ₹1,000 a unit, now ₹1,500: ₹500 of gain a unit, long-term in the first two lots.
		lot(12, 1, 1, "AAA", "2024-01-01", "100", 10000000),
		lot(11, 1, 1, "AAA", "2023-01-01", "100", 10000000),
		lot(13, 1, 1, "AAA", "2026-01-01", "100", 10000000),
		// ₹2,000 a unit, now ₹1,500: a short-term loss.
		lot(21, 1, 2, "BBB", "2025-12-01", "10", 2000000),
		lot(31, 1, 3, "CCC", "2020-01-01", "10", 100000),
		lot(41, 1, 4, "DDD", "2020-01-01", "10", 100000),
	}
	prices := map[int64]Price{
		1: {PaisePerUnit: "150000", AsOf: d("2026-03-09")},
		2: {PaisePerUnit: "150000.0000", AsOf: d("2026-03-09")},
		4: {PaisePerUnit: "150000", AsOf: d("2026-02-01")},
	}
	plan, err := Harvest(ctx, planRules(), on, realised, lots, prices)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Complete || i64(plan.TaxSoFarPaise) != 208000 {
		t.Fatalf("plan %+v", plan)
	}
	if plan.ExemptionUsedPaise != 5000000 || plan.ExemptionLeftPaise != 7500000 {
		t.Fatalf("exemption used %d left %d", plan.ExemptionUsedPaise, plan.ExemptionLeftPaise)
	}
	if len(plan.Gains) != 1 {
		t.Fatalf("gains %+v", plan.Gains)
	}
	g := plan.Gains[0]
	// 75k of exemption left at ₹500 a unit: 150 units, FIFO from the 2023 lot.
	if g.Instrument != "AAA" || g.Qty != "150" || g.GainPaise != 7500000 || g.CostPaise != 15000000 || g.HeldQty != "300" {
		t.Fatalf("gain candidate %+v", g)
	}
	if len(plan.Losses) != 1 || plan.Losses[0].Instrument != "BBB" || plan.Losses[0].GainPaise != -500000 ||
		plan.Losses[0].ExtraTaxPaise != -104000 { // 20% of 5k + cess
		t.Fatalf("losses %+v", plan.Losses)
	}
	if len(plan.Skipped) != 2 {
		t.Fatalf("skipped %v", plan.Skipped)
	}

	// Fund units sell to three decimals, at ₹10 (1,000 paise) of gain a unit.
	fund := Facts{AssetClass: "equity_mf", Listed: false, STTPaid: true, FactsSource: "owner"}
	flots := []OpenLot{{LotID: 51, PoolID: 2, Pool: "Folio", InstrumentID: 5, Instrument: "FUND", Facts: fund,
		AcquiredOn: d("2022-01-01"), Qty: "20000.5", CostPaise: 200005000}}
	plan, err = Harvest(ctx, planRules(), on, []Disposal{sale(1, "2023-01-10", "2025-08-01", 22499667, 10000000)}, flots,
		map[int64]Price{5: {PaisePerUnit: "11000", AsOf: d("2026-03-10")}})
	if err != nil {
		t.Fatal(err)
	}
	// 333 paise of exemption left. 0.336 units (336 paise of gain) still adds no tax: 3 paise taxed
	// at 12.5% rounds to nothing. 0.337 units would add a paisa.
	if len(plan.Gains) != 1 || plan.Gains[0].Qty != "0.336" || plan.ExemptionLeftPaise != 333 {
		t.Fatalf("fund gains %+v left %d", plan.Gains, plan.ExemptionLeftPaise)
	}

	// Nothing sold yet this year: the whole exemption is left, read from its rule.
	plan, err = Harvest(ctx, planRules(), on, nil, lots[:2], prices)
	if err != nil || !plan.Complete || plan.ExemptionLimitPaise != 12500000 || plan.ExemptionLeftPaise != 12500000 ||
		len(plan.Gains) != 1 || plan.Gains[0].Qty != "200" {
		t.Fatalf("fresh year: %+v %v", plan, err)
	}

	// Guessed facts block the whole plan rather than planning around them.
	guess := sale(9, "2023-01-10", "2025-08-01", 15000000, 10000000)
	guess.Facts.FactsSource = "guess"
	plan, err = Harvest(ctx, planRules(), on, []Disposal{guess}, lots, prices)
	if err != nil || plan.Complete || len(plan.Blocked) == 0 || len(plan.Gains) != 0 {
		t.Fatalf("blocked plan %+v %v", plan, err)
	}
}
