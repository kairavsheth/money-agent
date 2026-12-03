// Package statement parses bank and card statement exports without per-bank templates.
//
// It is a Go port of the signal-based parser in github.com/kairavsheth/tally-integration
// (src-tauri/src/csv_import): any text export (unknown bank, unknown and possibly multi-character
// delimiter, or column-aligned fixed-width text; metadata above the table, footers below, repeated
// page headers in between) is reduced to dated, signed transactions plus the statement's declared
// balances, account number and period.
//
// Pipeline: pick the layout (delimiter or fixed-width columns), find the transaction region, pull the
// account number and period from the metadata, map columns by header synonyms with data-based
// fallbacks, parse amounts to paise, and read the summary block's opening and closing balances.
package statement

import (
	"strconv"
	"strings"
	"unicode"
)

// CrDr is an explicit credit or debit marker.
type CrDr int

const (
	NoMarker CrDr = iota
	Cr
	Dr
)

// ParseAmount reads an amount cell ("1,23,456.78", "₹ 500", "(500.00)", "500.00 Cr", "118 DR.") as
// signed paise, plus any Cr/Dr marker in the cell itself. No floats.
func ParseAmount(raw string) (int64, CrDr, bool) {
	s := strings.TrimSpace(strings.ToLower(strings.TrimSpace(raw)))
	s = strings.TrimSpace(strings.TrimRight(s, "."))

	marker := NoMarker
	if rest, ok := strings.CutSuffix(s, "cr"); ok {
		marker, s = Cr, strings.TrimSpace(rest)
	} else if rest, ok := strings.CutSuffix(s, "dr"); ok {
		marker, s = Dr, strings.TrimSpace(rest)
	}
	for _, prefix := range []string{"₹", "rs.", "rs", "inr"} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			s = strings.TrimSpace(rest)
			break
		}
	}
	negative := false
	if inner, ok := strings.CutPrefix(s, "("); ok {
		if inner, ok := strings.CutSuffix(inner, ")"); ok {
			negative, s = true, strings.TrimSpace(inner)
		}
	}
	t := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == ',' {
			return -1
		}
		return r
	}, s)
	if rest, ok := strings.CutPrefix(t, "-"); ok {
		negative, t = true, rest
	} else if rest, ok := strings.CutPrefix(t, "+"); ok {
		t = rest
	}
	if t == "" {
		return 0, NoMarker, false
	}
	intPart, frac, _ := strings.Cut(t, ".")
	if intPart == "" && frac == "" {
		return 0, NoMarker, false
	}
	if !allDigits(intPart) || !allDigits(frac) {
		return 0, NoMarker, false
	}
	var rupees int64
	if intPart != "" {
		v, err := strconv.ParseInt(intPart, 10, 64)
		if err != nil || v > (1<<62)/100 {
			return 0, NoMarker, false
		}
		rupees = v
	}
	var paise int64
	switch len(frac) {
	case 0:
	case 1:
		paise = int64(frac[0]-'0') * 10
	default:
		paise = int64(frac[0]-'0')*10 + int64(frac[1]-'0')
	}
	v := rupees*100 + paise
	if negative {
		v = -v
	}
	return v, marker, true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
