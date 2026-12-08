// Package found finds the household's recurring bills and family deadlines in its sources (H1):
// bill emails and SMS from billers (electricity, gas, broadband, water, postpaid mobile, society
// maintenance, rent), deadline notices (insurance premiums and renewals, vehicle insurance, PUC,
// FD maturities, property tax, fee last dates, SIP dates), and payments to known billers.
//
// Reading is code, never a model: a notice is recognised by its words, the amount only from a
// labelled line ("Amount Due", "Bill Amount", "Premium") and the date only from a labelled one
// ("Due Date", "Pay by", "renews on", "matures on"). Card statements and card dues are left to
// package cardstmt (C4).
package found

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/money"
)

// Notice is what one message says.
type Notice struct {
	What        string // bill | deadline
	Kind        string // household_bill.kind | family_deadline.kind
	Key         string // biller ("tata_power") or issuer key ("fd:hdfcbank")
	AccountRef  string // last 4 digits of the consumer, policy, FD or folio number; "" when not shown
	Label       string // "Tata Power electricity bill"
	AmountPaise int64  // 0: no labelled amount
	DueOn       *time.Time
	Recurrence  string // deadlines: none | monthly | quarterly | half_yearly | yearly
	Cadence     string // bills: monthly | bimonthly | quarterly | yearly
}

type biller struct {
	key, name, kind string
	re              *regexp.Regexp
}

func b(key, name, kind, pattern string) biller {
	return biller{key, name, kind, regexp.MustCompile(`(?i)` + pattern)}
}

// billers, most specific first. The generic ones last (key = kind) catch billers not listed.
var billers = []biller{
	// Electricity
	b("tata_power", "Tata Power", "electricity", `tata ?power|\btatapw`),
	b("adani_electricity", "Adani Electricity", "electricity", `adani ?electricity|\baeml\b|adanie`),
	b("bses", "BSES", "electricity", `\bbses\b|bsesrajdhani|bsesyamuna`),
	b("tpddl", "Tata Power-DDL", "electricity", `\btpddl\b`),
	b("msedcl", "MSEDCL", "electricity", `msedcl|mahavitaran|mahadiscom`),
	b("best", "BEST", "electricity", `best undertaking|brihanmumbai electric`),
	b("bescom", "BESCOM", "electricity", `\bbescom\b`),
	b("tangedco", "TANGEDCO", "electricity", `tangedco|\btneb\b|tnpdcl`),
	b("cesc", "CESC", "electricity", `\bcesc\b`),
	b("torrent_power", "Torrent Power", "electricity", `torrent ?power`),
	b("kseb", "KSEB", "electricity", `\bkseb\b|kerala state electricity`),
	b("uppcl", "UPPCL", "electricity", `\buppcl\b`),
	b("pspcl", "PSPCL", "electricity", `\bpspcl\b`),
	b("wbsedcl", "WBSEDCL", "electricity", `\bwbsedcl\b`),
	b("telangana_discom", "TGSPDCL", "electricity", `\b(?:ts|tg)spdcl\b`),
	b("ap_discom", "APSPDCL", "electricity", `\bap(?:s|e|c)pdcl\b`),
	// Piped gas and LPG
	b("mgl", "Mahanagar Gas", "gas", `mahanagar ?gas|\bmgl\b`),
	b("igl", "Indraprastha Gas", "gas", `indraprastha ?gas|\bigl\b`),
	b("adani_gas", "Adani Total Gas", "gas", `adani (?:total )?gas`),
	b("gujarat_gas", "Gujarat Gas", "gas", `gujarat ?gas`),
	b("torrent_gas", "Torrent Gas", "gas", `torrent ?gas`),
	b("indane", "Indane", "gas", `\bindane\b`),
	b("hp_gas", "HP Gas", "gas", `\bhp ?gas\b`),
	b("bharat_gas", "Bharatgas", "gas", `bharat ?gas`),
	// Broadband
	b("act_fibernet", "ACT Fibernet", "broadband", `act ?fibernet|actcorp|\bact broadband`),
	b("airtel_broadband", "Airtel broadband", "broadband", `airtel (?:xstream|broadband|fiber|wi-?fi)`),
	b("jiofiber", "JioFiber", "broadband", `jio ?(?:air)?fiber`),
	b("hathway", "Hathway", "broadband", `\bhathway\b`),
	b("excitel", "Excitel", "broadband", `\bexcitel\b`),
	b("tata_play_fiber", "Tata Play Fiber", "broadband", `tata ?play ?fiber`),
	b("spectra", "Spectra", "broadband", `\bspectra\b`),
	// Postpaid mobile
	b("airtel_postpaid", "Airtel postpaid", "mobile", `airtel (?:postpaid|black)`),
	b("jio_postpaid", "Jio postpaid", "mobile", `jio ?postpaid`),
	b("vi_postpaid", "Vi postpaid", "mobile", `\bvi postpaid|vodafone ?idea`),
	// Water
	b("djb", "Delhi Jal Board", "water", `delhi jal board|\bdjb\b`),
	b("bwssb", "BWSSB", "water", `\bbwssb\b`),
	// Society apps
	b("mygate", "MyGate", "maintenance", `\bmygate\b`),
	b("nobrokerhood", "NoBrokerHood", "maintenance", `nobroker ?hood`),
	b("apnacomplex", "ApnaComplex", "maintenance", `apna ?complex`),
	b("adda", "ADDA", "maintenance", `\badda\b`),
	// Generic: the bill names its kind but not a biller we know.
	b("electricity", "Electricity", "electricity", `electricity (?:bill|charges|dues)|power bill|energy bill`),
	b("gas", "Gas", "gas", `\bgas bill\b|piped gas`),
	b("broadband", "Broadband", "broadband", `(?:broadband|internet|fibre|fiber|wifi|wi-fi) bill`),
	b("mobile", "Postpaid mobile", "mobile", `postpaid bill|mobile bill`),
	b("water", "Water", "water", `water (?:bill|charges|tax)`),
	b("maintenance", "Society maintenance", "maintenance", `(?:society |apartment )?maintenance (?:bill|charges|dues|due|amount|invoice)`),
	b("rent", "Rent", "rent", `\brent (?:is )?due|\brent reminder|\bmonthly rent\b|\brent for\b`),
}

// insurers name the issuer of a policy notice when the sender does not.
var insurers = []struct {
	key string
	re  *regexp.Regexp
}{
	{"lic", regexp.MustCompile(`(?i)\blic\b|life insurance corporation`)},
	{"hdfc_life", regexp.MustCompile(`(?i)hdfc ?life`)},
	{"hdfc_ergo", regexp.MustCompile(`(?i)hdfc ?ergo`)},
	{"icici_pru", regexp.MustCompile(`(?i)icici ?pru`)},
	{"icici_lombard", regexp.MustCompile(`(?i)icici ?lombard`)},
	{"sbi_life", regexp.MustCompile(`(?i)sbi ?life`)},
	{"sbi_general", regexp.MustCompile(`(?i)sbi ?general`)},
	{"max_life", regexp.MustCompile(`(?i)max ?life|axis max`)},
	{"star_health", regexp.MustCompile(`(?i)star ?health`)},
	{"care_health", regexp.MustCompile(`(?i)care ?health|religare`)},
	{"niva_bupa", regexp.MustCompile(`(?i)niva ?bupa|max ?bupa`)},
	{"bajaj_allianz", regexp.MustCompile(`(?i)bajaj ?allianz|bajaj ?general`)},
	{"tata_aig", regexp.MustCompile(`(?i)tata ?aig`)},
	{"tata_aia", regexp.MustCompile(`(?i)tata ?aia`)},
	{"acko", regexp.MustCompile(`(?i)\backo\b`)},
	{"digit", regexp.MustCompile(`(?i)go ?digit|digit insurance`)},
	{"new_india", regexp.MustCompile(`(?i)new india assurance`)},
	{"aditya_birla", regexp.MustCompile(`(?i)aditya ?birla`)},
	{"kotak_life", regexp.MustCompile(`(?i)kotak ?life`)},
	{"pnb_metlife", regexp.MustCompile(`(?i)pnb ?metlife`)},
}

var (
	// Card statements and dues are cardstmt's (C4); payments made are receipts, not notices.
	cardRe    = regexp.MustCompile(`(?i)credit ?card|card (?:ending|no\.?|number|xx)|\bmin(?:imum)?\.? (?:amount )?due\b|total amount due on your card|\bcard statement`)
	receiptRe = regexp.MustCompile(`(?i)(?:payment|amount) (?:of .{0,30})?(?:has been |is |was )?(?:received|successful|credited)|thank(?:s| you) for (?:your |the )?payment|successfully paid|payment confirmation|paid successfully|receipt for your payment|transaction (?:is )?successful`)
	billRe    = regexp.MustCompile(`(?i)\bbill\b|amount due|due date|\bdue on\b|payable|outstanding|pay by|last date|\bdues?\b|invoice`)
	dueWordRe = regexp.MustCompile(`(?i)\bdue\b|payable|last date|pay by|pay before|renew|expir|matur|valid (?:till|upto|up to)|lapse|grace period|will be (?:debited|presented|processed)|before\b`)

	fdRe         = regexp.MustCompile(`(?i)fixed deposit|\bfd\b|term deposit|recurring deposit|\brd\b`)
	maturRe      = regexp.MustCompile(`(?i)matur`)
	vehicleRe    = regexp.MustCompile(`(?i)\bmotor\b|\bcar\b|\bbike\b|two[- ]?wheeler|four[- ]?wheeler|\bvehicle\b|private car`)
	policyRe     = regexp.MustCompile(`(?i)polic(?:y|ies)|insurance|\bcover\b`)
	premiumRe    = regexp.MustCompile(`(?i)\bpremium\b`)
	renewRe      = regexp.MustCompile(`(?i)renew|expir|lapse`)
	renewalRe    = regexp.MustCompile(`(?i)renew|expir`)
	premiumDueRe = regexp.MustCompile(`(?i)premium (?:is )?(?:due|payable)`)
	propTaxRe    = regexp.MustCompile(`(?i)property tax`)
	pucRe        = regexp.MustCompile(`(?i)\bpuc\b|pollution under control`)
	feeRe        = regexp.MustCompile(`(?i)(?:school|college|tuition|admission|exam(?:ination)?|term|semester|hostel|university|course|bus|transport) ?fees?\b`)
	sipRe        = regexp.MustCompile(`(?i)\bsip\b|systematic investment`)
	sipDoneRe    = regexp.MustCompile(`(?i)has been (?:processed|successful|registered)|processed successfully|units (?:have been )?allotted|was successful`)

	premiumFreqRe = regexp.MustCompile(`(?i)\b(monthly|quarterly|half[- ]?yearly|annual|yearly)\b (?:mode |renewal )?premium|premium (?:mode|frequency)\s*:?\s*(monthly|quarterly|half[- ]?yearly|annual|yearly)`)

	refRe = regexp.MustCompile(`(?i)\b(?:consumer|ca|customer|account|a/c|acct|policy|folio|fd|deposit|connection|bp|service|contract|subscriber|relationship|membership|flat|unit|student|roll|enrol(?:l)?ment|registration|vehicle|reg(?:istration)?)\.?\s*(?:no\.?|number|num|#|id|code)?\s*[:.\-]?\s*(?:xx|\*+)?[a-z]{0,4}[\-/]?\d*?(\d{4})\b`)
)

var amountLabels = []string{
	`total amount due`, `amount due`, `total due`, `bill amount`, `amount payable`, `total payable`, `net payable`, `payable amount`,
	`net amount payable`, `current bill`, `due amount`, `outstanding amount`, `amount outstanding`, `premium amount`, `renewal premium`,
	`premium due`, `premium of`, `premium`, `maturity amount`, `maturity value`, `instal?ment amount`, `sip amount`, `sip of`,
	`fee amount`, `fees? of`, `amount of`, `bill of`, `rent of`, `maintenance of`, `tax amount`, `amount`,
}

var amountRes = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(amountLabels))
	for i, l := range amountLabels {
		out[i] = regexp.MustCompile(`(?i)\b` + strings.ReplaceAll(l, " ", `\s+`) +
			`\b[^0-9₹\n]{0,25}?(?:₹|rs\.?|inr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	}
	return out
}()

// "Rs 2,340 is due", "₹12,000 due on": an amount just before the due word.
var amountBeforeDue = regexp.MustCompile(`(?i)(?:₹|rs\.?|inr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)\s*(?:/-)?\s*(?:is |will be |are )?(?:due|payable|pending|outstanding)`)

// dateLabels, most specific first; the first label followed by a date wins.
var dateLabels = []string{
	`due date`, `payment due date`, `due on`, `due by`, `payable (?:on or )?(?:by|before|on)`, `pay (?:on or )?(?:by|before)`,
	`last date(?: (?:for|of|to) (?:payment|pay|paying|submission|renewal))?(?: is)?`, `renewal date`, `renewal due(?: on)?`,
	`(?:due|up) for renewal(?: on)?`, `renew(?:s|ed)? (?:on|by|before)`, `expir(?:y|es|ing|ed)?(?: date)?(?: on| is)?`,
	`valid (?:till|upto|up to|until)`, `matur(?:ity date|es on|ing on|e on|ity on|es|ity)`, `will be (?:debited|presented|processed)(?: on)?`,
	`next (?:sip|instal?ment|due) (?:date|on)`, `sip date`, `instal?ment date`, `lapse(?:s)? on`, `on or before`, `before`, `by`, `on`,
}

var dateLabelRes = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(dateLabels))
	for i, l := range dateLabels {
		out[i] = regexp.MustCompile(`(?i)\b` + strings.ReplaceAll(l, " ", `\s+`) + `\b\s*[:\-]?\s*(?:is\s+)?(?:the\s+)?`)
	}
	return out
}()

var months = map[string]time.Month{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9,
	"sept": 9, "oct": 10, "nov": 11, "dec": 12}

var (
	dateNum   = regexp.MustCompile(`^(\d{1,2})[-/.](\d{1,2})[-/.](\d{4}|\d{2})\b`)
	dateISO   = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})\b`)
	dateDMonY = regexp.MustCompile(`(?i)^(\d{1,2})(?:st|nd|rd|th)?[\s\-/.]*([a-z]{3,9})\.?[\s\-/.,']*(\d{4}|\d{2})\b`)
	dateMonDY = regexp.MustCompile(`(?i)^([a-z]{3,9})\.?\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(\d{4})\b`)
)

func year(s string) int {
	y, _ := strconv.Atoi(s)
	if y < 100 {
		y += 2000
	}
	return y
}

func mkDate(y int, m time.Month, d int) (time.Time, bool) {
	if m < 1 || m > 12 || d < 1 || d > 31 || y < 2000 || y > 2100 {
		return time.Time{}, false
	}
	t := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if t.Day() != d {
		return time.Time{}, false
	}
	return t, true
}

func month(s string) (time.Month, bool) {
	s = strings.ToLower(s)
	if m, ok := months[s]; ok {
		return m, true
	}
	if len(s) >= 3 {
		if m, ok := months[s[:3]]; ok && strings.HasPrefix(strings.ToLower(time.Month(m).String()), s) {
			return m, true
		}
	}
	return 0, false
}

// ParseDate reads a date at the start of s (Indian order: day before month).
func ParseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if m := dateISO.FindStringSubmatch(s); m != nil {
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		return mkDate(year(m[1]), time.Month(mo), d)
	}
	if m := dateNum.FindStringSubmatch(s); m != nil {
		d, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		return mkDate(year(m[3]), time.Month(mo), d)
	}
	if m := dateDMonY.FindStringSubmatch(s); m != nil {
		if mo, ok := month(m[2]); ok {
			d, _ := strconv.Atoi(m[1])
			return mkDate(year(m[3]), mo, d)
		}
	}
	if m := dateMonDY.FindStringSubmatch(s); m != nil {
		if mo, ok := month(m[1]); ok {
			d, _ := strconv.Atoi(m[2])
			return mkDate(year(m[3]), mo, d)
		}
	}
	return time.Time{}, false
}

// dueDate is the date the first matching label names, no earlier than a week before sent and no
// later than two years after it (a bill date or a policy start date is not the due date).
func dueDate(text string, sent time.Time) *time.Time {
	lo, hi := sent.AddDate(0, 0, -7), sent.AddDate(2, 0, 0)
	for _, re := range dateLabelRes {
		for _, loc := range re.FindAllStringIndex(text, -1) {
			if t, ok := ParseDate(text[loc[1]:]); ok && !t.Before(lo) && !t.After(hi) {
				return &t
			}
		}
	}
	return nil
}

func amount(text string) int64 {
	if m := amountBeforeDue.FindStringSubmatch(text); m != nil {
		if p, err := money.ParsePaise(m[1]); err == nil && p > 0 {
			return p
		}
	}
	for _, re := range amountRes {
		if m := re.FindStringSubmatch(text); m != nil {
			if p, err := money.ParsePaise(m[1]); err == nil && p > 0 {
				return p
			}
		}
	}
	return 0
}

func accountRef(text string) string {
	if m := refRe.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

// issuer names who sent a deadline notice: a known insurer, else the sender.
func issuer(from, text string) string {
	for _, in := range insurers {
		if in.re.MatchString(from) || in.re.MatchString(text) {
			return in.key
		}
	}
	return senderKey(from)
}

var suffixes = map[string]bool{"com": true, "in": true, "co": true, "net": true, "org": true, "gov": true, "edu": true, "ac": true,
	"nic": true, "info": true, "io": true, "biz": true, "res": true, "": true}

// senderKey: "VM-TATAPW" → "tatapw"; "Alerts <alerts@hdfcbank.net>" → "hdfcbank".
func senderKey(from string) string {
	if i := strings.LastIndex(from, "@"); i >= 0 {
		dom := strings.ToLower(strings.Trim(from[i+1:], "<> "))
		if j := strings.IndexAny(dom, "> "); j >= 0 {
			dom = dom[:j]
		}
		parts := strings.Split(dom, ".")
		for k := len(parts) - 1; k >= 0; k-- {
			if !suffixes[parts[k]] {
				return parts[k]
			}
		}
		return ""
	}
	f := strings.ToLower(strings.TrimSpace(from))
	if i := strings.LastIndex(f, "-"); i >= 0 && i < len(f)-1 {
		f = f[i+1:]
	}
	f = strings.TrimSuffix(strings.TrimSuffix(f, "-s"), "-t")
	var sb strings.Builder
	for _, r := range f {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

var kindNames = map[string]string{"insurance_renewal": "Policy renewal", "insurance_premium": "Insurance premium",
	"fd_maturity": "FD maturity", "sip": "SIP", "property_tax": "Property tax", "vehicle_insurance": "Vehicle insurance",
	"puc": "PUC certificate", "fee": "Fee payment"}

var issuerNames = map[string]string{"lic": "LIC", "hdfc_life": "HDFC Life", "hdfc_ergo": "HDFC Ergo", "icici_pru": "ICICI Pru",
	"icici_lombard": "ICICI Lombard", "sbi_life": "SBI Life", "sbi_general": "SBI General", "max_life": "Max Life",
	"star_health": "Star Health", "care_health": "Care Health", "niva_bupa": "Niva Bupa", "bajaj_allianz": "Bajaj Allianz",
	"tata_aig": "Tata AIG", "tata_aia": "Tata AIA", "acko": "Acko", "digit": "Digit", "new_india": "New India Assurance",
	"aditya_birla": "Aditya Birla", "kotak_life": "Kotak Life", "pnb_metlife": "PNB MetLife"}

func issuerName(key string) string {
	if n, ok := issuerNames[key]; ok {
		return n
	}
	if key == "" {
		return ""
	}
	if len(key) <= 5 {
		return strings.ToUpper(key)
	}
	return strings.ToUpper(key[:1]) + key[1:]
}

// Read reads one email (from: its sender; text: subject and body) or SMS (from: the sender ID).
// ok is false when it is no bill or deadline notice, or names neither an amount nor a due date.
func Read(from, text string, sent time.Time) (Notice, bool) {
	all := from + "\n" + text
	if cardRe.MatchString(text) || receiptRe.MatchString(text) {
		return Notice{}, false
	}
	due := dueDate(text, sent)
	amt := amount(text)
	ref := accountRef(text)

	if n, ok := readDeadline(from, text, due, amt, ref); ok {
		return n, true
	}
	if !billRe.MatchString(text) {
		return Notice{}, false
	}
	for _, bl := range billers {
		if !bl.re.MatchString(all) {
			continue
		}
		if amt == 0 && due == nil {
			return Notice{}, false
		}
		label := bl.name + " bill"
		if bl.key != bl.kind && bl.kind != "maintenance" && bl.kind != "rent" {
			label = bl.name + " " + strings.ReplaceAll(bl.kind, "_", " ") + " bill"
		}
		if bl.key == bl.kind {
			if bl.kind == "rent" {
				label = "Rent"
			} else if s := senderKey(from); s != "" && s != "gmail" {
				// A biller we don't know: keyed by its sender, so two of them stay apart.
				label = bl.name + " bill (" + issuerName(s) + ")"
				return Notice{What: "bill", Kind: bl.kind, Key: bl.kind + ":" + s, AccountRef: ref, Label: label,
					AmountPaise: amt, DueOn: due, Cadence: "monthly"}, true
			}
		}
		return Notice{What: "bill", Kind: bl.kind, Key: bl.key, AccountRef: ref, Label: label, AmountPaise: amt, DueOn: due,
			Cadence: "monthly"}, true
	}
	return Notice{}, false
}

func readDeadline(from, text string, due *time.Time, amt int64, ref string) (Notice, bool) {
	if due == nil || !dueWordRe.MatchString(text) {
		// A deadline is a date: without one there is nothing to put on the calendar.
		return Notice{}, false
	}
	var kind, rec string
	switch {
	case fdRe.MatchString(text) && maturRe.MatchString(text):
		kind, rec = "fd_maturity", "none"
	case propTaxRe.MatchString(text):
		kind, rec = "property_tax", "yearly"
	case pucRe.MatchString(text):
		kind, rec = "puc", "none"
	case policyRe.MatchString(text) && vehicleRe.MatchString(text) && (renewRe.MatchString(text) || premiumRe.MatchString(text)):
		kind, rec = "vehicle_insurance", "yearly"
	case policyRe.MatchString(text) && renewalRe.MatchString(text) && !premiumDueRe.MatchString(text):
		kind, rec = "insurance_renewal", "yearly"
	case premiumRe.MatchString(text) && policyRe.MatchString(text):
		kind, rec = "insurance_premium", "yearly"
		if m := premiumFreqRe.FindStringSubmatch(text); m != nil {
			f := strings.ToLower(m[1] + m[2])
			switch {
			case f == "monthly":
				rec = "monthly"
			case f == "quarterly":
				rec = "quarterly"
			case strings.HasPrefix(f, "half"):
				rec = "half_yearly"
			}
		}
	case policyRe.MatchString(text) && renewRe.MatchString(text):
		kind, rec = "insurance_renewal", "yearly"
	case feeRe.MatchString(text):
		kind, rec = "fee", "none"
	case sipRe.MatchString(text):
		// SIPs are followed by package invtrack (instalments paid, failed or missed), not the calendar.
		return Notice{}, false
	default:
		return Notice{}, false
	}
	is := issuer(from, text)
	label := kindNames[kind]
	if n := issuerName(is); n != "" {
		label = n + " " + strings.ToLower(label[:1]) + label[1:]
		if kind == "fd_maturity" || kind == "sip" || kind == "puc" {
			label = n + " " + label
		}
	}
	return Notice{What: "deadline", Kind: kind, Key: kind + ":" + is, AccountRef: ref, Label: label, AmountPaise: amt, DueOn: due,
		Recurrence: rec}, true
}

// PaidBiller names the known biller a payment went to ("UPI/BESCOM BILLPAY" → bescom); generic
// kinds never match a payment (too loose).
func PaidBiller(text string) (key, name, kind string, ok bool) {
	for _, bl := range billers {
		if bl.key == bl.kind {
			continue
		}
		if bl.re.MatchString(text) {
			return bl.key, bl.name, bl.kind, true
		}
	}
	return "", "", "", false
}
