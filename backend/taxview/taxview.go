// Package taxview is the phone's investments and tax screen (T1): the member's own holdings at FIFO
// cost and latest price, this year's capital gains and advance-tax position worked out by the tax
// engine, and the owner's rule approvals. Approving a tax rule is always the owner's explicit act:
// nothing here approves on its own, and the agent has no tool that reaches it.
package taxview

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/tax"
)

type Holding struct {
	InstrumentID int64   `json:"instrument_id"`
	Name         string  `json:"name"`
	ISIN         string  `json:"isin,omitempty"`
	Pool         string  `json:"pool"`
	Units        string  `json:"units"`
	CostPaise    int64   `json:"cost_paise"`
	PricePaise   *int64  `json:"price_paise,omitempty"` // per unit, rounded to the paisa
	PriceOn      *string `json:"price_on,omitempty"`
	ValuePaise   *int64  `json:"value_paise,omitempty"`
	GainPaise    *int64  `json:"gain_paise,omitempty"`
}

type BrokerCash struct {
	Broker       string `json:"broker"`
	Account      string `json:"account"`
	BalancePaise int64  `json:"balance_paise"`
}

// Guessed is an instrument whose tax facts were guessed from its name; tax on it is blocked until
// the owner confirms them.
type Guessed struct {
	ISIN       string `json:"isin"`
	Name       string `json:"name"`
	AssetClass string `json:"asset_class"`
	Listed     bool   `json:"listed"`
	STTPaid    bool   `json:"stt_paid"`
}

type Gains struct {
	FY            string        `json:"fy"`
	Sales         int           `json:"sales"`
	Complete      bool          `json:"complete"`
	Buckets       []tax.Bucket  `json:"buckets"`
	Blocked       []tax.Blocked `json:"blocked"`
	ExemptionUsed int64         `json:"exemption_used_paise"`
	ExemptionMax  int64         `json:"exemption_limit_paise"`
	TotalTaxPaise *int64        `json:"total_tax_paise,omitempty"`
	Warnings      []string      `json:"warnings,omitempty"`
}

type Advance struct {
	// Blocked says why there is no schedule (no approved rule); the rest is empty then.
	Blocked     string           `json:"blocked,omitempty"`
	Instalments []tax.Instalment `json:"instalments,omitempty"`
	Next        *tax.Instalment  `json:"next,omitempty"`
	// TaxSoFarPaise is the capital-gains tax on what was sold up to today; nil when incomplete or none.
	TaxSoFarPaise *int64 `json:"tax_so_far_paise,omitempty"`
}

type RuleState struct {
	Approved int `json:"approved"`
	Drafts   int `json:"drafts"`
	// CanApprove: the caller is a household admin, who approves rules in the app.
	CanApprove bool `json:"can_approve"`
}

type Overview struct {
	FY         string       `json:"fy"`
	CurrentFY  string       `json:"current_fy"` // the year running today
	Holdings   []Holding    `json:"holdings"`
	CostPaise  int64        `json:"cost_paise"`
	ValuePaise int64        `json:"value_paise"` // of the priced holdings
	GainPaise  int64        `json:"gain_paise"`  // of the priced holdings
	Unpriced   int          `json:"unpriced"`
	BrokerCash []BrokerCash `json:"broker_cash"`
	Guessed    []Guessed    `json:"guessed"`
	Gains      Gains        `json:"capital_gains"`
	AdvanceTax Advance      `json:"advance_tax"`
	Rules      RuleState    `json:"rules"`
	PrevFY     string       `json:"previous_fy"`
	// TaxEnabled: tax calculations are on (features.Tax). Off, the tax figures are left out and only
	// the inputs a CA needs (holdings, sales with gains, AIS) are shown.
	TaxEnabled  bool `json:"tax_enabled"`
	PrevFYSales int  `json:"previous_fy_sales"`
}

// Load builds the caller's overview on a day, for a financial year (empty: the day's). Nothing is
// stored: the engine runs on the approved rules only. q must be the system pool (rules and prices).
func Load(ctx context.Context, q db.Q, hh, member int64, admin bool, day time.Time, fy string) (*Overview, error) {
	if fy == "" {
		fy = tax.FYLabel(day)
	}
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return nil, err
	}
	o := &Overview{FY: fy, CurrentFY: tax.FYLabel(day), Holdings: []Holding{}, BrokerCash: []BrokerCash{}, Guessed: []Guessed{}}
	if err := o.loadHoldings(ctx, q, hh, member, day); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT f.broker, a.name, COALESCE((SELECT SUM(p.amount_paise) FROM posting p WHERE p.account_id = a.id), 0)::bigint
		FROM broker_funds f JOIN account_registry r ON r.id = f.registry_id JOIN account a ON a.id = r.account_id
		WHERE f.household_id = $1 AND f.owner_member_id = $2 ORDER BY f.broker`, hh, member)
	if err != nil {
		return nil, err
	}
	if o.BrokerCash, err = pgx.CollectRows(rows, pgx.RowToStructByPos[BrokerCash]); err != nil {
		return nil, err
	}
	if o.BrokerCash == nil {
		o.BrokerCash = []BrokerCash{}
	}
	rows, err = q.Query(ctx, `SELECT DISTINCT i.isin, COALESCE(i.symbol, i.name), i.asset_class, i.listed, i.stt_paid
		FROM lot l JOIN instrument i ON i.id = l.instrument_id
		WHERE l.household_id = $1 AND l.owner_member_id = $2 AND i.facts_source = 'guess' AND i.isin IS NOT NULL
		  AND (l.qty_remaining > 0 OR EXISTS (SELECT 1 FROM disposal d WHERE d.lot_id = l.id AND d.sold_on >= $3))
		ORDER BY 2`, hh, member, from)
	if err != nil {
		return nil, err
	}
	if o.Guessed, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Guessed]); err != nil {
		return nil, err
	}
	if o.Guessed == nil {
		o.Guessed = []Guessed{}
	}

	end := to
	if day.Before(end) {
		end = day
	}
	ds, err := tax.LoadDisposals(ctx, q, hh, member, from, to)
	if err != nil {
		return nil, err
	}
	cg, err := tax.CapitalGains(ctx, tax.DBRules{Q: q}, fy, ds)
	if err != nil {
		return nil, err
	}
	o.Gains = gains(cg, len(ds))

	// Advance tax is about the year running today.
	if fy == tax.FYLabel(day) {
		var sold []tax.Disposal
		for _, d := range ds {
			if !d.SoldOn.After(end) {
				sold = append(sold, d)
			}
		}
		st, err := tax.AdvanceTax(ctx, tax.DBRules{Q: q}, day, sold)
		switch {
		case errors.Is(err, tax.ErrNoRule):
			o.AdvanceTax.Blocked = "The advance-tax schedule isn't approved yet."
		case err != nil:
			return nil, err
		default:
			o.AdvanceTax.Instalments, o.AdvanceTax.Next = st.Instalments, st.Next
			if st.CapitalGains.Complete {
				o.AdvanceTax.TaxSoFarPaise = st.CapitalGains.TotalTaxPaise
			}
		}
	}

	pf, pt, _ := tax.ParseFY(tax.FYLabel(from.AddDate(0, 0, -1)))
	o.PrevFY = tax.FYLabel(pf)
	if err := q.QueryRow(ctx, `SELECT count(*) FROM disposal d JOIN lot l ON l.id = d.lot_id
		WHERE d.household_id = $1 AND l.owner_member_id = $2 AND d.sold_on BETWEEN $3 AND $4`, hh, member, pf, pt).Scan(&o.PrevFYSales); err != nil {
		return nil, err
	}
	o.Rules.CanApprove = admin
	err = q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'approved'), count(*) FILTER (WHERE status = 'draft')
		FROM rule_version`).Scan(&o.Rules.Approved, &o.Rules.Drafts)
	return o, err
}

func gains(cg *tax.CGResult, n int) Gains {
	g := Gains{FY: cg.FY, Sales: n, Complete: cg.Complete, Buckets: cg.Buckets, Blocked: cg.Blocked,
		ExemptionUsed: cg.ExemptionUsedPaise, ExemptionMax: cg.ExemptionLimitPaise, TotalTaxPaise: cg.TotalTaxPaise, Warnings: cg.Warnings}
	if g.Buckets == nil {
		g.Buckets = []tax.Bucket{}
	}
	if g.Blocked == nil {
		g.Blocked = []tax.Blocked{}
	}
	return g
}

func (o *Overview) loadHoldings(ctx context.Context, q db.Q, hh, member int64, day time.Time) error {
	rows, err := q.Query(ctx, `SELECT h.instrument_id, COALESCE(h.symbol, h.name), COALESCE(h.isin, ''), p.label, h.qty::text, h.cost_paise
		FROM v_holdings h JOIN holding_pool p ON p.id = h.pool_id
		WHERE h.household_id = $1 AND h.owner_member_id = $2 ORDER BY h.cost_paise DESC`, hh, member)
	if err != nil {
		return err
	}
	hs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Holding, error) {
		var h Holding
		err := r.Scan(&h.InstrumentID, &h.Name, &h.ISIN, &h.Pool, &h.Units, &h.CostPaise)
		return h, err
	})
	if err != nil {
		return err
	}
	ids := make([]int64, len(hs))
	for i, h := range hs {
		ids[i] = h.InstrumentID
	}
	prices, err := tax.LoadPrices(ctx, q, ids, day)
	if err != nil {
		return err
	}
	for _, h := range hs {
		qty, err := invest.Qty(h.Units)
		if err != nil {
			return err
		}
		h.Units = invest.QtyText(qty)
		o.CostPaise += h.CostPaise
		p, ok := prices[h.InstrumentID]
		pp, okp := new(big.Rat).SetString(p.PaisePerUnit)
		if !ok || !okp {
			o.Unpriced++
			o.Holdings = append(o.Holdings, h)
			continue
		}
		per, v := round(pp), round(new(big.Rat).Mul(qty, pp))
		gain := v - h.CostPaise
		on := p.AsOf.Format("2006-01-02")
		h.PricePaise, h.PriceOn, h.ValuePaise, h.GainPaise = &per, &on, &v, &gain
		o.ValuePaise += v
		o.GainPaise += gain
		o.Holdings = append(o.Holdings, h)
	}
	return nil
}

// round is half away from zero to the paisa.
func round(r *big.Rat) int64 {
	n := new(big.Int).Set(r.Num())
	d := r.Denom()
	neg := n.Sign() < 0
	n.Abs(n)
	n.Mul(n, big.NewInt(2)).Add(n, d)
	n.Quo(n, new(big.Int).Mul(d, big.NewInt(2)))
	if neg {
		n.Neg(n)
	}
	return n.Int64()
}

// ErrForbidden: only a household admin approves or rejects tax rules.
var ErrForbidden = errors.New("only the household admin can approve tax rules")

// ConfirmFacts records that the caller checked an instrument's guessed tax facts and they are right.
// Only a member who holds or sold it, or an admin, may confirm. q must be the system pool.
func ConfirmFacts(ctx context.Context, q db.Q, hh, member int64, admin bool, isin string) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lot l JOIN instrument i ON i.id = l.instrument_id
		WHERE l.household_id = $1 AND i.isin = $2 AND ($3 OR l.owner_member_id = $4))`, hh, isin, admin, member).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no holding of %s", invest.ErrNotVisible, isin)
	}
	return invest.ConfirmFacts(ctx, q, isin, invest.FactsUpdate{})
}

// HideTax drops the tax figures (rates, tax per bucket, advance tax, rule approvals) and keeps the
// sales and their gains, which a CA still needs.
func (o *Overview) HideTax() {
	o.Gains.TotalTaxPaise = nil
	for i := range o.Gains.Buckets {
		o.Gains.Buckets[i].TaxPaise = nil
		o.Gains.Buckets[i].Rate = ""
	}
	o.AdvanceTax = Advance{}
	o.Rules = RuleState{}
}
