package statement

import "strings"

// delimChars may form a delimiter. Date and time separators (- / . :) deliberately may not.
const delimChars = ",;|~^\t#!$%"

func isDelimChar(r rune) bool { return strings.ContainsRune(delimChars, r) }

// detectDelimiter picks the most plausible, possibly multi-character delimiter. Every maximal run of
// delimiter characters in the file (e.g. "~|~", "^|^", "|||") is a candidate, as are its single
// characters; each is scored by how much meaningful tabular structure it produces.
func detectDelimiter(lines []string) (string, bool) {
	cands := map[string]bool{}
	for _, line := range lines {
		var run strings.Builder
		flush := func() {
			if run.Len() == 0 {
				return
			}
			for _, c := range run.String() {
				cands[string(c)] = true
			}
			cands[run.String()] = true
			run.Reset()
		}
		for _, ch := range line {
			if isDelimChar(ch) {
				run.WriteRune(ch)
			} else {
				flush()
			}
		}
		flush()
	}
	best, bestScore := "", 0
	for c := range cands {
		s := delimScore(lines, c)
		if s == 0 {
			continue
		}
		// Ties go to the longer delimiter ("a~|~b" split by "~" scores like "~|~"), then lexicographic.
		if best == "" || s > bestScore || (s == bestScore && (len(c) > len(best) || (len(c) == len(best) && c < best))) {
			best, bestScore = c, s
		}
	}
	return best, best != ""
}

// delimScore: for the field count (3 or more) this delimiter produces most meaningfully, the total
// number of meaningful fields across those lines.
func delimScore(lines []string, delim string) int {
	byCount := map[int]int{}
	for _, line := range lines {
		fields := splitLine(line, delim)
		if len(fields) < 3 {
			continue
		}
		n := 0
		for _, f := range fields {
			if meaningful(f) {
				n++
			}
		}
		byCount[len(fields)] += n
	}
	best := 0
	for _, v := range byCount {
		best = max(best, v)
	}
	return best
}

func meaningful(f string) bool {
	t := strings.TrimSpace(f)
	if t == "" {
		return false
	}
	for _, r := range t {
		if !isDelimChar(r) {
			return true
		}
	}
	return false
}

// splitLine splits on a possibly multi-character delimiter, honouring double-quote quoting
// ("a,b" stays one field; "" is an escaped quote).
func splitLine(line, delim string) []string {
	var fields []string
	var cur strings.Builder
	inQuotes := false
	for i := 0; i < len(line); {
		rest := line[i:]
		if inQuotes {
			switch {
			case strings.HasPrefix(rest, `""`):
				cur.WriteByte('"')
				i += 2
			case rest[0] == '"':
				inQuotes = false
				i++
			default:
				cur.WriteByte(rest[0])
				i++
			}
			continue
		}
		switch {
		case cur.Len() == 0 && rest[0] == '"':
			inQuotes = true
			i++
		case strings.HasPrefix(rest, delim):
			fields = append(fields, cur.String())
			cur.Reset()
			i += len(delim)
		default:
			cur.WriteByte(rest[0])
			i++
		}
	}
	return append(fields, cur.String())
}
