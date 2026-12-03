package statement

import (
	"math"
	"strings"
	"unicode"
)

// Fixed-width (column-aligned) statements: columns come from a ruler row of '-' or '=' runs, else
// from the character positions blank in every date-led row. Tabs expand to 8-column stops, and
// wrapped narration (a line with no date) folds into the row above.

const tabStop = 8

type span struct{ start, end int } // half-open rune range; the last column's end is open

func detectFixedWidth(lines []string) ([]span, bool) {
	expanded := make([][]rune, len(lines))
	for i, l := range lines {
		expanded[i] = expandTabs(l)
	}
	for _, l := range expanded {
		if cols, ok := rulerColumns(l); ok {
			return cols, true
		}
	}
	return detectByWhitespace(expanded)
}

// gridFixed slices every line into the columns, index-aligned with lines (a folded continuation or a
// page marker becomes an empty row).
func gridFixed(lines []string, cols []span) [][]string {
	rows := make([][]string, len(lines))
	for i, l := range lines {
		e := expandTabs(l)
		if !isPageMarker(e) {
			rows[i] = slice(e, cols)
		}
	}
	mergeContinuations(rows)
	return rows
}

// isPageMarker spots "**Continue**" style page-break markers so they never fold into narration.
func isPageMarker(line []rune) bool {
	marked := false
	var word strings.Builder
	for _, c := range line {
		if c == '*' || c == '-' {
			marked = true
		}
		if c < 128 && unicode.IsLetter(c) {
			word.WriteRune(unicode.ToLower(c))
		}
	}
	switch word.String() {
	case "continue", "continued", "contd":
		return marked
	}
	return false
}

func expandTabs(line string) []rune {
	out := make([]rune, 0, len(line))
	for _, ch := range line {
		if ch == '\t' {
			next := (len(out)/tabStop + 1) * tabStop
			for len(out) < next {
				out = append(out, ' ')
			}
		} else {
			out = append(out, ch)
		}
	}
	return out
}

// rulerColumns: a row of only one ruler char and spaces, with at least three runs and 8 chars of rule.
func rulerColumns(line []rune) ([]span, bool) {
	var which rune
	for _, c := range line {
		switch {
		case c == '-' || c == '=':
			if which == 0 {
				which = c
			} else if which != c {
				return nil, false
			}
		case c != ' ':
			return nil, false
		}
	}
	if which == 0 {
		return nil, false
	}
	var runs []span
	total := 0
	for i := 0; i < len(line); {
		if line[i] != which {
			i++
			continue
		}
		s := i
		for i < len(line) && line[i] == which {
			i++
		}
		runs = append(runs, span{s, i})
		total += i - s
	}
	if len(runs) < 3 || total < 8 {
		return nil, false
	}
	// Cut at the midpoint of each gap so slightly over- or under-running values land in the right column.
	cols := make([]span, len(runs))
	for i := range runs {
		start := 0
		if i > 0 {
			start = (runs[i-1].end + runs[i].start) / 2
		}
		end := math.MaxInt
		if i+1 < len(runs) {
			end = (runs[i].end + runs[i+1].start) / 2
		}
		cols[i] = span{start, end}
	}
	return cols, true
}

func detectByWhitespace(lines [][]rune) ([]span, bool) {
	var data [][]rune
	width := 0
	for _, l := range lines {
		if f := strings.Fields(string(l)); len(f) > 0 && dateLike(f[0]) {
			data = append(data, l)
			width = max(width, len(l))
		}
	}
	if len(data) < 3 || width == 0 {
		return nil, false
	}
	gap := make([]bool, width)
	for i := range gap {
		gap[i] = true
	}
	for _, l := range data {
		for i := range gap {
			if i < len(l) && !unicode.IsSpace(l[i]) {
				gap[i] = false
			}
		}
	}
	cuts := []int{0}
	for i := 0; i < width; {
		if !gap[i] {
			i++
			continue
		}
		s := i
		for i < width && gap[i] {
			i++
		}
		if i-s >= 2 {
			cuts = append(cuts, (s+i)/2)
		}
	}
	if len(cuts) < 3 {
		return nil, false
	}
	cols := make([]span, len(cuts))
	for k := range cuts {
		end := math.MaxInt
		if k+1 < len(cuts) {
			end = cuts[k+1]
		}
		cols[k] = span{cuts[k], end}
	}
	return cols, true
}

func slice(line []rune, cols []span) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		if c.start >= len(line) {
			continue
		}
		out[i] = strings.TrimSpace(string(line[c.start:min(c.end, len(line))]))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// mergeContinuations folds lines without a date into the latest dated row, cell by cell. Fixed-width
// wraps break at the column width, not between words, so pieces join without a separator. A blank
// line, a ruler or a column-header row resets the anchor (so a metadata line carrying dates, such as
// the statement period, never swallows the header below it).
func mergeContinuations(rows [][]string) {
	anchor := -1
	for i, r := range rows {
		switch {
		case allEmpty(r) || isRulerRow(r) || headerLike(r):
			anchor = -1
		case anyDate(r):
			anchor = i
		case anchor >= 0:
			for j, piece := range r {
				if piece == "" {
					continue
				}
				if j < len(rows[anchor]) {
					rows[anchor][j] += piece
				} else {
					rows[anchor] = append(rows[anchor], piece)
				}
			}
			rows[i] = nil
		}
	}
}

func allEmpty(r []string) bool {
	for _, c := range r {
		if c != "" {
			return false
		}
	}
	return true
}

func anyDate(r []string) bool {
	for _, c := range r {
		if dateLike(c) {
			return true
		}
	}
	return false
}

func isRulerRow(r []string) bool {
	for _, c := range r {
		if strings.Trim(c, "-= ") != "" {
			return false
		}
	}
	return true
}
