package tax

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// seedRules mirrors the draft seeds of schema.sql and migration 031, as an approved set. Golden
// tests pin what the engine does with these values; the values themselves are the owner's to
// approve through the rule workflow.
func seedRules() *MemRules {
	m := &MemRules{}
	m.Add(1, "cg.holding.equity_share", `{"listed":12,"unlisted":24}`, "2018-04-01", "").
		Add(2, "cg.holding.equity_oriented_fund_unit", `{"listed":12,"unlisted":12}`, "2018-04-01", "").
		Add(3, "cg.rate.equity_share", `{"listed":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"indexation":false,"exemption":true}}}`, "2018-04-01", "2024-07-23").
		Add(4, "cg.rate.equity_share", `{"listed":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"indexation":false,"exemption":true}}}`, "2024-07-23", "").
		Add(5, "cg.rate.equity_oriented_fund_unit", `{"listed":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"exemption":true}},"unlisted":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"exemption":true}}}`, "2018-04-01", "2024-07-23").
		Add(6, "cg.rate.equity_oriented_fund_unit", `{"listed":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"exemption":true}},"unlisted":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"exemption":true}}}`, "2024-07-23", "").
		Add(7, "cg.ltcg_exemption", `{"amount_paise":10000000}`, "2018-04-01", "2024-04-01").
		Add(8, "cg.ltcg_exemption", `{"amount_paise":12500000}`, "2024-04-01", "").
		Add(9, "cg.grandfathering_cutoff", `{"date":"2018-01-31"}`, "2018-04-01", "").
		Add(10, "tax.cess", `{"rate":0.04}`, "2018-04-01", "").
		Add(11, "cg.classify", `{"jsonlogic":{"if":[{"==":[{"var":"asset_class"},"equity_share"]},"equity_share",{"==":[{"var":"asset_class"},"equity_mf"]},"equity_oriented_fund_unit",null]}}`, "2018-04-01", "").
		Add(12, "cg.deemed_short_term", `{"jsonlogic":{"!":[true]}}`, "2018-04-01", "")
	m.SetLookup("cg.ltcg_exemption", LookupTaxYear).SetLookup("tax.cess", LookupTaxYear)
	return m
}

func d(s string) time.Time { return mustDate(s) }

var equity = Facts{AssetClass: "equity_share", Listed: true, STTPaid: true, FactsSource: "statement"}

func sale(id int64, bought, sold string, proceeds, cost int64) Disposal {
	return Disposal{ID: id, Instrument: "SYNTH", Facts: equity, AcquiredOn: d(bought), SoldOn: d(sold), Qty: "100",
		ProceedsPaise: proceeds, CostPaise: cost}
}

func run(t *testing.T, rules Rules, fy string, ds ...Disposal) *CGResult {
	t.Helper()
	r, err := CapitalGains(context.Background(), rules, fy, ds)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func i64(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func TestSplitYearRatesFollowTheSaleDate(t *testing.T) {
	// The two regression rows of schema.sql, run through the full computation.
	r := run(t, seedRules(), "2024-25", sale(1, "2023-01-10", "2024-07-22", 60000000, 10000000))
	if got := i64(r.TaxPaise); got != 3750000 {
		t.Fatalf("22 Jul 2024: tax %d, want 3750000 (10%% of 5L - 1.25L)", got)
	}
	if got := i64(r.CessPaise); got != 150000 {
		t.Fatalf("cess %d, want 150000", got)
	}
	r = run(t, seedRules(), "2024-25", sale(1, "2023-01-10", "2024-07-23", 60000000, 10000000))
	if got := i64(r.TaxPaise); got != 4687500 {
		t.Fatalf("23 Jul 2024: tax %d, want 4687500 (12.5%% of 5L - 1.25L)", got)
	}
	if !r.Complete || len(r.RuleVersionIDs) == 0 {
		t.Fatalf("complete=%v rules=%v", r.Complete, r.RuleVersionIDs)
	}
}

func TestExemptionGoesToTheHigherRateFirst(t *testing.T) {
	// 1L of LTCG at 10% (before 23 Jul) and 1L at 12.5% (after): the 1.25L exemption covers the
	// 12.5% gains first, leaving 75k at 10%.
	r := run(t, seedRules(), "2024-25",
		sale(1, "2022-05-01", "2024-07-01", 20000000, 10000000),
		sale(2, "2022-05-01", "2024-09-01", 20000000, 10000000))
	if got := i64(r.TaxPaise); got != 750000 {
		t.Fatalf("tax %d, want 750000", got)
	}
	if r.ExemptionUsedPaise != 12500000 {
		t.Fatalf("exemption used %d", r.ExemptionUsedPaise)
	}
}

func TestOldExemptionBeforeFY2024(t *testing.T) {
	r := run(t, seedRules(), "2023-24", sale(1, "2021-05-01", "2023-09-01", 30000000, 10000000))
	if got := i64(r.TaxPaise); got != 1000000 { // 10% of (2L - 1L)
		t.Fatalf("tax %d, want 1000000", got)
	}
}

func TestLossesSetOff(t *testing.T) {
	// A short-term loss in the same bucket nets off; a short-term loss beyond short-term gains
	// reduces long-term gains; a long-term loss never touches short-term gains.
	r := run(t, seedRules(), "2024-25",
		sale(1, "2024-08-01", "2024-09-01", 20000000, 10000000), // STCG 1L at 20%
		sale(2, "2024-08-01", "2024-10-01", 7000000, 10000000),  // STCL 30k
	)
	if got := i64(r.TaxPaise); got != 1400000 {
		t.Fatalf("tax %d, want 1400000 (20%% of 70k)", got)
	}
	r = run(t, seedRules(), "2024-25",
		sale(1, "2024-08-01", "2024-10-01", 10000000, 30000000), // STCL 2L
		sale(2, "2022-08-01", "2024-10-01", 40000000, 10000000), // LTCG 3L at 12.5%
	)
	if got := i64(r.TaxPaise); got != 0 { // 3L - 2L = 1L, under the exemption
		t.Fatalf("tax %d, want 0", got)
	}
	r = run(t, seedRules(), "2024-25",
		sale(1, "2022-08-01", "2024-10-01", 10000000, 30000000), // LTCL 2L
		sale(2, "2024-08-01", "2024-10-01", 20000000, 10000000), // STCG 1L
	)
	if got := i64(r.TaxPaise); got != 2000000 || r.LongLossCarriedPaise != 20000000 {
		t.Fatalf("tax %d carried %d, want 2000000 and 2L carried", got, r.LongLossCarriedPaise)
	}
}

func TestHoldingPeriodIsCalendarMonths(t *testing.T) {
	r := run(t, seedRules(), "2024-25", sale(1, "2024-02-29", "2025-02-28", 20000000, 10000000))
	if r.Disposals[0].Term != "short" {
		t.Fatalf("29 Feb 2024 to 28 Feb 2025 is not more than 12 months: %+v", r.Disposals[0])
	}
	r = run(t, seedRules(), "2024-25", sale(1, "2024-02-29", "2025-03-01", 20000000, 10000000))
	if r.Disposals[0].Term != "long" {
		t.Fatalf("29 Feb 2024 to 1 Mar 2025 is long-term: %+v", r.Disposals[0])
	}
	if got := AddMonths(d("2024-01-31"), 1); !got.Equal(d("2024-02-29")) {
		t.Fatalf("AddMonths clamps: %s", got)
	}
}

func TestGrandfathering(t *testing.T) {
	fmv := int64(15000)                                        // 150 per unit
	s := sale(1, "2017-06-01", "2024-08-01", 2000000, 1000000) // 100 units: sold at 200, cost 100
	s.Facts.FMV2018 = &fmv
	r := run(t, seedRules(), "2024-25", s)
	if dr := r.Disposals[0]; dr.CostUsedPaise != 1500000 || dr.GainPaise != 500000 {
		t.Fatalf("grandfathered cost %d gain %d, want 15000.00 and 5000.00", dr.CostUsedPaise, dr.GainPaise)
	}
	// Sold below FMV: the floor is the sale value, so no artificial loss.
	s.ProceedsPaise = 1200000
	r = run(t, seedRules(), "2024-25", s)
	if dr := r.Disposals[0]; dr.CostUsedPaise != 1200000 || dr.GainPaise != 0 {
		t.Fatalf("cost %d gain %d", dr.CostUsedPaise, dr.GainPaise)
	}
	// Without the FMV the disposal is blocked, never computed on raw cost.
	s.Facts.FMV2018 = nil
	r = run(t, seedRules(), "2024-25", s)
	if r.Complete || len(r.Blocked) != 1 || r.TaxPaise != nil {
		t.Fatalf("missing FMV must block: %+v", r)
	}
}

func TestBlockedAndExcluded(t *testing.T) {
	guess := sale(1, "2023-01-01", "2024-08-01", 2000000, 1000000)
	guess.Facts = Facts{AssetClass: "equity_mf", FactsSource: "guess"}
	gold := sale(2, "2023-01-01", "2024-08-01", 2000000, 1000000)
	gold.Facts = Facts{AssetClass: "gold_etf", Listed: true, FactsSource: "owner"}
	intraday := sale(3, "2024-08-01", "2024-08-01", 2000000, 1000000)
	intraday.Speculative = true
	r := run(t, seedRules(), "2024-25", guess, gold, intraday, sale(4, "2024-05-01", "2024-08-01", 2000000, 1000000))
	if r.Complete || r.TaxPaise != nil || len(r.Blocked) != 2 || len(r.Excluded) != 1 {
		t.Fatalf("want 2 blocked, 1 excluded, no tax: %+v", r)
	}
	if !strings.Contains(r.Blocked[1].Reason, "no category") {
		t.Fatalf("gold ETF reason: %s", r.Blocked[1].Reason)
	}
}

func TestMissingRuleIsNeverADefault(t *testing.T) {
	m := &MemRules{}
	r := run(t, m, "2024-25", sale(1, "2023-01-01", "2024-08-01", 2000000, 1000000))
	if r.Complete || len(r.Blocked) != 1 || !strings.Contains(r.Blocked[0].Reason, "cg.classify") {
		t.Fatalf("%+v", r)
	}
	if _, err := m.At(context.Background(), "tax.cess", d("2024-04-01")); !errors.Is(err, ErrNoRule) {
		t.Fatal(err)
	}
}

func TestSlabIncomeIsReportedNotTaxed(t *testing.T) {
	m := seedRules()
	m.Add(20, "cg.classify", `{"jsonlogic":"other_unit"}`, "2000-01-01", "2018-04-01")
	m.Add(21, "cg.deemed_short_term", `{"jsonlogic":{"!":[true]}}`, "2000-01-01", "2018-04-01")
	m.Add(22, "cg.holding.other_unit", `{"listed":36,"unlisted":36}`, "2000-01-01", "")
	m.Add(23, "cg.rate.other_unit", `{"listed":{"stcg":{"mode":"slab"},"ltcg":{"mode":"flat","rate":0.2,"indexation":true}}}`, "2000-01-01", "")
	s := sale(1, "2016-01-01", "2017-06-01", 2000000, 1000000)
	r := run(t, m, "2017-18", s)
	if r.SlabIncomePaise != 1000000 || i64(r.TaxPaise) != 0 || !r.Complete {
		t.Fatalf("slab: %+v", r)
	}
}

func TestTraceNamesEveryRule(t *testing.T) {
	r := run(t, seedRules(), "2024-25", sale(1, "2023-01-10", "2024-07-23", 60000000, 10000000))
	seen := map[int64]bool{}
	for _, s := range r.Disposals[0].Trace {
		seen[s.RuleVersionID] = true
	}
	for _, s := range r.Trace {
		seen[s.RuleVersionID] = true
	}
	for _, id := range r.RuleVersionIDs {
		if !seen[id] {
			t.Errorf("rule version %d used but not in any trace step", id)
		}
	}
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), "12.5%") {
		t.Fatalf("trace should show the rate: %s", b)
	}
}

func TestEngineFnMatchesSchemaRegressionRows(t *testing.T) {
	for _, c := range []struct {
		asOf string
		want int64
	}{{"2024-07-22", 3750000}, {"2024-07-23", 4687500}} {
		out, err := RunEngineFn(context.Background(), seedRules(), "cg_ltcg_tax", d(c.asOf),
			json.RawMessage(`{"category":"equity_share","listed":true,"gain_paise":50000000,"exemption_used_paise":0,"holding_months":18}`))
		if err != nil {
			t.Fatal(err)
		}
		if out["ltcg_tax_paise"] != c.want {
			t.Fatalf("%s: %v want %d", c.asOf, out, c.want)
		}
	}
}

func TestJSONLogic(t *testing.T) {
	data := map[string]any{"a": 3.0, "s": "2024-07-23", "n": nil, "o": map[string]any{"x": "y"}}
	for _, c := range []struct {
		rule string
		want any
	}{
		{`{"<":[1,{"var":"a"},5]}`, true},
		{`{">=":[{"var":"s"},"2024-07-23"]}`, true},
		{`{"if":[{"var":"n"},"a",{"==":[{"var":"o.x"},"y"]},"b","c"]}`, "b"},
		{`{"in":["x",["x","z"]]}`, true},
		{`{"and":[true,{"!":[{"var":"n"}]}]}`, true},
		{`{"missing":["a","zz"]}`, []any{"zz"}},
		{`{"cat":["a",1]}`, "a1"},
	} {
		var r any
		if err := json.Unmarshal([]byte(c.rule), &r); err != nil {
			t.Fatal(err)
		}
		got, err := evalLogic(r, data)
		if err != nil {
			t.Fatalf("%s: %v", c.rule, err)
		}
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(c.want)
		if string(gb) != string(wb) {
			t.Errorf("%s = %s, want %s", c.rule, gb, wb)
		}
	}
	var r any
	json.Unmarshal([]byte(`{"map":[[1],{"var":""}]}`), &r)
	if _, err := evalLogic(r, data); err == nil {
		t.Fatal("unsupported operators must fail")
	}
}
