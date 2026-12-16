package statement

import (
	"regexp"
	"strings"
)

// accountHeaderRe is a line that opens one account's section in a combined statement
// ("Account No : XX9270"); a bank's combined email statement repeats it for every account.
var accountHeaderRe = regexp.MustCompile(`(?i)^\s*(?:account|a/c)\s*(?:no|number)\.?\s*:`)

// SplitAccounts cuts a converted statement holding several accounts (each opened by an
// "Account No :" line and followed by its own transaction table) into one text per account. Lines
// before the first account go with it. A text with fewer than two such sections comes back whole.
func SplitAccounts(text []byte) [][]byte {
	lines := strings.Split(string(text), "\n")
	var starts []int
	for i, l := range lines {
		if accountHeaderRe.MatchString(l) {
			starts = append(starts, i)
		}
	}
	// Keep only headers that have a table between them and the next one.
	var cuts []int
	for k, s := range starts {
		end := len(lines)
		if k+1 < len(starts) {
			end = starts[k+1]
		}
		for _, l := range lines[s:end] {
			if strings.HasPrefix(strings.TrimSpace(l), "|") {
				cuts = append(cuts, s)
				break
			}
		}
	}
	if len(cuts) < 2 {
		return [][]byte{text}
	}
	out := make([][]byte, 0, len(cuts))
	for k, s := range cuts {
		from, to := s, len(lines)
		if k == 0 {
			from = 0
		}
		if k+1 < len(cuts) {
			to = cuts[k+1]
		}
		out = append(out, []byte(strings.Join(lines[from:to], "\n")))
	}
	return out
}

// parseParts parses each account's section of a converted statement. It returns nil unless there
// are several sections and every one parses and adds up.
func parseParts(md []byte) []*Statement {
	secs := SplitAccounts(md)
	if len(secs) < 2 {
		return nil
	}
	var out []*Statement
	for _, s := range secs {
		st, err := Parse(s)
		if err != nil || len(Check(st)) > 0 {
			return nil
		}
		st.Source = "docling"
		out = append(out, st)
	}
	return out
}
