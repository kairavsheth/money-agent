package taxplan

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/invest/pnlreport"
	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/tax"
)

// The broker check compares a broker's realised P&L report with the sales this system worked out
// from contract notes, sale by sale. Every difference must either vanish or be explained by a
// known difference in method (a broker that leaves charges out of cost, shows the sale value after
// charges, applies the 31 Jan 2018 value, or rounds to the rupee). What can't be explained becomes
// an inbox item: usually a missing or extra contract note.

// FieldCheck compares one amount.
type FieldCheck struct {
	BrokerPaise *int64 `json:"broker_paise,omitempty"`
	OursPaise   int64  `json:"ours_paise"`
	DiffPaise   int64  `json:"diff_paise"` // broker minus ours
	// Explanation is empty when the two agree to the paisa, and says why they differ otherwise.
	Explanation string `json:"explanation,omitempty"`
	Explained   bool   `json:"explained"`
}

// ReconGroup is one instrument's sales on one day (or over the year, when the report has no
// sale dates).
type ReconGroup struct {
	Key         string      `json:"key"`
	Instrument  string      `json:"instrument"`
	ISIN        string      `json:"isin,omitempty"`
	SoldOn      *time.Time  `json:"sold_on,omitempty"`
	Status      string      `json:"status"` // match, explained, unexplained
	BrokerQty   string      `json:"broker_qty"`
	OurQty      string      `json:"our_qty"`
	SaleValue   *FieldCheck `json:"sale_value,omitempty"`
	Cost        *FieldCheck `json:"cost,omitempty"`
	Profit      *FieldCheck `json:"profit,omitempty"`
	Problem     string      `json:"problem,omitempty"`
	BrokerRows  []string    `json:"broker_rows,omitempty"` // sheet:line
	DisposalIDs []int64     `json:"disposal_ids,omitempty"`
}

// BrokerRecon is the result of one check.
type BrokerRecon struct {
	FY          string       `json:"fy"`
	Owner       string       `json:"owner"`
	RegistryID  int64        `json:"registry_id,omitempty"`
	Groups      []ReconGroup `json:"groups"`
	Matched     int          `json:"matched"`
	Explained   int          `json:"explained"`
	Unexplained int          `json:"unexplained"`
	ItemsOpened int          `json:"items_opened"`
	Resolved    int          `json:"items_resolved"`
	Warnings    []string     `json:"warnings,omitempty"`
}

// sale is one of our disposals with the charge shares the explanations need.
type sale struct {
	ID         int64
	Instrument int64
	Symbol     string
	Name       string
	ISIN       string
	SoldOn     time.Time
	Qty        *big.Rat
	Proceeds   int64 // P: gross sale value
	Transfer   int64 // S: deductible selling charges
	Cost       int64 // C: FIFO cost, buying charges included
	BuyCharges int64 // B: deductible buying charges inside C
	SellSTT    int64 // non-deductible selling charges
	BuySTT     int64 // non-deductible buying charges
	CostUsed   *int64
}

func loadSales(ctx context.Context, q db.Q, hh, owner, registry int64, from, to time.Time) ([]sale, error) {
	rows, err := q.Query(ctx, `SELECT d.id, i.id, COALESCE(i.symbol, ''), i.name, COALESCE(i.isin, ''), d.sold_on, d.qty::text,
			d.proceeds_paise, d.transfer_expenses_paise, COALESCE(d.cost_paise, 0),
			COALESCE(round(bt.deductible_paise * d.qty / l.qty_original), 0)::bigint,
			COALESCE(round(st.other_paise * d.qty / st.qty), 0)::bigint,
			COALESCE(round(bt.other_paise * d.qty / l.qty_original), 0)::bigint
		FROM disposal d JOIN lot l ON l.id = d.lot_id JOIN instrument i ON i.id = l.instrument_id
		LEFT JOIN holding_pool p ON p.id = l.pool_id
		LEFT JOIN trade bt ON bt.id = l.trade_id LEFT JOIN trade st ON st.id = d.trade_id
		WHERE d.household_id = $1 AND l.owner_member_id = $2 AND d.sold_on BETWEEN $3 AND $4
		  AND ($5::bigint = 0 OR p.registry_id = $5)
		ORDER BY d.sold_on, d.id`, hh, owner, from, to, registry)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sale
	for rows.Next() {
		var s sale
		var qty string
		if err := rows.Scan(&s.ID, &s.Instrument, &s.Symbol, &s.Name, &s.ISIN, &s.SoldOn, &qty, &s.Proceeds, &s.Transfer,
			&s.Cost, &s.BuyCharges, &s.SellSTT, &s.BuySTT); err != nil {
			return nil, err
		}
		var ok bool
		if s.Qty, ok = new(big.Rat).SetString(qty); !ok {
			return nil, fmt.Errorf("disposal %d: quantity %q", s.ID, qty)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// nameKey makes a security name comparable: "Reliance Industries Ltd." and "RELIANCE INDUSTRIES
// LIMITED" agree.
func nameKey(s string) string {
	f := strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 32
		}
		return ' '
	}, s))
	for len(f) > 0 {
		switch f[len(f)-1] {
		case "ltd", "limited", "eq", "be", "nse", "bse":
			f = f[:len(f)-1]
			continue
		}
		break
	}
	return strings.Join(f, " ")
}

type agg struct {
	g          ReconGroup
	brokerQty  *big.Rat
	ourQty     *big.Rat
	bSell      int64
	bBuy       int64
	bPnL       int64
	hasBuy     bool
	hasPnL     bool
	whole      bool
	brokerRows int
	ours       sale // amounts summed; CostUsed nil unless every sale has it
	ourRows    int
	costUsedOK bool
}

// ReconcileBroker compares a broker's realised P&L report with an owner's sales in a financial
// year, limited to one demat account when registry is not 0. It opens an inbox item for every
// difference it can't explain and resolves earlier ones that now agree. q must be the system pool.
func ReconcileBroker(ctx context.Context, q db.Q, hh, owner, registry int64, fy string, rep *pnlreport.Report) (*BrokerRecon, error) {
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return nil, err
	}
	var name string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, owner, hh).Scan(&name); err != nil {
		return nil, fmt.Errorf("member %d: %w", owner, err)
	}
	sales, err := loadSales(ctx, q, hh, owner, registry, from, to)
	if err != nil {
		return nil, err
	}
	out := &BrokerRecon{FY: fy, Owner: name, RegistryID: registry, Warnings: append([]string(nil), rep.Warnings...)}

	// The cost the tax engine uses (after grandfathering), when the rules are approved.
	if ds, err := tax.LoadDisposals(ctx, q, hh, owner, from, to); err != nil {
		return nil, err
	} else if cg, err := tax.CapitalGains(ctx, tax.DBRules{Q: q}, fy, ds); err == nil {
		used := map[int64]int64{}
		for _, r := range cg.Disposals {
			used[r.DisposalID] = r.CostUsedPaise
		}
		for i := range sales {
			if v, ok := used[sales[i].ID]; ok {
				sales[i].CostUsed = &v
			}
		}
		if !cg.Complete {
			out.Warnings = append(out.Warnings, fmt.Sprintf(
				"the tax engine couldn't work out %d sale(s), so the 31 Jan 2018 value isn't tried as an explanation for them", len(cg.Blocked)))
		}
	} else if errors.Is(err, tax.ErrNoRule) {
		out.Warnings = append(out.Warnings, "tax rules not approved: the 31 Jan 2018 value isn't tried as an explanation")
	} else {
		return nil, err
	}

	// Which of our instruments a report row is, by ISIN, then symbol, then name.
	byISIN, bySymbol, byName := map[string]int64{}, map[string]int64{}, map[string]int64{}
	label := map[string]sale{}
	for _, s := range sales {
		label[fmt.Sprintf("i%d", s.Instrument)] = s
		if s.ISIN != "" {
			byISIN[s.ISIN] = s.Instrument
		}
		if s.Symbol != "" {
			bySymbol[strings.ToUpper(s.Symbol)] = s.Instrument
		}
		byName[nameKey(s.Name)] = s.Instrument
	}
	dated := true
	for _, r := range rep.Rows {
		if r.SellDate == nil {
			dated = false
		}
	}
	groups := map[string]*agg{}
	get := func(key, instrument, isin string, day time.Time) *agg {
		if a := groups[key]; a != nil {
			return a
		}
		a := &agg{brokerQty: new(big.Rat), ourQty: new(big.Rat), whole: true, hasBuy: true, hasPnL: true, costUsedOK: true}
		a.g = ReconGroup{Key: key, Instrument: instrument, ISIN: isin}
		if dated {
			d := day
			a.g.SoldOn = &d
		}
		groups[key] = a
		return a
	}
	groupKey := func(inst string, day time.Time) string {
		if dated {
			return inst + "|" + day.Format("2006-01-02")
		}
		return inst
	}
	for _, s := range sales {
		inst := fmt.Sprintf("i%d", s.Instrument)
		lbl := s.Symbol
		if lbl == "" {
			lbl = s.Name
		}
		a := get(groupKey(inst, s.SoldOn), lbl, s.ISIN, s.SoldOn)
		a.ourQty.Add(a.ourQty, s.Qty)
		a.ourRows++
		o := &a.ours
		o.Proceeds += s.Proceeds
		o.Transfer += s.Transfer
		o.Cost += s.Cost
		o.BuyCharges += s.BuyCharges
		o.SellSTT += s.SellSTT
		o.BuySTT += s.BuySTT
		if s.CostUsed == nil {
			a.costUsedOK = false
		} else {
			if o.CostUsed == nil {
				o.CostUsed = new(int64)
			}
			*o.CostUsed += *s.CostUsed
		}
		a.g.DisposalIDs = append(a.g.DisposalIDs, s.ID)
	}
	for _, r := range rep.Rows {
		var inst string
		if id, ok := byISIN[r.ISIN]; ok && r.ISIN != "" {
			inst = fmt.Sprintf("i%d", id)
		} else if id, ok := bySymbol[strings.ToUpper(strings.TrimSpace(r.Instrument))]; ok {
			inst = fmt.Sprintf("i%d", id)
		} else if id, ok := byName[nameKey(r.Instrument)]; ok && nameKey(r.Instrument) != "" {
			inst = fmt.Sprintf("i%d", id)
		} else if r.ISIN != "" {
			inst = "b:" + r.ISIN
		} else {
			inst = "b:" + nameKey(r.Instrument)
		}
		var day time.Time
		if r.SellDate != nil {
			day = *r.SellDate
			if day.Before(from) || day.After(to) {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s row %d: sold %s, outside %s; left out", r.Sheet, r.Line,
					day.Format("2 Jan 2006"), fy))
				continue
			}
		}
		lbl, isin := r.Instrument, r.ISIN
		if s, ok := label[inst]; ok {
			lbl, isin = s.Symbol, s.ISIN
			if lbl == "" {
				lbl = s.Name
			}
		}
		a := get(groupKey(inst, day), lbl, isin, day)
		a.brokerQty.Add(a.brokerQty, r.QtyRat())
		a.brokerRows++
		a.bSell += r.SellPaise
		if r.BuyPaise == nil {
			a.hasBuy = false
		} else {
			a.bBuy += *r.BuyPaise
		}
		if r.PnLPaise == nil {
			a.hasPnL = false
		} else {
			a.bPnL += *r.PnLPaise
		}
		a.whole = a.whole && r.Whole
		a.g.BrokerRows = append(a.g.BrokerRows, fmt.Sprintf("%s:%d", r.Sheet, r.Line))
	}

	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := groups[keys[i]].g, groups[keys[j]].g
		if a.SoldOn != nil && b.SoldOn != nil && !a.SoldOn.Equal(*b.SoldOn) {
			return a.SoldOn.Before(*b.SoldOn)
		}
		if a.Instrument != b.Instrument {
			return a.Instrument < b.Instrument
		}
		return keys[i] < keys[j]
	})
	prefix := fmt.Sprintf("broker_pnl:%d:%s:%d:", owner, fy, registry)
	keep := []string{}
	for _, k := range keys {
		a := groups[k]
		compare(a)
		g := a.g
		switch g.Status {
		case "match":
			out.Matched++
		case "explained":
			out.Explained++
		default:
			out.Unexplained++
		}
		out.Groups = append(out.Groups, g)
		if g.Status != "unexplained" {
			continue
		}
		dedupe := prefix + strings.TrimPrefix(g.Key, "b:")
		keep = append(keep, dedupe)
		payload := map[string]any{"fy": fy, "registry_id": registry, "group": g}
		opened, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &owner, Kind: "broker_pnl_mismatch",
			DedupeKey: dedupe, Title: g.title(), Payload: payload})
		if err != nil {
			return nil, err
		}
		if opened {
			out.ItemsOpened++
		} else if _, err := q.Exec(ctx, `UPDATE inbox_item SET title = $3, payload = $4, status = 'open', resolved_at = NULL
			WHERE household_id = $1 AND dedupe_key = $2`, hh, dedupe, g.title(), payload); err != nil {
			return nil, err
		}
	}
	// Earlier differences this report no longer shows are settled.
	tag, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'broker_pnl_mismatch' AND status = 'open'
		  AND starts_with(dedupe_key, $2) AND NOT dedupe_key = ANY($3)`, hh, prefix, keep)
	if err != nil {
		return nil, err
	}
	out.Resolved = int(tag.RowsAffected())
	return out, nil
}

func (g ReconGroup) title() string {
	when := ""
	if g.SoldOn != nil {
		when = " sold " + g.SoldOn.Format("2 Jan 2006")
	}
	return fmt.Sprintf("Broker P&L for %s%s doesn't match: %s", g.Instrument, when, g.Problem)
}

// cand is one way the broker could have worked a figure out.
type cand struct {
	paise int64
	why   string // empty: the same method as ours
}

// explain finds the first candidate the broker's figure matches, allowing apportioning rounding
// (a paisa per lot) and, for a report rounded to the rupee, up to 50 paise per row.
func explain(broker int64, ours int64, cands []cand, lots, rows int, whole bool) *FieldCheck {
	b := broker
	fc := &FieldCheck{BrokerPaise: &b, OursPaise: ours, DiffPaise: broker - ours}
	abs := func(v int64) int64 {
		if v < 0 {
			return -v
		}
		return v
	}
	for _, pass := range []int{0, 1, 2} {
		for _, c := range cands {
			d := abs(broker - c.paise)
			why := c.why
			switch {
			case pass == 0 && d == 0:
			case pass == 1 && d > 0 && d <= int64(lots):
				why = join(why, fmt.Sprintf("%d paise from splitting charges across lots", d))
			case pass == 2 && whole && d <= int64(50*rows+lots):
				why = join(why, "the broker rounds to the rupee")
			default:
				continue
			}
			fc.Explained = true
			if fc.DiffPaise != 0 {
				fc.Explanation = why
				if why == "" {
					fc.Explanation = "rounding"
				}
			}
			return fc
		}
	}
	fc.Explanation = "not explained"
	return fc
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func compare(a *agg) {
	g := &a.g
	g.BrokerQty, g.OurQty = ratText(a.brokerQty), ratText(a.ourQty)
	switch {
	case a.brokerRows == 0:
		g.Status, g.Problem = "unexplained", fmt.Sprintf("%s units sold here aren't in the broker's report", g.OurQty)
		return
	case a.ourRows == 0:
		g.Status, g.Problem = "unexplained",
			fmt.Sprintf("the broker reports %s units sold that aren't here (a contract note may be missing)", g.BrokerQty)
		return
	case a.brokerQty.Cmp(a.ourQty) != 0:
		g.Status, g.Problem = "unexplained", fmt.Sprintf("the broker reports %s units sold, here %s", g.BrokerQty, g.OurQty)
		return
	}
	o := a.ours
	P, S, C, B := o.Proceeds, o.Transfer, o.Cost, o.BuyCharges
	g.SaleValue = explain(a.bSell, P, []cand{{P, ""}, {P - S, "the broker shows the sale value after selling charges"},
		{P - S - o.SellSTT, "the broker shows the sale value after all selling charges, STT included"}}, a.ourRows, a.brokerRows, a.whole)
	if a.hasBuy {
		cs := []cand{{C, ""}, {C - B, "the broker's cost leaves out buying charges"},
			{C + o.BuySTT, "the broker's cost includes the STT paid on buying"}}
		if a.costUsedOK && o.CostUsed != nil && *o.CostUsed != C {
			cs = append(cs, cand{*o.CostUsed, "the broker uses the 31 Jan 2018 value as cost"},
				cand{*o.CostUsed - B, "the broker uses the 31 Jan 2018 value as cost, without buying charges"})
		}
		g.Cost = explain(a.bBuy, C, cs, a.ourRows, a.brokerRows, a.whole)
	}
	if a.hasPnL {
		G := P - S - C
		cs := []cand{{G, ""}, {P - C, "the broker's profit is before selling charges"},
			{P - C + B, "the broker's profit is before all charges"},
			{G - o.SellSTT - o.BuySTT, "the broker's profit is after STT as well"}}
		if a.costUsedOK && o.CostUsed != nil && *o.CostUsed != C {
			cs = append(cs, cand{P - S - *o.CostUsed, "the broker's profit uses the 31 Jan 2018 value as cost"},
				cand{P - *o.CostUsed, "the broker's profit uses the 31 Jan 2018 value and is before selling charges"})
		}
		if a.hasBuy {
			cs = append(cs, cand{a.bSell - a.bBuy, "the broker's profit is its sale value less its cost"})
		}
		g.Profit = explain(a.bPnL, G, cs, a.ourRows, a.brokerRows, a.whole)
	}
	g.Status = "match"
	var bad []string
	for _, f := range []struct {
		name string
		fc   *FieldCheck
	}{{"sale value", g.SaleValue}, {"cost", g.Cost}, {"profit", g.Profit}} {
		if f.fc == nil {
			continue
		}
		if !f.fc.Explained {
			bad = append(bad, fmt.Sprintf("%s %s here, %s at the broker", f.name, money.Format(f.fc.OursPaise),
				money.Format(*f.fc.BrokerPaise)))
		} else if f.fc.DiffPaise != 0 && g.Status == "match" {
			g.Status = "explained"
		}
	}
	if len(bad) > 0 {
		g.Status, g.Problem = "unexplained", strings.Join(bad, "; ")
	}
}

func ratText(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	s := strings.TrimRight(r.FloatString(6), "0")
	return strings.TrimSuffix(s, ".")
}
