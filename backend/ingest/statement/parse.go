package statement

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Transaction is one statement line. Paise is signed as the account holder sees it: a credit
// (deposit, refund, card payment) is positive and a debit (withdrawal, purchase) negative.
type Transaction struct {
	Date        time.Time
	Particulars string
	Paise       int64
	Reference   string
	Balance     *int64 // running balance as printed
	// CardHolder and CardHolderCard come from a card statement's holder column; an add-on card's
	// number is printed beside its holder's name.
	CardHolder     string
	CardHolderCard string
}

// Statement is a parsed export.
type Statement struct {
	Entity          string // account, card or client number from the metadata (may be masked)
	PeriodFrom      *time.Time
	PeriodTo        *time.Time
	Layout          string // the delimiter, or "fixed-width"
	Source          string // "pdf-text" or "docling" for a PDF; empty otherwise
	Headers         []string
	Transactions    []Transaction // date order
	Balances        Balances
	Dues            Dues // a card statement's due date, minimum and total due
	SkippedLeading  int
	SkippedTrailing int
	Warnings        []string
	// Parts are the other accounts of a combined statement (one file, several accounts), each read
	// on its own; this statement is the first.
	Parts []*Statement
	// Accounts is how many different accounts the file's headers name, when more than one; Check
	// refuses a reading that leaves some of them out.
	Accounts int
}

// ErrNotAStatement is returned (wrapped) when no transaction table can be found.
var ErrNotAStatement = errors.New("not a statement")

// Lines splits text into lines, dropping a UTF-8 BOM, carriage returns and invalid UTF-8.
func Lines(data []byte) []string {
	s := strings.ToValidUTF8(strings.TrimPrefix(string(data), "\uFEFF"), "�")
	// pdftotext separates pages with a form feed at the start of the next page's first line.
	s = strings.ReplaceAll(s, "\f", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

type layout struct {
	delim string // "" when fixed-width
	cols  []span
}

func (l layout) rows(lines []string) [][]string {
	if l.delim == "" {
		return gridFixed(lines, l.cols)
	}
	rows := make([][]string, len(lines))
	for i, line := range lines {
		f := splitLine(line, l.delim)
		for j := range f {
			f[j] = strings.TrimSpace(f[j])
		}
		rows[i] = f
	}
	return rows
}

func regionStrength(rows [][]string) int {
	r, ok := findRegion(rows)
	if !ok {
		return 0
	}
	n := 0
	for _, row := range rows[r.start:r.end] {
		if transactionLike(row) {
			n++
		}
	}
	return n
}

// chooseLayout prefers the layout that finds more transactions; a delimiter wins ties.
func chooseLayout(lines []string) (layout, bool) {
	d, dok := detectDelimiter(lines)
	cols, fok := detectFixedWidth(lines)
	switch {
	case dok && fok:
		dl, fl := layout{delim: d}, layout{cols: cols}
		if regionStrength(fl.rows(lines)) > regionStrength(dl.rows(lines)) {
			return fl, true
		}
		return dl, true
	case dok:
		return layout{delim: d}, true
	case fok:
		return layout{cols: cols}, true
	}
	return layout{}, false
}

// Parse reads a text statement export.
func Parse(data []byte) (*Statement, error) {
	lines := Lines(data)
	if len(lines) == 0 {
		return nil, fmt.Errorf("%w: the file is empty", ErrNotAStatement)
	}
	lay, ok := chooseLayout(lines)
	if !ok {
		return nil, fmt.Errorf("%w: no delimiter or fixed-width columns found", ErrNotAStatement)
	}
	rows := lay.rows(lines)
	reg, ok := findRegion(rows)
	if !ok {
		return nil, fmt.Errorf("%w: no transaction table found", ErrNotAStatement)
	}
	st := &Statement{Layout: lay.delim, SkippedLeading: reg.start, SkippedTrailing: len(rows) - reg.end}
	if lay.delim == "" {
		st.Layout = "fixed-width"
	}

	headers := make([]string, reg.width)
	if reg.header >= 0 {
		copy(headers, rows[reg.header])
	} else {
		st.Warnings = append(st.Warnings, "no header row detected; columns identified from data alone")
	}
	for i, h := range headers {
		if strings.TrimSpace(h) == "" {
			headers[i] = fmt.Sprintf("Column %d", i+1)
		}
	}
	st.Headers = headers

	metaEnd := reg.start
	if reg.header >= 0 {
		metaEnd = reg.header
	}
	meta := lines[:metaEnd]
	st.Entity = extractEntity(meta)
	if st.Entity == "" {
		st.Warnings = append(st.Warnings, "could not find an account or card number in the statement's header")
	}
	if from, to, ok := extractPeriod(meta); ok {
		st.PeriodFrom, st.PeriodTo = &from, &to
	}

	// Only transaction-shaped rows of the table's width: drops repeated page headers and separators.
	var body [][]string
	for _, r := range rows[reg.start:reg.end] {
		if len(r) == reg.width && transactionLike(r) {
			body = append(body, r)
		}
	}
	cm, warn, err := mapColumns(headers, body)
	st.Warnings = append(st.Warnings, warn...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotAStatement, err)
	}

	bad, signWarned := 0, false
	for _, row := range body {
		d, ok := parseDate(row[cm.date])
		if !ok {
			bad++
			continue
		}
		amt, ok := rowAmount(row, cm, &signWarned, &st.Warnings)
		if !ok {
			bad++
			continue
		}
		t := Transaction{Date: d, Particulars: row[cm.particulars], Paise: amt}
		if cm.reference >= 0 {
			t.Reference = strings.TrimSpace(row[cm.reference])
		}
		if cm.balance >= 0 {
			if b, _, ok := ParseAmount(row[cm.balance]); ok {
				t.Balance = &b
			}
		}
		if cm.cardHolder >= 0 {
			t.CardHolder, t.CardHolderCard = splitCardHolder(row[cm.cardHolder])
		}
		st.Transactions = append(st.Transactions, t)
	}
	if bad > 0 {
		st.Warnings = append(st.Warnings, fmt.Sprintf("%d row(s) inside the table could not be parsed and were skipped", bad))
	}
	if len(st.Transactions) == 0 {
		return nil, fmt.Errorf("%w: a table was found but no transaction rows could be parsed", ErrNotAStatement)
	}
	// Some banks list newest first; reverse before the stable sort so same-day rows keep their
	// running-balance order.
	tx := st.Transactions
	if tx[0].Date.After(tx[len(tx)-1].Date) {
		slices.Reverse(tx)
	}
	slices.SortStableFunc(tx, func(a, b Transaction) int { return a.Date.Compare(b.Date) })

	st.Balances = extractBalances(lines, lay.delim)
	st.Dues = extractDues(lines, lay.delim)
	return st, nil
}

// rowAmount resolves a row's signed paise from a debit/credit pair, or one amount column with a
// Cr/Dr marker in the cell or in an indicator column.
func rowAmount(row []string, cm columnMap, signWarned *bool, warn *[]string) (int64, bool) {
	if cm.debit >= 0 && cm.credit >= 0 {
		d, _, _ := ParseAmount(row[cm.debit])
		c, _, _ := ParseAmount(row[cm.credit])
		d, c = abs(d), abs(c)
		switch {
		case d == 0 && c == 0:
			return 0, false
		case c == 0:
			return -d, true
		case d == 0:
			return c, true
		}
		if !*signWarned {
			*warn = append(*warn, "some rows had both debit and credit populated; amounts were netted")
			*signWarned = true
		}
		return c - d, true
	}
	if cm.amount < 0 {
		return 0, false
	}
	v, m, ok := ParseAmount(row[cm.amount])
	if !ok {
		return 0, false
	}
	if m == NoMarker && cm.drcr >= 0 {
		m = indicatorValue(row[cm.drcr])
		if m == NoMarker && strings.TrimSpace(row[cm.drcr]) == "" {
			m = cm.drcrBlank
		}
	}
	switch m {
	case Cr:
		return abs(v), true
	case Dr:
		return -abs(v), true
	}
	if !*signWarned {
		*warn = append(*warn, "no Cr/Dr indicator found; amount signs taken as-is from the file")
		*signWarned = true
	}
	return v, true
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// Last4 returns the last four digits of an account or card number ("xxxxxxxx9270" -> "9270"), or ""
// when it has fewer than four trailing digits.
func Last4(entity string) string {
	var digits []byte
	for i := len(entity) - 1; i >= 0 && len(digits) < 4; i-- {
		c := entity[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
		} else if c != ' ' && c != '-' {
			break
		}
	}
	if len(digits) < 4 {
		return ""
	}
	slices.Reverse(digits)
	return string(digits)
}
