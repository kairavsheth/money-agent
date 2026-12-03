package tax

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/money"
)

// EngineVersion is stored on every tax_run. Bump it when a computation changes, so a re-run with
// the same inputs and rules that gives a different answer can be told apart.
const EngineVersion = "cg-1"

// Facts are what the rules know about an instrument (schema.sql, table instrument). The rules,
// not this code, turn them into a tax category.
type Facts struct {
	AssetClass  string   `json:"asset_class"`
	Listed      bool     `json:"listed"`
	STTPaid     bool     `json:"stt_paid"`
	EquityPct   *float64 `json:"equity_pct,omitempty"` // a percentage, not money
	DebtPct     *float64 `json:"debt_pct,omitempty"`
	Underlying  string   `json:"underlying,omitempty"`
	FMV2018     *int64   `json:"fmv_31jan2018_paise_per_unit,omitempty"`
	FactsSource string   `json:"facts_source"` // guess, statement, owner
}

// Disposal is one sale of one lot (or part of one), at its FIFO cost.
type Disposal struct {
	ID            int64     `json:"id"`
	Instrument    string    `json:"instrument"` // label for messages: symbol or name
	ISIN          string    `json:"isin,omitempty"`
	Facts         Facts     `json:"facts"`
	AcquiredOn    time.Time `json:"acquired_on"`
	SoldOn        time.Time `json:"sold_on"`
	Qty           string    `json:"qty"` // decimal text, exactly as stored
	ProceedsPaise int64     `json:"proceeds_paise"`
	TransferPaise int64     `json:"transfer_expenses_paise"`
	CostPaise     int64     `json:"cost_paise"`
	Speculative   bool      `json:"speculative,omitempty"`
}

// Step is one line of a trace: which rule a figure used and how it was worked out.
type Step struct {
	Figure        string `json:"figure"`
	RuleKey       string `json:"rule_key,omitempty"`
	RuleVersionID int64  `json:"rule_version_id,omitempty"`
	SourceRef     string `json:"source_ref,omitempty"`
	Working       string `json:"working"`
}

type DisposalResult struct {
	DisposalID    int64  `json:"disposal_id"`
	Instrument    string `json:"instrument"`
	Category      string `json:"category"`
	Term          string `json:"term"` // short, long
	DeemedShort   bool   `json:"deemed_short,omitempty"`
	HoldingMonths int    `json:"holding_months_rule"`
	CostUsedPaise int64  `json:"cost_used_paise"`
	GainPaise     int64  `json:"gain_paise"`
	Bucket        string `json:"bucket"`
	Trace         []Step `json:"trace"`
}

// Bucket gathers gains taxed the same way: one term, one mode and rate, one exemption treatment.
type Bucket struct {
	Key            string `json:"key"`
	Term           string `json:"term"`
	Mode           string `json:"mode"` // flat, slab
	Rate           string `json:"rate,omitempty"`
	Exemption      bool   `json:"exemption"`
	GainsPaise     int64  `json:"gains_paise"`
	LossesPaise    int64  `json:"losses_paise"` // as a positive number
	NetPaise       int64  `json:"net_paise"`
	SetOffPaise    int64  `json:"set_off_paise"` // losses from other buckets applied here
	ExemptionPaise int64  `json:"exemption_paise"`
	TaxablePaise   int64  `json:"taxable_paise"`
	TaxPaise       *int64 `json:"tax_paise,omitempty"` // nil for slab income and incomplete runs
	ruleID         int64
	ruleRef        string
}

type Blocked struct {
	DisposalID int64  `json:"disposal_id"`
	Instrument string `json:"instrument"`
	Reason     string `json:"reason"`
}

type Excluded struct {
	DisposalID int64  `json:"disposal_id"`
	Instrument string `json:"instrument"`
	GainPaise  int64  `json:"gain_paise"`
	Reason     string `json:"reason"`
}

// CGResult is one owner's capital gains for one financial year.
type CGResult struct {
	FY                    string           `json:"fy"`
	Complete              bool             `json:"complete"`
	Disposals             []DisposalResult `json:"disposals"`
	Buckets               []Bucket         `json:"buckets"`
	Blocked               []Blocked        `json:"blocked,omitempty"`
	Excluded              []Excluded       `json:"excluded,omitempty"`
	ExemptionLimitPaise   int64            `json:"exemption_limit_paise"`
	ExemptionUsedPaise    int64            `json:"exemption_used_paise"`
	ShortLossCarriedPaise int64            `json:"short_loss_carried_paise"`
	LongLossCarriedPaise  int64            `json:"long_loss_carried_paise"`
	SlabIncomePaise       int64            `json:"slab_income_paise"`
	TaxPaise              *int64           `json:"tax_before_cess_paise,omitempty"`
	CessPaise             *int64           `json:"cess_paise,omitempty"`
	TotalTaxPaise         *int64           `json:"total_tax_paise,omitempty"`
	Warnings              []string         `json:"warnings,omitempty"`
	Trace                 []Step           `json:"trace"`
	RuleVersionIDs        []int64          `json:"rule_version_ids"`
}

// Lookup kinds, from rule_def.lookup.
const (
	LookupTransactionDate = "transaction_date"
	LookupTaxYear         = "tax_year"
)

// Lookuper is implemented by rule sets that know each rule_def's lookup kind.
type Lookuper interface {
	Lookup(ctx context.Context, key string) (string, error)
}

// ruleAt reads a rule on the date its rule_def asks for: the transaction date, or the first day
// of that date's financial year.
func ruleAt(ctx context.Context, rules Rules, key string, txnDate time.Time) (Rule, error) {
	kind := LookupTransactionDate
	if l, ok := rules.(Lookuper); ok {
		k, err := l.Lookup(ctx, key)
		if err != nil {
			return Rule{}, err
		}
		kind = k
	} else if r, ok := rules.(*recorder); ok {
		if l, ok := r.Rules.(Lookuper); ok {
			k, err := l.Lookup(ctx, key)
			if err != nil {
				return Rule{}, err
			}
			kind = k
		}
	}
	on := txnDate
	if kind == LookupTaxYear {
		on = FYStart(txnDate)
	}
	return rules.At(ctx, key, on)
}

// CapitalGains computes one financial year of capital gains for one owner. Disposals outside the
// year are ignored. A disposal that cannot be classified (facts only guessed, a rule missing) is
// listed under Blocked and the run is incomplete: gains are still bucketed, but no tax figure is
// produced, because a partial tax figure would read as the answer.
func CapitalGains(ctx context.Context, rules Rules, fy string, disposals []Disposal) (*CGResult, error) {
	from, to, err := ParseFY(fy)
	if err != nil {
		return nil, err
	}
	rec := &recorder{Rules: rules}
	res := &CGResult{FY: fy, Complete: true}
	buckets := map[string]*Bucket{}
	for _, d := range disposals {
		if d.SoldOn.Before(from) || d.SoldOn.After(to) {
			continue
		}
		if d.Speculative {
			res.Excluded = append(res.Excluded, Excluded{DisposalID: d.ID, Instrument: d.Instrument,
				GainPaise: d.ProceedsPaise - d.TransferPaise - d.CostPaise,
				Reason:    "bought and sold the same day in the same account: speculative business income, not capital gains"})
			continue
		}
		dr, b, err := classifyDisposal(ctx, rec, d)
		if err != nil {
			if errors.Is(err, errBlocked) || errors.Is(err, ErrNoRule) {
				res.Complete = false
				res.Blocked = append(res.Blocked, Blocked{DisposalID: d.ID, Instrument: d.Instrument, Reason: err.Error()})
				continue
			}
			return nil, err
		}
		res.Disposals = append(res.Disposals, *dr)
		have, ok := buckets[b.Key]
		if !ok {
			have = b
			buckets[b.Key] = b
		}
		if dr.GainPaise >= 0 {
			have.GainsPaise += dr.GainPaise
		} else {
			have.LossesPaise -= dr.GainPaise
		}
		have.NetPaise += dr.GainPaise
	}
	for _, b := range buckets {
		res.Buckets = append(res.Buckets, *b)
	}
	// Highest tax first: slab income (taxed at the owner's marginal rate, assumed the highest),
	// then flat rates in descending order. Losses and the exemption go where they save the most.
	sort.Slice(res.Buckets, func(i, j int) bool { return bucketBefore(res.Buckets[i], res.Buckets[j]) })

	if err := setOff(res); err != nil {
		return nil, err
	}
	if err := applyExemption(ctx, rec, res, from); err != nil {
		if !errors.Is(err, ErrNoRule) {
			return nil, err
		}
		res.Complete = false
		res.Warnings = append(res.Warnings, err.Error())
	}
	for i := range res.Buckets {
		b := &res.Buckets[i]
		b.TaxablePaise = max(b.NetPaise-b.SetOffPaise-b.ExemptionPaise, 0)
		if b.Mode == "slab" {
			res.SlabIncomePaise += b.TaxablePaise
		}
	}
	if res.SlabIncomePaise > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%s of gains is taxed at the owner's slab rate and is not included in the tax figure; it adds to total income",
			money.Format(res.SlabIncomePaise)))
	}
	if res.Complete {
		if err := computeTax(ctx, rec, res, from); err != nil {
			if !errors.Is(err, ErrNoRule) {
				return nil, err
			}
			res.Complete = false
			res.Warnings = append(res.Warnings, err.Error())
		}
	} else {
		res.Warnings = append(res.Warnings, "incomplete: some disposals could not be classified, so no tax figure is given")
	}
	res.Warnings = append(res.Warnings, "surcharge is not computed (it depends on total income); carried-forward losses from earlier years are not applied")
	res.RuleVersionIDs = rec.ids()
	return res, nil
}

var errBlocked = errors.New("blocked")

func blocked(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errBlocked, fmt.Sprintf(format, a...))
}

func bucketBefore(a, b Bucket) bool {
	if (a.Mode == "slab") != (b.Mode == "slab") {
		return a.Mode == "slab"
	}
	if c := cmpRate(a.Rate, b.Rate); c != 0 {
		return c > 0
	}
	return a.Key < b.Key
}

func cmpRate(a, b string) int {
	x, y := new(big.Rat), new(big.Rat)
	if _, ok := x.SetString(a); !ok {
		x.SetInt64(0)
	}
	if _, ok := y.SetString(b); !ok {
		y.SetInt64(0)
	}
	return x.Cmp(y)
}

type termRule struct {
	Mode       string      `json:"mode"`
	Rate       json.Number `json:"rate"`
	Indexation bool        `json:"indexation"`
	Exemption  bool        `json:"exemption"`
}

type regime struct {
	STCG *termRule `json:"stcg"`
	LTCG *termRule `json:"ltcg"`
}

func decode(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(v)
}

func classifyDisposal(ctx context.Context, rules Rules, d Disposal) (*DisposalResult, *Bucket, error) {
	out := &DisposalResult{DisposalID: d.ID, Instrument: d.Instrument}
	if d.Facts.FactsSource == "guess" {
		return nil, nil, blocked("%s: the instrument's facts (fund type, equity share) are only guessed; confirm them first", d.Instrument)
	}
	vars := map[string]any{
		"asset_class": d.Facts.AssetClass,
		"listed":      d.Facts.Listed,
		"stt_paid":    d.Facts.STTPaid,
		"underlying":  d.Facts.Underlying,
		"acquired_on": d.AcquiredOn.Format("2006-01-02"),
		"sold_on":     d.SoldOn.Format("2006-01-02"),
		"equity_pct":  nil,
		"debt_pct":    nil,
	}
	if d.Facts.EquityPct != nil {
		vars["equity_pct"] = *d.Facts.EquityPct
	}
	if d.Facts.DebtPct != nil {
		vars["debt_pct"] = *d.Facts.DebtPct
	}

	// Category.
	cr, err := ruleAt(ctx, rules, "cg.classify", d.SoldOn)
	if err != nil {
		return nil, nil, err
	}
	cat, err := predicate(cr, vars)
	if err != nil {
		return nil, nil, err
	}
	category, ok := cat.(string)
	if !ok || category == "" {
		return nil, nil, blocked("%s: cg.classify (version %d) gives no category for these facts", d.Instrument, cr.ID)
	}
	out.Category = category
	out.Trace = append(out.Trace, step("category", cr, fmt.Sprintf("cg.classify(%s) = %s", factsText(vars), category)))

	// Deemed short-term (the specified-mutual-fund rule).
	dr, err := ruleAt(ctx, rules, "cg.deemed_short_term", d.SoldOn)
	if err != nil {
		return nil, nil, err
	}
	deemed, err := predicate(dr, vars)
	if err != nil {
		return nil, nil, err
	}
	out.DeemedShort = truthy(deemed)
	out.Trace = append(out.Trace, step("deemed short-term", dr, fmt.Sprintf("cg.deemed_short_term = %v", out.DeemedShort)))

	// Holding period: long-term when held for more than N months, counted in calendar months.
	hr, err := ruleAt(ctx, rules, "cg.holding."+category, d.SoldOn)
	if err != nil {
		return nil, nil, err
	}
	var hold struct {
		Listed   *int `json:"listed"`
		Unlisted *int `json:"unlisted"`
	}
	if err := decode(hr.Value, &hold); err != nil {
		return nil, nil, fmt.Errorf("cg.holding.%s version %d: %w", category, hr.ID, err)
	}
	months := hold.Unlisted
	listing := "unlisted"
	if d.Facts.Listed {
		months, listing = hold.Listed, "listed"
	}
	if months == nil {
		return nil, nil, blocked("%s: cg.holding.%s has no %s period", d.Instrument, category, listing)
	}
	out.HoldingMonths = *months
	threshold := AddMonths(d.AcquiredOn, *months)
	long := !out.DeemedShort && d.SoldOn.After(threshold)
	out.Term = "short"
	if long {
		out.Term = "long"
	}
	out.Trace = append(out.Trace, step("term", hr, fmt.Sprintf("%s %s: bought %s, %d months ends %s, sold %s: %s-term",
		listing, category, d.AcquiredOn.Format("2006-01-02"), *months, threshold.Format("2006-01-02"),
		d.SoldOn.Format("2006-01-02"), out.Term)))

	// Rate and exemption treatment.
	rr, err := ruleAt(ctx, rules, "cg.rate."+category, d.SoldOn)
	if err != nil {
		return nil, nil, err
	}
	var rate struct {
		Listed   *regime `json:"listed"`
		Unlisted *regime `json:"unlisted"`
	}
	if err := decode(rr.Value, &rate); err != nil {
		return nil, nil, fmt.Errorf("cg.rate.%s version %d: %w", category, rr.ID, err)
	}
	reg := rate.Unlisted
	if d.Facts.Listed {
		reg = rate.Listed
	}
	if reg == nil {
		return nil, nil, blocked("%s: cg.rate.%s has no %s treatment", d.Instrument, category, listing)
	}
	term := reg.STCG
	if long {
		term = reg.LTCG
	}
	if term == nil || (term.Mode != "flat" && term.Mode != "slab") {
		return nil, nil, blocked("%s: cg.rate.%s has no %s-term treatment", d.Instrument, category, out.Term)
	}
	if term.Indexation {
		return nil, nil, blocked("%s: indexation is not supported yet (cg.rate.%s version %d)", d.Instrument, category, rr.ID)
	}

	// Cost: grandfathered for long-term gains on exempt-eligible (section 112A) holdings bought
	// before the cutoff: the higher of cost and the lower of the cutoff-date FMV and the sale value.
	cost := d.CostPaise
	if long && term.Exemption {
		gr, err := ruleAt(ctx, rules, "cg.grandfathering_cutoff", d.SoldOn)
		if err != nil {
			return nil, nil, err
		}
		var g struct {
			Date string `json:"date"`
		}
		if err := decode(gr.Value, &g); err != nil {
			return nil, nil, err
		}
		cutoff, err := time.Parse("2006-01-02", g.Date)
		if err != nil {
			return nil, nil, fmt.Errorf("cg.grandfathering_cutoff version %d: %w", gr.ID, err)
		}
		if d.AcquiredOn.After(cutoff) {
			out.Trace = append(out.Trace, step("cost of acquisition", gr, fmt.Sprintf("bought after %s: cost as paid", g.Date)))
		} else {
			if d.Facts.FMV2018 == nil {
				return nil, nil, blocked("%s: bought on or before %s, so its fair market value on that date is needed", d.Instrument, g.Date)
			}
			fmv, err := mulQty(*d.Facts.FMV2018, d.Qty)
			if err != nil {
				return nil, nil, err
			}
			floor := min(fmv, d.ProceedsPaise)
			if floor > cost {
				cost = floor
			}
			out.Trace = append(out.Trace, step("cost of acquisition", gr, fmt.Sprintf(
				"bought on or before %s: max(cost %s, min(FMV %s x %s = %s, sale value %s)) = %s",
				g.Date, money.Format(d.CostPaise), money.Format(*d.Facts.FMV2018), d.Qty, money.Format(fmv),
				money.Format(d.ProceedsPaise), money.Format(cost))))
		}
	}
	out.CostUsedPaise = cost
	out.GainPaise = d.ProceedsPaise - d.TransferPaise - cost
	out.Trace = append(out.Trace, Step{Figure: "gain", Working: fmt.Sprintf("sale %s - transfer expenses %s - cost %s = %s",
		money.Format(d.ProceedsPaise), money.Format(d.TransferPaise), money.Format(cost), money.Format(out.GainPaise))})

	b := &Bucket{Term: out.Term, Mode: term.Mode, Exemption: term.Exemption, ruleID: rr.ID, ruleRef: rr.SourceRef}
	if term.Mode == "flat" {
		b.Rate = term.Rate.String()
		if _, ok := new(big.Rat).SetString(b.Rate); !ok {
			return nil, nil, fmt.Errorf("cg.rate.%s version %d: rate %q is not a number", category, rr.ID, b.Rate)
		}
	}
	b.Key = fmt.Sprintf("%s|%s|%s|exempt=%v", b.Term, b.Mode, b.Rate, b.Exemption)
	out.Bucket = b.Key
	out.Trace = append(out.Trace, step("rate", rr, fmt.Sprintf("%s-term %s: %s", out.Term, listing, describeTerm(term))))
	return out, b, nil
}

func describeTerm(t *termRule) string {
	if t.Mode == "slab" {
		return "taxed at slab rates"
	}
	s := "flat " + pct(t.Rate.String())
	if t.Exemption {
		s += ", annual exemption applies"
	}
	return s
}

func pct(rate string) string {
	r, ok := new(big.Rat).SetString(rate)
	if !ok {
		return rate
	}
	r.Mul(r, big.NewRat(100, 1))
	return strings.TrimRight(strings.TrimRight(r.FloatString(4), "0"), ".") + "%"
}

func predicate(r Rule, vars map[string]any) (any, error) {
	var v struct {
		JSONLogic any `json:"jsonlogic"`
	}
	if err := json.Unmarshal(r.Value, &v); err != nil {
		return nil, fmt.Errorf("%s version %d: %w", r.Key, r.ID, err)
	}
	if v.JSONLogic == nil {
		return nil, fmt.Errorf("%s version %d has no jsonlogic", r.Key, r.ID)
	}
	out, err := evalLogic(v.JSONLogic, vars)
	if err != nil {
		return nil, fmt.Errorf("%s version %d: %w", r.Key, r.ID, err)
	}
	return out, nil
}

func factsText(vars map[string]any) string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if vars[k] == nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%v", k, vars[k]))
	}
	return strings.Join(parts, ", ")
}

func step(figure string, r Rule, working string) Step {
	return Step{Figure: figure, RuleKey: r.Key, RuleVersionID: r.ID, SourceRef: r.SourceRef, Working: working}
}

// setOff applies each term's net losses to other buckets: short-term losses against short-term
// gains first and then long-term gains, long-term losses only against long-term gains. Within a
// term, losses go to the most heavily taxed gains first (the order of res.Buckets). What is left
// is carried forward.
func setOff(res *CGResult) error {
	var stLoss, ltLoss int64
	for _, b := range res.Buckets {
		if b.NetPaise < 0 {
			if b.Term == "short" {
				stLoss -= b.NetPaise
			} else {
				ltLoss -= b.NetPaise
			}
		}
	}
	apply := func(loss *int64, term string, label string) {
		for i := range res.Buckets {
			b := &res.Buckets[i]
			if *loss == 0 || b.Term != term || b.NetPaise <= 0 {
				continue
			}
			room := b.NetPaise - b.SetOffPaise
			use := min(room, *loss)
			if use <= 0 {
				continue
			}
			b.SetOffPaise += use
			*loss -= use
			res.Trace = append(res.Trace, Step{Figure: "set-off", Working: fmt.Sprintf("%s %s set off against %s",
				label, money.Format(use), b.Key)})
		}
	}
	apply(&stLoss, "short", "short-term loss")
	apply(&stLoss, "long", "short-term loss")
	apply(&ltLoss, "long", "long-term loss")
	res.ShortLossCarriedPaise, res.LongLossCarriedPaise = stLoss, ltLoss
	return nil
}

// applyExemption spends the year's exemption on the buckets whose rate rule allows it, most
// heavily taxed first. The exemption is per tax year (rule_def lookup tax_year).
func applyExemption(ctx context.Context, rules Rules, res *CGResult, fyStart time.Time) error {
	needs := false
	for _, b := range res.Buckets {
		if b.Exemption && b.NetPaise-b.SetOffPaise > 0 {
			needs = true
		}
	}
	if !needs {
		return nil
	}
	er, err := ruleAt(ctx, rules, "cg.ltcg_exemption", fyStart)
	if err != nil {
		return err
	}
	var ex struct {
		AmountPaise int64 `json:"amount_paise"`
	}
	if err := decode(er.Value, &ex); err != nil {
		return fmt.Errorf("cg.ltcg_exemption version %d: %w", er.ID, err)
	}
	res.ExemptionLimitPaise = ex.AmountPaise
	left := ex.AmountPaise
	for i := range res.Buckets {
		b := &res.Buckets[i]
		if !b.Exemption || left == 0 {
			continue
		}
		use := min(max(b.NetPaise-b.SetOffPaise, 0), left)
		if use == 0 {
			continue
		}
		b.ExemptionPaise = use
		left -= use
		res.Trace = append(res.Trace, step("exemption", er, fmt.Sprintf("%s of the %s exemption for FY %s applied to %s",
			money.Format(use), money.Format(ex.AmountPaise), res.FY, b.Key)))
	}
	res.ExemptionUsedPaise = ex.AmountPaise - left
	return nil
}

func computeTax(ctx context.Context, rules Rules, res *CGResult, fyStart time.Time) error {
	var total int64
	for i := range res.Buckets {
		b := &res.Buckets[i]
		if b.Mode != "flat" {
			continue
		}
		rate, _ := new(big.Rat).SetString(b.Rate)
		t := roundRat(new(big.Rat).Mul(new(big.Rat).SetInt64(b.TaxablePaise), rate))
		b.TaxPaise = &t
		total += t
		res.Trace = append(res.Trace, Step{Figure: "tax " + b.Key, RuleKey: "cg.rate", RuleVersionID: b.ruleID, SourceRef: b.ruleRef,
			Working: fmt.Sprintf("%s x %s = %s", money.Format(b.TaxablePaise), pct(b.Rate), money.Format(t))})
	}
	res.TaxPaise = &total
	if total == 0 {
		zero := int64(0)
		res.CessPaise, res.TotalTaxPaise = &zero, &total
		return nil
	}
	cr, err := ruleAt(ctx, rules, "tax.cess", fyStart)
	if err != nil {
		res.TaxPaise = nil
		return err
	}
	var cess struct {
		Rate json.Number `json:"rate"`
	}
	if err := decode(cr.Value, &cess); err != nil {
		return fmt.Errorf("tax.cess version %d: %w", cr.ID, err)
	}
	rate, ok := new(big.Rat).SetString(cess.Rate.String())
	if !ok {
		return fmt.Errorf("tax.cess version %d: rate %q is not a number", cr.ID, cess.Rate)
	}
	c := roundRat(new(big.Rat).Mul(new(big.Rat).SetInt64(total), rate))
	sum := total + c
	res.CessPaise, res.TotalTaxPaise = &c, &sum
	res.Trace = append(res.Trace, step("cess", cr, fmt.Sprintf("%s x %s = %s", money.Format(total), pct(cess.Rate.String()), money.Format(c))))
	return nil
}

// roundRat rounds to the nearest paisa, halves away from zero.
func roundRat(r *big.Rat) int64 {
	num, den := new(big.Int).Set(r.Num()), r.Denom()
	neg := num.Sign() < 0
	num.Abs(num)
	q, m := new(big.Int).QuoRem(num, den, new(big.Int))
	if new(big.Int).Mul(m, big.NewInt(2)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	return q.Int64()
}

// mulQty multiplies a per-unit paise figure by a decimal quantity, rounded to the paisa.
func mulQty(perUnit int64, qty string) (int64, error) {
	q, ok := new(big.Rat).SetString(qty)
	if !ok {
		return 0, fmt.Errorf("quantity %q is not a number", qty)
	}
	return roundRat(q.Mul(q, new(big.Rat).SetInt64(perUnit))), nil
}

// AddMonths adds calendar months, clamping to the month's last day (31 Jan + 1 month = 28 or
// 29 Feb), the way "held for more than N months" is counted.
func AddMonths(d time.Time, n int) time.Time {
	y, m := d.Year(), int(d.Month())-1+n
	y += m / 12
	m %= 12
	if m < 0 {
		m += 12
		y--
	}
	last := time.Date(y, time.Month(m+2), 0, 0, 0, 0, 0, time.UTC).Day()
	return time.Date(y, time.Month(m+1), min(d.Day(), last), 0, 0, 0, 0, time.UTC)
}
