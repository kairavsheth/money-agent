package statement

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// columnMap says which column holds what. -1 means absent.
type columnMap struct {
	date, particulars  int
	debit, credit      int // a debit/credit pair...
	amount             int // ...or one amount column,
	drcr               int // optionally with a Cr/Dr indicator column
	drcrBlank          CrDr
	reference, balance int
	cardHolder         int
}

// normalize lowercases and keeps letters and digits, turning / - _ . and whitespace into single
// spaces: "AMOUNT(INR)" -> "amount inr", "DR/CR" -> "dr cr".
func normalize(s string) string {
	var b strings.Builder
	space := false
	for _, ch := range s {
		switch {
		case ch < 128 && (unicode.IsLetter(ch) || unicode.IsDigit(ch)):
			b.WriteRune(unicode.ToLower(ch))
			space = false
		case (ch == '/' || ch == '-' || ch == '_' || ch == '.' || unicode.IsSpace(ch)) && !space:
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func findContains(h []string, syns ...string) int {
	for _, s := range syns {
		for i, x := range h {
			if strings.Contains(x, s) {
				return i
			}
		}
	}
	return -1
}

func findEquals(h []string, syns ...string) int {
	for _, s := range syns {
		for i, x := range h {
			if x == s {
				return i
			}
		}
	}
	return -1
}

// mapColumns maps header names onto columns by synonym, falling back to the data's shape.
func mapColumns(headers []string, body [][]string) (columnMap, []string, error) {
	var warn []string
	width := len(headers)
	h := make([]string, width)
	for i, s := range headers {
		h[i] = normalize(s)
	}
	cm := columnMap{debit: -1, credit: -1, amount: -1, drcr: -1}

	cm.date = findContains(h, "txn date", "tran date", "transaction date", "post date", "value date", "date")
	if cm.date < 0 {
		warn = append(warn, "no date header found; using the column with the most date-like values")
		cm.date = columnWhereMost(body, width, dateLike)
		if cm.date < 0 {
			return cm, warn, errors.New("could not identify a date column")
		}
	}
	// Mapping reference and balance columns by name keeps their all-digit values from being taken
	// for amounts below.
	cm.reference = findContains(h, "chq ref", "cheque ref", "ref no", "reference", "utr", "rrn", "instrument",
		"transaction id", "txn id", "chq", "cheque")
	cm.balance = findContains(h, "closing balance", "running balance", "balance")
	cm.cardHolder = findContains(h, "addon customer name", "add on customer name", "card holder", "cardholder",
		"card member", "name on card", "customer name")

	cm.drcr = findContains(h, "dr cr", "cr dr")
	if cm.drcr < 0 {
		cm.drcr = findEquals(h, "type", "txn type", "transaction type")
	}
	cm.debit = findContains(h, "withdrawal", "debit")
	if cm.debit < 0 {
		cm.debit = findEquals(h, "dr")
	}
	cm.credit = findContains(h, "deposit", "credit")
	if cm.credit < 0 {
		cm.credit = findEquals(h, "cr")
	}
	if cm.debit >= 0 && cm.debit == cm.credit {
		// One header naming both sides ("Debit / Credit") is an indicator, not an amount pair.
		cm.drcr, cm.debit, cm.credit = cm.debit, -1, -1
	} else if (cm.debit >= 0) != (cm.credit >= 0) {
		warn = append(warn, "found only one of debit/credit by name; falling back to data-based detection")
		cm.debit, cm.credit = -1, -1
	}

	// An indicator column must hold Cr/Dr values; "type" often means Domestic/International or UPI/POS,
	// and trusting it would mis-sign every amount.
	if cm.drcr >= 0 {
		hasCr, hasDr, hasBlank, ok := indicatorSignals(body, cm.drcr)
		if !ok {
			cm.drcr = -1
		} else if hasBlank {
			switch {
			case hasCr && !hasDr:
				cm.drcrBlank = Dr
			case hasDr && !hasCr:
				cm.drcrBlank = Cr
			}
			if cm.drcrBlank == NoMarker {
				warn = append(warn, fmt.Sprintf("some %q values are blank; those amount signs are taken as-is", headers[cm.drcr]))
			} else {
				side := "Dr"
				if cm.drcrBlank == Cr {
					side = "Cr"
				}
				warn = append(warn, fmt.Sprintf("blank %q values treated as %s", headers[cm.drcr], side))
			}
		}
	}
	if cm.debit < 0 {
		cm.amount = findContains(h, "amount", "amt")
	}
	if cm.debit < 0 && cm.amount < 0 {
		var cands []int
		for i := 0; i < width; i++ {
			if i != cm.date && i != cm.drcr && i != cm.reference && i != cm.balance && mostlyAmounts(body, i) {
				cands = append(cands, i)
			}
		}
		// With three or more amount columns the last is almost always the running balance.
		for len(cands) > 2 {
			dropped := cands[len(cands)-1]
			cands = cands[:len(cands)-1]
			warn = append(warn, fmt.Sprintf("ignoring column %q (assumed running balance / extra amount column)", headers[dropped]))
		}
		switch len(cands) {
		case 2:
			warn = append(warn, "amount columns guessed by position: debit first, credit second")
			cm.debit, cm.credit = cands[0], cands[1]
		case 1:
			warn = append(warn, "amount column identified from data")
			cm.amount = cands[0]
		default:
			return cm, warn, errors.New("could not identify amount column(s)")
		}
	}

	cm.particulars = findContains(h, "narration", "particular", "description", "detail", "remark")
	if cm.particulars < 0 {
		warn = append(warn, "no narration header found; using the longest text column")
		taken := map[int]bool{cm.date: true, cm.debit: true, cm.credit: true, cm.amount: true, cm.drcr: true,
			cm.reference: true, cm.balance: true, cm.cardHolder: true}
		best, bestLen := -1, -1
		for i := 0; i < width; i++ {
			if taken[i] {
				continue
			}
			n := 0
			for _, r := range body {
				n += len(r[i])
			}
			if n > bestLen {
				best, bestLen = i, n
			}
		}
		if best < 0 {
			return cm, warn, errors.New("could not identify a particulars/narration column")
		}
		cm.particulars = best
	}
	return cm, warn, nil
}

// indicatorValue reads a Cr/Dr indicator cell ("Cr", "DEBIT", "withdrawal", ...).
func indicatorValue(s string) CrDr {
	switch normalize(s) {
	case "cr", "c", "credit", "dep", "deposit":
		return Cr
	case "dr", "d", "debit", "w", "wd", "withdrawal":
		return Dr
	}
	return NoMarker
}

// indicatorSignals checks that every non-empty value of column i is an indicator word (and at least
// one exists), reporting which sides appear and whether any cells are blank.
func indicatorSignals(body [][]string, i int) (hasCr, hasDr, hasBlank, ok bool) {
	for _, r := range body {
		v := strings.TrimSpace(r[i])
		if v == "" {
			hasBlank = true
			continue
		}
		switch indicatorValue(v) {
		case Cr:
			hasCr = true
		case Dr:
			hasDr = true
		default:
			return false, false, false, false
		}
	}
	return hasCr, hasDr, hasBlank, hasCr || hasDr
}

func columnWhereMost(body [][]string, width int, pred func(string) bool) int {
	best, bestN := -1, 0
	for i := 0; i < width; i++ {
		n := 0
		for _, r := range body {
			if i < len(r) && pred(r[i]) {
				n++
			}
		}
		if n*2 > len(body) && n > bestN {
			best, bestN = i, n
		}
	}
	return best
}

// mostlyAmounts: at least 90% of the column's non-empty values are amounts.
func mostlyAmounts(body [][]string, i int) bool {
	nonEmpty, amounts := 0, 0
	for _, r := range body {
		v := strings.TrimSpace(r[i])
		if v == "" {
			continue
		}
		nonEmpty++
		if amountLike(v) {
			amounts++
		}
	}
	return nonEmpty > 0 && amounts*10 >= nonEmpty*9
}

// splitCardHolder reads a card statement's holder cell: "ABC KUMAR [Card No : 4567XXXXXX5678 ]"
// gives the name and the add-on card number; the primary holder is printed by name alone.
func splitCardHolder(cell string) (name, card string) {
	cell = strings.TrimSpace(cell)
	rest, hasRest := "", false
	if i := strings.IndexAny(cell, "(["); i >= 0 {
		cell, rest, hasRest = cell[:i], cell[i+1:], true
	}
	name = strings.Join(strings.Fields(cell), " ")
	if hasRest {
		inner := rest
		if i := strings.IndexAny(rest, ")]"); i >= 0 {
			inner = rest[:i]
		}
		if i := strings.LastIndex(inner, ":"); i >= 0 {
			inner = inner[i+1:]
		}
		var v strings.Builder
		digits := 0
		for _, c := range inner {
			if c < 128 && (unicode.IsLetter(c) || unicode.IsDigit(c)) || c == '*' {
				v.WriteRune(c)
				if unicode.IsDigit(c) {
					digits++
				}
			}
		}
		if digits >= 4 {
			card = v.String()
		}
	}
	return name, card
}
