package cas

import (
	"fmt"
	"strings"
)

// Check lists the ways a parsed statement contradicts itself. A misread layout (a column shifted,
// a wrapped row mis-joined) almost always breaks one of these, so the importer treats a non-empty
// result as "do not trust without a look" rather than guessing which figure is right.
//
// Per scheme: opening + the sum of unit movements equals the closing balance; every printed running
// balance equals the one before plus the line's units (a tax line has no balance and moves no
// units); units x NAV is the amount within one rupee or 0.01% (stamp duty is deducted from a
// purchase, so the two differ by a few paise); closing units x closing NAV is the market value
// on the same tolerance. Also: PAN shape and that the period runs forward.
func Check(st *Statement) []string {
	var out []string
	add := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	if !st.PeriodFrom.IsZero() && st.PeriodTo.Before(st.PeriodFrom) {
		add("the statement period ends before it starts")
	}
	if st.PAN != "" && !rePAN.MatchString(st.PAN) {
		add("investor PAN %q is not shaped like a PAN", st.PAN)
	}
	for _, f := range st.Folios {
		if f.PAN != "" && !rePAN.MatchString(f.PAN) {
			add("folio %s: PAN %q is not shaped like a PAN", f.FolioNo, f.PAN)
		}
		for _, s := range f.Schemes {
			out = append(out, checkScheme(f, s)...)
		}
	}
	return out
}

func checkScheme(f Folio, s Scheme) []string {
	var out []string
	who := fmt.Sprintf("folio %s, %s", f.FolioNo, s.Name)
	add := func(format string, a ...any) { out = append(out, who+": "+fmt.Sprintf(format, a...)) }
	if s.ISIN != "" && !strings.HasPrefix(s.ISIN, "IN") {
		add("ISIN %q does not look like an ISIN", s.ISIN)
	}
	running := s.Opening
	for i, t := range s.Transactions {
		if !t.IsTax() {
			running += t.Units
		}
		if t.HasBalance {
			if t.Balance != running {
				add("line %d (%s %s): printed balance %s but the units give %s", i+1, t.Date.Format("02-Jan-2006"), t.Description, units(t.Balance), units(running))
				running = t.Balance // report the break once, not on every later line
			}
		}
		if !t.IsTax() && t.Units != 0 && t.NAV != 0 && t.AmountPaise != 0 {
			// units (x1e4) * NAV (x1e4) is rupees x1e8; /1e6 gives paise.
			calc := t.Units * t.NAV / 1_000_000
			if !withinTolerance(calc, t.AmountPaise) {
				add("line %d (%s %s): units x NAV is %s but the amount is %s", i+1, t.Date.Format("02-Jan-2006"), t.Description, paise(calc), paise(t.AmountPaise))
			}
		}
	}
	if running != s.Closing {
		add("opening %s plus the transactions is %s, not the closing balance %s", units(s.Opening), units(running), units(s.Closing))
	}
	if s.CloseNAV != 0 && s.MarketValuePaise != 0 {
		if mv := s.Closing * s.CloseNAV / 1_000_000; !withinTolerance(mv, s.MarketValuePaise) {
			add("closing units x NAV is %s but the market value is %s", paise(mv), paise(s.MarketValuePaise))
		}
	}
	return out
}

// withinTolerance: within one rupee, or 0.01% of the larger figure.
func withinTolerance(a, b int64) bool {
	d := abs(a - b)
	return d <= 100 || d*10000 <= max(abs(a), abs(b))
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func units(v int64) string { return fmt.Sprintf("%d.%04d", v/10000, abs(v)%10000) }
func paise(v int64) string { return fmt.Sprintf("%d.%02d", v/100, abs(v)%100) }
