package tax

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/kairavsheth/money-agent/backend/money"
)

// Instalment is one advance-tax due date and the share of the year's tax due by then, cumulatively.
type Instalment struct {
	Due           time.Time `json:"due"`
	CumulativePct int       `json:"cumulative_pct"`
}

// Instalments reads a financial year's advance-tax schedule (rule advance_tax.instalments).
func Instalments(ctx context.Context, rules Rules, fy string) ([]Instalment, Rule, error) {
	from, _, err := ParseFY(fy)
	if err != nil {
		return nil, Rule{}, err
	}
	r, err := ruleAt(ctx, rules, "advance_tax.instalments", from)
	if err != nil {
		return nil, r, err
	}
	var v struct {
		Instalments []struct {
			Due           string `json:"due"`
			CumulativePct int    `json:"cumulative_pct"`
		} `json:"instalments"`
	}
	if err := decode(r.Value, &v); err != nil {
		return nil, r, fmt.Errorf("advance_tax.instalments version %d: %w", r.ID, err)
	}
	var out []Instalment
	for _, x := range v.Instalments {
		var m, d int
		if _, err := fmt.Sscanf(x.Due, "%d-%d", &m, &d); err != nil || m < 1 || m > 12 || d < 1 || d > 31 {
			return nil, r, fmt.Errorf("advance_tax.instalments version %d: bad due date %q", r.ID, x.Due)
		}
		y := from.Year()
		if time.Month(m) < time.April {
			y++
		}
		out = append(out, Instalment{Due: time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC), CumulativePct: x.CumulativePct})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Due.Before(out[j].Due) })
	return out, r, nil
}

// AdvanceTaxStatus is where an owner stands on a day of the year: the schedule, the next instalment,
// and the tax on the capital gains realised so far. It gives no instalment amount: that depends on
// the owner's whole income, which this system does not know.
type AdvanceTaxStatus struct {
	FY          string       `json:"fy"`
	On          time.Time    `json:"on"`
	Instalments []Instalment `json:"instalments"`
	Next        *Instalment  `json:"next,omitempty"`
	// CapitalGains covers the disposals sold on or before On.
	CapitalGains   *CGResult `json:"capital_gains"`
	Trace          []Step    `json:"trace"`
	RuleVersionIDs []int64   `json:"rule_version_ids"`
}

// AdvanceTax works out an owner's advance-tax position on a day: the next instalment from the
// approved schedule and the capital-gains tax on what has been sold so far this year.
func AdvanceTax(ctx context.Context, rules Rules, on time.Time, disposals []Disposal) (*AdvanceTaxStatus, error) {
	fy := FYLabel(on)
	rec := &recorder{Rules: rules}
	ins, r, err := Instalments(ctx, rec, fy)
	if err != nil {
		return nil, err
	}
	st := &AdvanceTaxStatus{FY: fy, On: on, Instalments: ins}
	st.Trace = append(st.Trace, step("instalments", r, fmt.Sprintf("advance_tax.instalments for %s: %s", fy, instalmentText(ins))))
	for i := range ins {
		if !ins[i].Due.Before(dateOnly(on)) {
			st.Next = &ins[i]
			break
		}
	}
	var sold []Disposal
	for _, d := range disposals {
		if !d.SoldOn.After(on) {
			sold = append(sold, d)
		}
	}
	if st.CapitalGains, err = CapitalGains(ctx, rec, fy, sold); err != nil {
		return nil, err
	}
	st.RuleVersionIDs = mergeIDs(rec.ids(), st.CapitalGains.RuleVersionIDs)
	return st, nil
}

func instalmentText(ins []Instalment) string {
	s := ""
	for i, x := range ins {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprintf("%d%% by %s", x.CumulativePct, x.Due.Format("2 Jan 2006"))
	}
	return s
}

func dateOnly(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func mergeIDs(a, b []int64) []int64 {
	seen := map[int64]bool{}
	out := []int64{}
	for _, s := range [][]int64{a, b} {
		for _, id := range s {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Summary is one line for a reminder about the realised capital-gains tax.
func (s *AdvanceTaxStatus) Summary() string {
	cg := s.CapitalGains
	switch {
	case !cg.Complete:
		return "the tax on this year's capital gains can't be worked out yet (see the blocked sales)"
	case cg.TotalTaxPaise == nil:
		return "no capital-gains tax so far this year"
	default:
		return fmt.Sprintf("tax on capital gains realised so far this year: %s", money.Format(*cg.TotalTaxPaise))
	}
}
