package contractnote

import (
	"fmt"
	"regexp"
	"strings"
)

// Charges billed on a page of their own. A Groww contract note carries a DP charges invoice (CDSL's
// and Groww's depository fees for the day's sells, with IGST) after the note itself. That money is
// not in the note's "Net Amount Receivable / Payable": Groww takes it from the funds account
// separately, so the ledger shows the sell proceeds credited short by exactly that page's total
// (Kairav, 2026-12-17: "there is a separate DP charges page on every Groww contract note"). The page
// is read from the PDF's text layer, which keeps each row on one line:
//
//	1   04-12-2026   CDSL DP Charges    7.00   1.26    8.26
//	2   04-12-2026   Groww DP Charges  33.00   5.94   38.94
//	                                            Total  47.20

var (
	billedRow   = regexp.MustCompile(`^\s*\d+\s+(\d{2}-\d{2}-\d{4})\s+(\S.*?\bDP Charges)\s+(-?[\d,]+\.\d{2})\s+(-?[\d,]+\.\d{2})\s+(-?[\d,]+\.\d{2})\s*$`)
	billedTotal = regexp.MustCompile(`^\s*Total\s+(-?[\d,]+\.\d{2})\s*$`)
)

// billedFromText reads the DP charges page: its rows by printed date, as one charge per row
// (charge plus its GST). It returns nothing unless every row adds up and the rows add up to the
// page's printed Total.
func billedFromText(text string) (map[string][]Charge, string) {
	lines := strings.Split(text, "\n")
	out := map[string][]Charge{}
	var sum int64
	rows := 0
	for i, line := range lines {
		m := billedRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		base, ok1 := ParsePaise(m[3])
		gst, ok2 := ParsePaise(m[4])
		total, ok3 := ParsePaise(m[5])
		if !ok1 || !ok2 || !ok3 {
			return nil, fmt.Sprintf("the DP charges row %q has an unreadable amount", strings.TrimSpace(line))
		}
		if abs64(base+gst-total) > 1 {
			return nil, fmt.Sprintf("the DP charges row %q does not add up", strings.TrimSpace(line))
		}
		name := strings.Join(strings.Fields(m[2]), " ")
		out[m[1]] = append(out[m[1]], Charge{Kind: "dp", Name: name, Paise: total, Deductible: true, Split: SplitEvenly})
		sum += total
		rows++
		// The page's Total follows its rows, after blank lines at most.
		next := i + 1
		for next < len(lines) && strings.TrimSpace(lines[next]) == "" {
			next++
		}
		if next < len(lines) && billedRow.MatchString(lines[next]) {
			continue
		}
		if next >= len(lines) {
			return nil, "the DP charges page has no Total"
		}
		t := billedTotal.FindStringSubmatch(lines[next])
		if t == nil {
			return nil, "the DP charges page has no Total"
		}
		printed, ok := ParsePaise(t[1])
		if !ok || abs64(printed-sum) > int64(rows) {
			return nil, fmt.Sprintf("the DP charges rows come to %s but the page's Total is %s", rupees(sum), strings.TrimSpace(t[1]))
		}
		sum, rows = 0, 0
	}
	if len(out) == 0 {
		return nil, ""
	}
	return out, ""
}

// addBilled hangs each DP charges row on the note of its date (the only note when the file has
// one), and warns about a row that fits no note.
func addBilled(f *File, text string) {
	byDate, problem := billedFromText(text)
	if problem != "" {
		f.Warnings = append(f.Warnings, problem+"; DP charges not read")
		return
	}
	for date, charges := range byDate {
		placed := false
		for i := range f.Notes {
			if f.Notes[i].TradeDate.Format("02-01-2006") == date {
				f.Notes[i].Billed = append(f.Notes[i].Billed, charges...)
				placed = true
				break
			}
		}
		if !placed && len(f.Notes) == 1 {
			f.Notes[0].Billed = append(f.Notes[0].Billed, charges...)
			placed = true
		}
		if !placed {
			f.Warnings = append(f.Warnings, fmt.Sprintf("DP charges dated %s fit no note in the file; not read", date))
		}
	}
}
