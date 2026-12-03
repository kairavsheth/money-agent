// Package booking reads travel and stay bookings out of email (spec, Context model, Bookings): the
// reference (PNR or booking id), provider, dates, origin and destination, amount and cancellation
// terms. Bookings seed trip contexts; a cancellation marks its booking cancelled and opens a refund
// obligation.
//
// Reading is deterministic first: Extract knows the common shapes of confirmation and cancellation
// emails (labelled fields such as "PNR: ...", "Check-in: ...", "Total fare: ..."), whatever the
// provider. Only when it finds nothing and a model router is configured does the email_extract task
// read the email (see LLM), and its answer is checked against the text before anything is stored.
package booking

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/money"
)

// Kinds a booking can have (the booking.kind check; event and other are never extracted).
const (
	Flight = "flight"
	Train  = "train"
	Bus    = "bus"
	Hotel  = "hotel"
)

// Extracted is what one email says about a booking. Dates are calendar dates (UTC midnight).
type Extracted struct {
	Kind         string // flight | train | bus | hotel
	Cancellation bool   // the email cancels the booking
	Provider     string // who sold it (the sender), else the airline / operator / hotel named
	PNR          string
	StartsOn     *time.Time
	EndsOn       *time.Time
	Origin       string
	Destination  string
	AmountPaise  *int64
	// Cancellations: the refund stated, and when it is due (a date, or within N days of the email).
	RefundPaise      *int64
	RefundBy         *time.Time
	RefundWithinDays int
	Terms            string // cancellation terms of a confirmation
}

var (
	labelLine = regexp.MustCompile(`^\s*([A-Za-z][A-Za-z0-9 /&().'-]{0,40}?)\s*:\s*(.+?)\s*$`)
	nonAlpha  = regexp.MustCompile(`[^a-z0-9]+`)

	months  = `(jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec)[a-z]*\.?`
	dDMonY  = regexp.MustCompile(`(?i)\b(\d{1,2})(?:st|nd|rd|th)?[ -]` + months + `[ ,-]+(\d{4}|\d{2})\b`)
	dMonDY  = regexp.MustCompile(`(?i)\b` + months + `[ ]+(\d{1,2})(?:st|nd|rd|th)?,?[ ]+(\d{4})\b`)
	dSlash  = regexp.MustCompile(`\b(\d{1,2})/(\d{1,2})/(\d{4})\b`)
	dISO    = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
	amountR = regexp.MustCompile(`(?i)(?:₹|\brs\.?|\binr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	bareNum = regexp.MustCompile(`\b([0-9][0-9,]*(?:\.[0-9]{1,2})?)\b`)
	refTok  = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9-]{3,}`)
	routeR  = regexp.MustCompile(`(?i)^\s*([A-Za-z][A-Za-z .'()]*?)\s*(?:\bto\b|→|->|–|—|>| - )\s*([A-Za-z][A-Za-z .'()]*?)\s*(?:[,(|]|\bon\b|$)`)
	parenR  = regexp.MustCompile(`\s*\([^)]*\)`)

	cancelR = regexp.MustCompile(`(?im)\b(?:has been|have been|was|is|been|successfully) cancell?ed\b|\bcancell?ation (?:is |has been )?(?:confirmed|successful|processed|complete)\b|\b(?:booking|ticket|reservation|pnr) cancell?ed\b|\bcancell?ed (?:booking|ticket|reservation)\b|\b(?:pnr|booking|ticket|reservation)\s+(?:id\s+|no\.?\s+)?[A-Za-z0-9-]*\d[A-Za-z0-9-]*\s+(?:has been |is )?cancell?ed\b|^\s*cancell?ed\b`)
	withinR = regexp.MustCompile(`(?i)within\s+(\d{1,2})(?:\s*-\s*(\d{1,2}))?\s+(working|business)?\s*days`)
	refundR = regexp.MustCompile(`(?i)refund(?:able)?(?: amount)?(?: of)?\s*(?:₹|\brs\.?|\binr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	termsR  = regexp.MustCompile(`(?i)(free cancell?ation[^\n]*|non[- ]refundable[^\n]*|cancell?ation (?:charges?|fees?)[^\n]*)`)
)

// Label groups, normalised (lowercase, words joined by single spaces). Order is priority.
var (
	pnrLabels = []string{"pnr", "pnr no", "pnr number", "airline pnr", "booking reference", "booking ref", "booking id",
		"booking no", "booking number", "reservation id", "reservation number", "reservation no", "confirmation number",
		"confirmation no", "confirmation code", "ticket no", "ticket number", "trip id", "itinerary no", "itinerary number"}
	providerLabels = []string{"airline", "carrier", "bus operator", "operator", "travels", "hotel", "hotel name",
		"property", "property name", "provider"}
	startLabels = []string{"date of journey", "journey date", "travel date", "departure date", "departure", "departs",
		"depart", "departure time", "onward", "outbound", "onward journey", "boarding time", "travel on", "date"}
	endLabels       = []string{"return", "return date", "return journey", "inbound", "arrival", "arrival date"}
	hotelStartLabel = []string{"check in", "check in date", "checkin", "arrival date", "arrival", "date"}
	hotelEndLabels  = []string{"check out", "check out date", "checkout", "departure date", "departure"}
	hotelDestLabels = []string{"city", "location", "destination"}
	originLabels    = []string{"from", "origin", "departure city", "boarding point", "boarding at", "boarding", "source", "leaving from"}
	destLabels      = []string{"to", "destination", "arrival city", "dropping point", "drop point", "going to"}
	routeLabels     = []string{"route", "sector", "journey", "trip", "onward", "outbound", "onward journey"}
	amountLabels    = []string{"total fare", "total amount", "amount paid", "total paid", "grand total", "total price",
		"total charged", "you paid", "booking amount", "total", "fare", "amount", "price"}
	refundLabels = []string{"refund amount", "refundable amount", "amount refunded", "amount to be refunded", "total refund",
		"refund due", "refund"}
	refundByLabels = []string{"refund by", "expected by", "refund date", "expected refund date", "refund expected by"}
	termsLabels    = []string{"cancellation policy", "cancellation terms", "cancellation", "cancellation charges", "refund policy"}
)

var kindWords = map[string][]string{
	Flight: {"flight", "flights", "airline", "airport", "terminal", "boarding pass", "baggage", "cabin", "sector", "aircraft"},
	Train:  {"train", "coach", "berth", "railway", "rail", "platform", "station"},
	Bus:    {"bus", "boarding point", "dropping point", "seat no", "travels", "sleeper bus"},
	Hotel: {"hotel", "inn", "resort", "check-in", "check in", "check-out", "check out", "checkout", "room", "rooms",
		"nights", "guest", "guests", "property", "stay"},
}

var kindRes = func() map[string][]*regexp.Regexp {
	out := map[string][]*regexp.Regexp{}
	for k, ws := range kindWords {
		for _, w := range ws {
			out[k] = append(out[k], regexp.MustCompile(`\b`+regexp.QuoteMeta(w)+`\b`))
		}
	}
	return out
}()

type field struct{ label, value string }

func normLabel(s string) string {
	return strings.TrimSpace(nonAlpha.ReplaceAllString(strings.ToLower(s), " "))
}

// fields reads every "Label: value" pair, one per line or per "|"-separated cell.
func fields(text string) []field {
	var out []field
	for _, line := range strings.Split(text, "\n") {
		for _, cell := range strings.Split(line, "|") {
			m := labelLine.FindStringSubmatch(cell)
			if m == nil {
				continue
			}
			out = append(out, field{normLabel(m[1]), strings.TrimSpace(m[2])})
		}
	}
	return out
}

// first returns the first value whose label is in labels, trying the labels in priority order, for
// which ok accepts it.
func first(fs []field, labels []string, ok func(string) bool) string {
	for _, l := range labels {
		for _, f := range fs {
			if f.label == l && (ok == nil || ok(f.value)) {
				return f.value
			}
		}
	}
	return ""
}

// FindDate returns the first full date (with a year) written in s, day first as Indian emails write
// them: 12 Dec 2026, 12-Dec-26, Sat, 12 December 2026, Dec 12, 2026, 12/12/2026 or 2026-12-12.
func FindDate(s string) *time.Time {
	best, at := (*time.Time)(nil), len(s)+1
	try := func(re *regexp.Regexp, conv func([]string) (int, int, int)) {
		loc := re.FindStringSubmatchIndex(s)
		if loc == nil || loc[0] >= at {
			return
		}
		m := make([]string, len(loc)/2)
		for i := range m {
			if loc[2*i] >= 0 {
				m[i] = s[loc[2*i]:loc[2*i+1]]
			}
		}
		y, mo, d := conv(m)
		if y < 100 {
			y += 2000
		}
		if mo < 1 || mo > 12 || d < 1 || d > 31 {
			return
		}
		t := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
		if t.Day() != d {
			return
		}
		best, at = &t, loc[0]
	}
	try(dDMonY, func(m []string) (int, int, int) { return atoi(m[3]), monthNum(m[2]), atoi(m[1]) })
	try(dMonDY, func(m []string) (int, int, int) { return atoi(m[3]), monthNum(m[1]), atoi(m[2]) })
	try(dSlash, func(m []string) (int, int, int) { return atoi(m[3]), atoi(m[2]), atoi(m[1]) })
	try(dISO, func(m []string) (int, int, int) { return atoi(m[1]), atoi(m[2]), atoi(m[3]) })
	return best
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func monthNum(s string) int {
	s = strings.ToLower(s)
	for i, m := range []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"} {
		if strings.HasPrefix(s, m) {
			return i + 1
		}
	}
	return 0
}

// FindAmount reads the first rupee amount in s ("₹4,520.00", "Rs. 1200", "INR 3,150"), else a bare
// number when s is nothing but one.
func FindAmount(s string) *int64 {
	if m := amountR.FindStringSubmatch(s); m != nil {
		if p, err := money.ParsePaise(m[1]); err == nil && p > 0 {
			return &p
		}
	}
	t := strings.TrimSpace(s)
	if m := bareNum.FindStringSubmatch(t); m != nil && strings.TrimSpace(m[0]) == t {
		if p, err := money.ParsePaise(m[1]); err == nil && p > 0 {
			return &p
		}
	}
	return nil
}

func hasDate(s string) bool   { return FindDate(s) != nil }
func hasAmount(s string) bool { return FindAmount(s) != nil }

// cleanPlace keeps the place name: "Pune (PNQ), Terminal 2" -> "Pune".
func cleanPlace(s string) string {
	s = parenR.ReplaceAllString(s, "")
	for _, cut := range []string{",", " on ", " at ", " - ", "|", ";"} {
		if i := strings.Index(strings.ToLower(s), cut); i > 0 {
			s = s[:i]
		}
	}
	s = strings.Trim(strings.TrimSpace(s), ".")
	if strings.Contains(s, "@") || FindDate(s) != nil || len(s) > 40 || strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' }) >= 0 {
		return ""
	}
	return s
}

// addressCity is the last comma-separated part of an address that reads as a place name.
func addressCity(s string) string {
	parts := strings.Split(s, ",")
	for i := len(parts) - 1; i > 0; i-- {
		if p := cleanPlace(parts[i]); p != "" {
			return p
		}
	}
	return ""
}

func route(s string) (from, to string) {
	m := routeR.FindStringSubmatch(parenR.ReplaceAllString(s, ""))
	if m == nil {
		return "", ""
	}
	return cleanPlace(m[1]), cleanPlace(m[2])
}

// SenderName is the provider a From header names: its display name, else the domain's first label.
func SenderName(from string) string {
	from = strings.TrimSpace(from)
	if i := strings.Index(from, "<"); i > 0 {
		return strings.Trim(strings.TrimSpace(from[:i]), `"'`)
	}
	addr := strings.Trim(from, "<> ")
	if _, dom, ok := strings.Cut(addr, "@"); ok {
		label, _, _ := strings.Cut(dom, ".")
		return label
	}
	return ""
}

func kindOf(lower string) string {
	best, score := "", 0
	for _, k := range []string{Flight, Train, Bus, Hotel} {
		n := 0
		for _, re := range kindRes[k] {
			n += len(re.FindAllStringIndex(lower, -1))
		}
		if n > score {
			best, score = k, n
		}
	}
	return best
}

// IsCancellation reports whether the email cancels a booking (rather than describing a policy).
func IsCancellation(text string) bool { return cancelR.MatchString(text) }

// Extract reads one email (sender is its From header; text its subject and body, redacted). It
// returns nil when the email is not a booking confirmation or cancellation it can read.
func Extract(sender, text string) *Extracted {
	fs := fields(text)
	lower := strings.ToLower(text)
	x := &Extracted{Cancellation: IsCancellation(text), Kind: kindOf(lower)}

	if v := first(fs, pnrLabels, func(v string) bool { return refTok.MatchString(v) }); v != "" {
		x.PNR = strings.ToUpper(refTok.FindString(v))
	}
	if x.PNR == "" || (x.Kind == "" && !x.Cancellation) {
		return nil
	}

	x.Provider = SenderName(sender)
	if x.Provider == "" {
		x.Provider = cleanPlace(first(fs, providerLabels, nil))
	}

	starts, ends, dests := startLabels, endLabels, destLabels
	if x.Kind == Hotel {
		starts, ends, dests = hotelStartLabel, hotelEndLabels, hotelDestLabels
	}
	if v := first(fs, starts, hasDate); v != "" {
		x.StartsOn = FindDate(v)
	}
	if v := first(fs, ends, hasDate); v != "" {
		x.EndsOn = FindDate(v)
	}
	if x.StartsOn != nil && x.EndsOn != nil && x.EndsOn.Before(*x.StartsOn) {
		x.EndsOn = nil
	}

	place := func(v string) bool { return cleanPlace(v) != "" }
	x.Origin = cleanPlace(first(fs, originLabels, place))
	x.Destination = cleanPlace(first(fs, dests, place))
	if x.Kind == Hotel {
		x.Origin = ""
		if x.Destination == "" {
			x.Destination = addressCity(first(fs, []string{"address", "property", "hotel"}, nil))
		}
	} else if x.Origin == "" || x.Destination == "" {
		if v := first(fs, routeLabels, func(v string) bool { f, t := route(v); return f != "" && t != "" }); v != "" {
			f, t := route(v)
			if x.Origin == "" {
				x.Origin = f
			}
			if x.Destination == "" {
				x.Destination = t
			}
		}
	}

	if v := first(fs, amountLabels, hasAmount); v != "" {
		x.AmountPaise = FindAmount(v)
	}
	if v := first(fs, termsLabels, nil); v != "" {
		x.Terms = clip(v, 300)
	} else if m := termsR.FindString(text); m != "" {
		x.Terms = clip(strings.TrimSpace(m), 300)
	}

	if x.Cancellation {
		if v := first(fs, refundLabels, hasAmount); v != "" {
			x.RefundPaise = FindAmount(v)
		} else if m := refundR.FindStringSubmatch(text); m != nil {
			if p, err := money.ParsePaise(m[1]); err == nil && p > 0 {
				x.RefundPaise = &p
			}
		}
		if v := first(fs, refundByLabels, hasDate); v != "" {
			x.RefundBy = FindDate(v)
		}
		if m := withinR.FindStringSubmatch(text); m != nil {
			n := atoi(m[1])
			if m[2] != "" {
				n = atoi(m[2])
			}
			if m[3] != "" {
				n += (n + 4) / 5 * 2 // working days: weekends on top
			}
			x.RefundWithinDays = n
		}
		x.Terms = ""
		return x
	}
	// A confirmation needs a date or an amount to be worth keeping.
	if x.StartsOn == nil && x.AmountPaise == nil {
		return nil
	}
	return x
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimSpace(s[:n])
}

// LooksLikeBooking says whether a model is worth asking about an email the templates could not
// read: it talks about a reservation of some kind.
func LooksLikeBooking(text string) bool {
	l := strings.ToLower(text)
	if !regexp.MustCompile(`\b(pnr|booking|reservation|itinerary|e-ticket|ticket|check-in|confirmation)\b`).MatchString(l) {
		return false
	}
	return kindOf(l) != "" || IsCancellation(text)
}
