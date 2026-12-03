package tax

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"time"
)

// RunEngineFn runs one rule_test row: engine_fn names the computation, as_of the transaction date,
// input its arguments. The result is compared with the row's expected JSON, key by key.
func RunEngineFn(ctx context.Context, rules Rules, fn string, asOf time.Time, input json.RawMessage) (map[string]any, error) {
	switch fn {
	case "cg_ltcg_tax":
		return ltcgTax(ctx, rules, asOf, input)
	}
	return nil, fmt.Errorf("unknown engine_fn %q", fn)
}

// ltcgTax: the tax on one long-term gain sold on asOf, after what is left of the year's
// exemption. Input: category, listed, gain_paise, exemption_used_paise, holding_months.
func ltcgTax(ctx context.Context, rules Rules, asOf time.Time, input json.RawMessage) (map[string]any, error) {
	var in struct {
		Category           string `json:"category"`
		Listed             bool   `json:"listed"`
		GainPaise          int64  `json:"gain_paise"`
		ExemptionUsedPaise int64  `json:"exemption_used_paise"`
		HoldingMonths      int    `json:"holding_months"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	hr, err := ruleAt(ctx, rules, "cg.holding."+in.Category, asOf)
	if err != nil {
		return nil, err
	}
	var hold map[string]int
	if err := decode(hr.Value, &hold); err != nil {
		return nil, err
	}
	listing := "unlisted"
	if in.Listed {
		listing = "listed"
	}
	if in.HoldingMonths <= hold[listing] {
		return nil, fmt.Errorf("held %d months: not long-term under cg.holding.%s (%d)", in.HoldingMonths, in.Category, hold[listing])
	}
	rr, err := ruleAt(ctx, rules, "cg.rate."+in.Category, asOf)
	if err != nil {
		return nil, err
	}
	var rate map[string]*regime
	if err := decode(rr.Value, &rate); err != nil {
		return nil, err
	}
	reg := rate[listing]
	if reg == nil || reg.LTCG == nil || reg.LTCG.Mode != "flat" {
		return nil, fmt.Errorf("cg.rate.%s has no flat %s long-term rate", in.Category, listing)
	}
	taxable := in.GainPaise
	if reg.LTCG.Exemption {
		er, err := ruleAt(ctx, rules, "cg.ltcg_exemption", asOf)
		if err != nil {
			return nil, err
		}
		var ex struct {
			AmountPaise int64 `json:"amount_paise"`
		}
		if err := decode(er.Value, &ex); err != nil {
			return nil, err
		}
		taxable -= max(ex.AmountPaise-in.ExemptionUsedPaise, 0)
	}
	r, ok := new(big.Rat).SetString(reg.LTCG.Rate.String())
	if !ok {
		return nil, fmt.Errorf("rate %q is not a number", reg.LTCG.Rate)
	}
	t := roundRat(r.Mul(r, new(big.Rat).SetInt64(max(taxable, 0))))
	return map[string]any{"ltcg_tax_paise": t}, nil
}
