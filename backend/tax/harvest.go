package tax

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// OpenLot is what is left of one purchase: its remaining quantity and the cost of that quantity.
type OpenLot struct {
	LotID        int64     `json:"lot_id"`
	PoolID       int64     `json:"pool_id"`
	Pool         string    `json:"pool"`
	InstrumentID int64     `json:"instrument_id"`
	Instrument   string    `json:"instrument"`
	ISIN         string    `json:"isin,omitempty"`
	Facts        Facts     `json:"facts"`
	AcquiredOn   time.Time `json:"acquired_on"`
	Qty          string    `json:"qty"`
	CostPaise    int64     `json:"cost_paise"`
}

// Price is a unit price in paise (a decimal: NAVs have more places than the paisa).
type Price struct {
	PaisePerUnit string    `json:"paise_per_unit"`
	AsOf         time.Time `json:"as_of"`
	Source       string    `json:"source"`
}

// HarvestCandidate is one sale the plan suggests looking at, worked out by the capital-gains
// engine: a sale of Qty units FIFO from one pool, at Price, on the plan's day.
type HarvestCandidate struct {
	PoolID        int64  `json:"pool_id"`
	Pool          string `json:"pool"`
	InstrumentID  int64  `json:"instrument_id"`
	Instrument    string `json:"instrument"`
	ISIN          string `json:"isin,omitempty"`
	Qty           string `json:"qty"`
	HeldQty       string `json:"held_qty"`
	Price         Price  `json:"price"`
	ProceedsPaise int64  `json:"proceeds_paise"`
	CostPaise     int64  `json:"cost_paise"`
	GainPaise     int64  `json:"gain_paise"`
	// ExtraTaxPaise is the change in the year's tax if this sale were made (and no other plan
	// sale): zero for a gain candidate, negative for a loss that saves tax.
	ExtraTaxPaise int64 `json:"extra_tax_paise"`
}

// HarvestPlan is, for one owner on one day, which sales would realise gains with no extra tax (the
// annual long-term exemption not yet used) and which would realise losses that cut this year's tax.
// Every candidate is computed independently: the exemption left is shared, so selling one candidate
// in full uses up room the others assumed.
type HarvestPlan struct {
	FY                  string             `json:"fy"`
	On                  time.Time          `json:"on"`
	Complete            bool               `json:"complete"`
	Blocked             []string           `json:"blocked,omitempty"`
	ExemptionLimitPaise int64              `json:"exemption_limit_paise"`
	ExemptionUsedPaise  int64              `json:"exemption_used_paise"`
	ExemptionLeftPaise  int64              `json:"exemption_left_paise"`
	TaxSoFarPaise       *int64             `json:"tax_so_far_paise,omitempty"`
	Gains               []HarvestCandidate `json:"gains,omitempty"`
	Losses              []HarvestCandidate `json:"losses,omitempty"`
	Skipped             []string           `json:"skipped,omitempty"`
	RuleVersionIDs      []int64            `json:"rule_version_ids"`
}

// MaxPriceAge is how old a price may be for a plan to use it.
const MaxPriceAge = 10 * 24 * time.Hour

// Harvest plans tax-free gain realisation and loss realisation for one owner. realised are the
// year's disposals so far; lots are the open lots; prices are by instrument id. Nothing here is a
// recommendation to trade: it is the tax effect of sales the owner may consider.
func Harvest(ctx context.Context, rules Rules, on time.Time, realised []Disposal, lots []OpenLot, prices map[int64]Price) (*HarvestPlan, error) {
	fy := FYLabel(on)
	rec := &recorder{Rules: rules}
	plan := &HarvestPlan{FY: fy, On: on, Complete: true}
	base, err := CapitalGains(ctx, rec, fy, realised)
	if err != nil {
		return nil, err
	}
	if !base.Complete || base.TotalTaxPaise == nil {
		plan.Complete = false
		for _, b := range base.Blocked {
			plan.Blocked = append(plan.Blocked, b.Reason)
		}
		if len(plan.Blocked) == 0 {
			plan.Blocked = append(plan.Blocked, base.Warnings...)
		}
		plan.RuleVersionIDs = rec.ids()
		return plan, nil
	}
	baseTax := *base.TotalTaxPaise
	plan.TaxSoFarPaise = &baseTax
	plan.ExemptionLimitPaise, plan.ExemptionUsedPaise = base.ExemptionLimitPaise, base.ExemptionUsedPaise
	if plan.ExemptionLimitPaise == 0 {
		// Nothing realised has needed the exemption yet, so the run did not read it.
		er, err := ruleAt(ctx, rec, "cg.ltcg_exemption", FYStart(on))
		if err != nil {
			if !errors.Is(err, ErrNoRule) {
				return nil, err
			}
			plan.Complete, plan.TaxSoFarPaise = false, nil
			plan.Blocked = append(plan.Blocked, err.Error())
			plan.RuleVersionIDs = rec.ids()
			return plan, nil
		}
		var ex struct {
			AmountPaise int64 `json:"amount_paise"`
		}
		if err := decode(er.Value, &ex); err != nil {
			return nil, fmt.Errorf("cg.ltcg_exemption version %d: %w", er.ID, err)
		}
		plan.ExemptionLimitPaise = ex.AmountPaise
	}

	plan.ExemptionLeftPaise = max(plan.ExemptionLimitPaise-plan.ExemptionUsedPaise, 0)

	groups := map[[2]int64][]OpenLot{}
	var keys [][2]int64
	for _, l := range lots {
		k := [2]int64{l.PoolID, l.InstrumentID}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], l)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	for _, k := range keys {
		g := groups[k]
		sort.Slice(g, func(i, j int) bool {
			if !g[i].AcquiredOn.Equal(g[j].AcquiredOn) {
				return g[i].AcquiredOn.Before(g[j].AcquiredOn)
			}
			return g[i].LotID < g[j].LotID
		})
		label := fmt.Sprintf("%s in %s", g[0].Instrument, g[0].Pool)
		p, ok := prices[k[1]]
		if !ok {
			plan.Skipped = append(plan.Skipped, label+": no price")
			continue
		}
		if on.Sub(p.AsOf) > MaxPriceAge {
			plan.Skipped = append(plan.Skipped, fmt.Sprintf("%s: the latest price is from %s", label, p.AsOf.Format("2 Jan 2006")))
			continue
		}
		h, err := newHolding(g, p, on)
		if err != nil {
			return nil, err
		}
		taxAt := func(q *big.Rat) (int64, error) {
			res, err := CapitalGains(ctx, rec, fy, append(append([]Disposal(nil), realised...), h.sell(q)...))
			if err != nil {
				return 0, err
			}
			if !res.Complete || res.TotalTaxPaise == nil {
				return 0, errIncomplete{res}
			}
			return *res.TotalTaxPaise, nil
		}
		gain, why, err := h.maxTaxFree(taxAt, baseTax)
		if err != nil {
			return nil, err
		}
		if why != "" {
			plan.Skipped = append(plan.Skipped, label+": "+why)
			continue
		}
		if gain != nil {
			plan.Gains = append(plan.Gains, *gain)
		}
		if baseTax > 0 {
			c := h.candidate(h.total)
			if c.GainPaise < 0 {
				t, err := taxAt(h.total)
				if err != nil {
					if ie, ok := err.(errIncomplete); ok {
						plan.Skipped = append(plan.Skipped, label+": "+ie.reason())
						continue
					}
					return nil, err
				}
				if t < baseTax {
					c.ExtraTaxPaise = t - baseTax
					plan.Losses = append(plan.Losses, c)
				}
			}
		}
	}
	sort.SliceStable(plan.Gains, func(i, j int) bool { return plan.Gains[i].GainPaise > plan.Gains[j].GainPaise })
	sort.SliceStable(plan.Losses, func(i, j int) bool { return plan.Losses[i].ExtraTaxPaise < plan.Losses[j].ExtraTaxPaise })
	plan.RuleVersionIDs = rec.ids()
	return plan, nil
}

type errIncomplete struct{ res *CGResult }

func (e errIncomplete) Error() string { return e.reason() }
func (e errIncomplete) reason() string {
	if len(e.res.Blocked) > 0 {
		return e.res.Blocked[0].Reason
	}
	return strings.Join(e.res.Warnings, "; ")
}

type holding struct {
	lots  []OpenLot
	qty   []*big.Rat
	price *big.Rat
	p     Price
	on    time.Time
	total *big.Rat
	step  *big.Rat // the smallest quantity that can be sold
}

func newHolding(lots []OpenLot, p Price, on time.Time) (*holding, error) {
	h := &holding{lots: lots, p: p, on: on, total: new(big.Rat)}
	var ok bool
	if h.price, ok = new(big.Rat).SetString(p.PaisePerUnit); !ok || h.price.Sign() <= 0 {
		return nil, fmt.Errorf("price %q is not a positive number", p.PaisePerUnit)
	}
	for _, l := range lots {
		q, ok := new(big.Rat).SetString(l.Qty)
		if !ok || q.Sign() <= 0 {
			return nil, fmt.Errorf("lot %d: quantity %q", l.LotID, l.Qty)
		}
		h.qty = append(h.qty, q)
		h.total.Add(h.total, q)
	}
	h.step = big.NewRat(1, 1)
	if c := lots[0].Facts.AssetClass; strings.HasSuffix(c, "_mf") || strings.HasSuffix(c, "_fof") {
		h.step = big.NewRat(1, 1000) // fund units are sold to three decimal places
	}
	return h, nil
}

// sell is the disposals a FIFO sale of q units would make, one per lot touched.
func (h *holding) sell(q *big.Rat) []Disposal {
	left := new(big.Rat).Set(q)
	var out []Disposal
	for i, l := range h.lots {
		if left.Sign() <= 0 {
			break
		}
		take := new(big.Rat).Set(h.qty[i])
		if take.Cmp(left) > 0 {
			take.Set(left)
		}
		left.Sub(left, take)
		proceeds := roundRat(new(big.Rat).Mul(take, h.price))
		cost := roundRat(new(big.Rat).Quo(new(big.Rat).Mul(new(big.Rat).SetInt64(l.CostPaise), take), h.qty[i]))
		out = append(out, Disposal{ID: -l.LotID, Instrument: l.Instrument, ISIN: l.ISIN, Facts: l.Facts,
			AcquiredOn: l.AcquiredOn, SoldOn: h.on, Qty: ratText(take), ProceedsPaise: proceeds, CostPaise: cost})
	}
	return out
}

func (h *holding) candidate(q *big.Rat) HarvestCandidate {
	l := h.lots[0]
	c := HarvestCandidate{PoolID: l.PoolID, Pool: l.Pool, InstrumentID: l.InstrumentID, Instrument: l.Instrument,
		ISIN: l.ISIN, Qty: ratText(q), HeldQty: ratText(h.total), Price: h.p}
	for _, d := range h.sell(q) {
		c.ProceedsPaise += d.ProceedsPaise
		c.CostPaise += d.CostPaise
	}
	c.GainPaise = c.ProceedsPaise - c.CostPaise
	return c
}

// maxTaxFree finds the most units that can be sold, FIFO, without raising the year's tax. Lot
// boundaries are tried in order; inside the first lot that would raise the tax, the quantity is
// found by bisection in whole selling steps.
func (h *holding) maxTaxFree(taxAt func(*big.Rat) (int64, error), baseTax int64) (*HarvestCandidate, string, error) {
	ok := func(q *big.Rat) (bool, string, error) {
		t, err := taxAt(q)
		if ie, is := err.(errIncomplete); is {
			return false, ie.reason(), nil
		}
		return err == nil && t <= baseTax, "", err
	}
	best := new(big.Rat)
	cum := new(big.Rat)
	for i := range h.lots {
		next := new(big.Rat).Add(cum, h.qty[i])
		good, why, err := ok(next)
		if err != nil || why != "" {
			return nil, why, err
		}
		if good {
			best.Set(next)
			cum = next
			continue
		}
		// Bisection over steps inside this lot: lo passes, hi fails.
		lo, hi := new(big.Rat).Set(cum), next
		for {
			steps := new(big.Rat).Quo(new(big.Rat).Sub(hi, lo), h.step)
			if steps.Cmp(big.NewRat(1, 1)) <= 0 {
				break
			}
			half := new(big.Int).Quo(steps.Num(), new(big.Int).Mul(steps.Denom(), big.NewInt(2)))
			mid := new(big.Rat).Add(lo, new(big.Rat).Mul(new(big.Rat).SetInt(half), h.step))
			if mid.Cmp(lo) <= 0 {
				break
			}
			good, why, err := ok(mid)
			if err != nil || why != "" {
				return nil, why, err
			}
			if good {
				lo = mid
			} else {
				hi = mid
			}
		}
		best.Set(lo)
		break
	}
	// Whole selling steps only (a lot's fractional tail is kept unless the whole holding goes).
	if best.Cmp(h.total) != 0 {
		n := new(big.Int).Quo(new(big.Rat).Quo(best, h.step).Num(), new(big.Rat).Quo(best, h.step).Denom())
		best = new(big.Rat).Mul(new(big.Rat).SetInt(n), h.step)
	}
	if best.Sign() <= 0 {
		return nil, "", nil
	}
	c := h.candidate(best)
	if c.GainPaise <= 0 {
		return nil, "", nil
	}
	return &c, "", nil
}

func ratText(r *big.Rat) string {
	s := r.FloatString(6)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
