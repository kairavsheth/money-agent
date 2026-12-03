// Package parsers reads transactions out of redacted SMS, notification and email text on the
// server: active templates first, then the LLM fallback (through the model router), then "unparsed".
//
// A successful LLM parse drafts a candidate template mechanically: the text with the parsed values
// turned into named groups and every other number generalised. The candidate is promoted after 5
// confirmed parses with no failures and retired after 2 failures (AGENTS.md, parsers). Active
// templates are also served to phones.
package parsers

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// Spec is a template: one regular expression with named groups, plus what the wording fixes.
// Group names: amount (required), last4, ref, counterparty, vpa. The syntax is common to Go (RE2)
// and Java/Kotlin: (?<name>...), \d, \s, character classes.
type Spec struct {
	Pattern     string `json:"pattern"`
	Direction   string `json:"direction"`
	AccountKind string `json:"account_kind,omitempty"`
}

var (
	amountGroup = `(?<amount>[0-9][0-9,]*(?:\.[0-9]{1,2})?)`
	groups      = map[string]string{
		"last4":        `(?<last4>[0-9]{4})`,
		"ref":          `(?<ref>[A-Za-z0-9]+)`,
		"vpa":          `(?<vpa>[A-Za-z0-9._-]+@[A-Za-z0-9._-]+)`,
		"counterparty": `(?<counterparty>.+?)`,
	}
)

// amountForms lists how an amount may be printed, most specific first.
func amountForms(paise int64) []string {
	r, p := paise/100, paise%100
	plain := strconv.FormatInt(r, 10)
	grouped := indianGroup(plain)
	var out []string
	for _, w := range []string{grouped, plain} {
		out = append(out, fmt.Sprintf("%s.%02d", w, p))
		if p%10 == 0 {
			out = append(out, fmt.Sprintf("%s.%d", w, p/10))
		}
		if p == 0 {
			out = append(out, w)
		}
	}
	return out
}

// indianGroup writes 1234567 as 12,34,567.
func indianGroup(d string) string {
	if len(d) <= 3 {
		return d
	}
	head, tail := d[:len(d)-3], d[len(d)-3:]
	var parts []string
	for len(head) > 2 {
		parts = append([]string{head[len(head)-2:]}, parts...)
		head = head[:len(head)-2]
	}
	if head != "" {
		parts = append([]string{head}, parts...)
	}
	return strings.Join(parts, ",") + "," + tail
}

type span struct {
	start, end int
	group      string
}

// findValue finds a whole-token occurrence of v in text (not inside a longer number or word).
func findValue(text, v string) (int, bool) {
	if v == "" {
		return 0, false
	}
	from := 0
	for {
		i := strings.Index(text[from:], v)
		if i < 0 {
			return 0, false
		}
		i += from
		before, after := rune(' '), rune(' ')
		if i > 0 {
			before = rune(text[i-1])
		}
		if j := i + len(v); j < len(text) {
			after = rune(text[j])
		}
		alnum := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
		edgeOK := !(alnum(before) && alnum(rune(v[0]))) && !(alnum(after) && alnum(rune(v[len(v)-1])))
		// "Rs.450" and "INR450": a currency prefix glued to the amount still counts as a boundary.
		if !edgeOK && unicode.IsDigit(rune(v[0])) && unicode.IsLetter(before) && !alnum(after) {
			edgeOK = true
		}
		if edgeOK {
			return i, true
		}
		from = i + 1
	}
}

var ErrNoTemplate = errors.New("the text doesn't show the parsed amount; no template drafted")

// Derive drafts a template from one redacted text and what was parsed from it. The result is checked
// to read the same values back from the text.
func Derive(text string, p capture.Parsed) (Spec, error) {
	var spans []span
	taken := func(s, e int) bool {
		for _, x := range spans {
			if s < x.end && e > x.start {
				return true
			}
		}
		return false
	}
	add := func(v, group string) bool {
		i, ok := findValue(text, v)
		if !ok || taken(i, i+len(v)) {
			return false
		}
		spans = append(spans, span{i, i + len(v), group})
		return true
	}
	found := false
	for _, f := range amountForms(p.AmountPaise) {
		if add(f, "amount") {
			found = true
			break
		}
	}
	if !found {
		return Spec{}, ErrNoTemplate
	}
	if p.VPA != "" {
		add(p.VPA, "vpa")
	}
	if p.Reference != "" {
		add(p.Reference, "ref")
	}
	if p.AccountLast4 != "" {
		// Redacted numbers read XX1234: take the last four of a masked number first.
		if i := strings.Index(text, "XX"+p.AccountLast4); i >= 0 && !taken(i+2, i+6) {
			spans = append(spans, span{i + 2, i + 6, "last4"})
		} else {
			add(p.AccountLast4, "last4")
		}
	}
	if p.Counterparty != "" && !strings.EqualFold(p.Counterparty, p.VPA) {
		add(p.Counterparty, "counterparty")
	}

	var b strings.Builder
	pos := 0
	for pos < len(text) {
		var hit *span
		for i := range spans {
			if spans[i].start == pos {
				hit = &spans[i]
			}
		}
		if hit != nil {
			if hit.group == "amount" {
				b.WriteString(amountGroup)
			} else {
				b.WriteString(groups[hit.group])
			}
			pos = hit.end
			continue
		}
		r := rune(text[pos])
		switch {
		case r >= '0' && r <= '9':
			// A whole number, grouping and decimals included: "48,750.00" reads like "12.00".
			for pos < len(text) && !startsSpan(spans, pos) {
				c := text[pos]
				if isDigit(c) || ((c == ',' || c == '.') && pos+1 < len(text) && isDigit(text[pos+1])) {
					pos++
					continue
				}
				break
			}
			b.WriteString(`[0-9]+(?:[.,][0-9]+)*`)
		case unicode.IsLetter(r):
			// A month name varies from message to message; other words are the template's wording.
			e := pos
			for e < len(text) && unicode.IsLetter(rune(text[e])) && !startsSpan(spans, e) {
				e++
			}
			if months[strings.ToLower(text[pos:e])] {
				b.WriteString(`[A-Za-z]+`)
			} else {
				b.WriteString(regexp.QuoteMeta(text[pos:e]))
			}
			pos = e
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			for pos < len(text) && strings.ContainsRune(" \t\n\r", rune(text[pos])) && !startsSpan(spans, pos) {
				pos++
			}
			b.WriteString(`\s+`)
		default:
			// Whole UTF-8 characters; escape the regexp metacharacters.
			_, size := decodeRune(text[pos:])
			b.WriteString(regexp.QuoteMeta(text[pos : pos+size]))
			pos += size
		}
	}
	spec := Spec{Pattern: b.String(), Direction: p.Direction, AccountKind: p.AccountKind}
	got, ok := spec.Match(text)
	if !ok || got.AmountPaise != p.AmountPaise {
		return Spec{}, fmt.Errorf("drafted template doesn't read the text back")
	}
	return spec, nil
}

var months = map[string]bool{}

func init() {
	for _, m := range []string{"january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december"} {
		months[m], months[m[:3]] = true, true
	}
	months["sept"] = true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func startsSpan(spans []span, pos int) bool {
	for _, s := range spans {
		if s.start == pos {
			return true
		}
	}
	return false
}

func decodeRune(s string) (rune, int) {
	for i, r := range s {
		if i == 0 {
			return r, len(string(r))
		}
	}
	return 0, 1
}

// Match reads a transaction from text with the template.
func (s Spec) Match(text string) (capture.Parsed, bool) {
	re, err := regexp.Compile(`^\s*` + s.Pattern + `\s*$`)
	if err != nil {
		return capture.Parsed{}, false
	}
	m := re.FindStringSubmatch(text)
	if m == nil {
		return capture.Parsed{}, false
	}
	p := capture.Parsed{Direction: s.Direction, AccountKind: s.AccountKind}
	for i, name := range re.SubexpNames() {
		v := strings.TrimSpace(m[i])
		switch name {
		case "amount":
			paise, ok := parseRupees(v)
			if !ok {
				return capture.Parsed{}, false
			}
			p.AmountPaise = paise
		case "last4":
			p.AccountLast4 = v
		case "ref":
			p.Reference = v
		case "vpa":
			p.VPA = v
		case "counterparty":
			p.Counterparty = v
		}
	}
	return p, p.AmountPaise > 0
}

// parseRupees reads "1,23,456.7" as paise without floats.
func parseRupees(s string) (int64, bool) {
	s = strings.ReplaceAll(s, ",", "")
	whole, frac, _ := strings.Cut(s, ".")
	r, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || len(frac) > 2 {
		return 0, false
	}
	var p int64
	if frac != "" {
		f, err := strconv.ParseInt(frac, 10, 64)
		if err != nil {
			return 0, false
		}
		if len(frac) == 1 {
			f *= 10
		}
		p = f
	}
	return r*100 + p, true
}
