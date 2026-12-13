package medical

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Events a claim message can say (medical_claim_event.event).
const (
	EvFiled    = "filed"
	EvQuery    = "query"
	EvApproved = "approved"
	EvSettled  = "settled"
	EvRejected = "rejected"
	EvCashless = "cashless"
)

// Notice is what one insurer or TPA message says about a health-insurance claim.
type Notice struct {
	Ref           string // claim number: upper case letters and digits
	Event         string
	Insurer       string // as named in the message or by the sender
	Patient       string
	Hospital      string
	Cashless      bool
	Reimbursement bool
	ClaimedPaise  int64
	ApprovedPaise int64
	SettledPaise  int64
	On            time.Time
}

// payers: health insurers and TPAs, by the words they sign with or the sender's domain.
var payers = []struct {
	name string
	re   *regexp.Regexp
}{
	{"Star Health", regexp.MustCompile(`(?i)star ?health|starhealth\.in`)},
	{"Care Health", regexp.MustCompile(`(?i)care ?health|religare|careinsurance\.com`)},
	{"Niva Bupa", regexp.MustCompile(`(?i)niva ?bupa|max ?bupa|nivabupa\.com`)},
	{"HDFC ERGO", regexp.MustCompile(`(?i)hdfc ?ergo|hdfcergo\.com`)},
	{"ICICI Lombard", regexp.MustCompile(`(?i)icici ?lombard|icicilombard\.com`)},
	{"Bajaj Allianz", regexp.MustCompile(`(?i)bajaj ?allianz|bajaj ?general|bajajallianz\.co\.in`)},
	{"Tata AIG", regexp.MustCompile(`(?i)tata ?aig|tataaig\.com`)},
	{"Aditya Birla Health", regexp.MustCompile(`(?i)aditya ?birla|adityabirlacapital\.com`)},
	{"ManipalCigna", regexp.MustCompile(`(?i)manipal ?cigna|manipalcigna\.com`)},
	{"SBI General", regexp.MustCompile(`(?i)sbi ?general|sbigeneral\.in`)},
	{"New India Assurance", regexp.MustCompile(`(?i)new india assurance|newindia\.co\.in`)},
	{"United India", regexp.MustCompile(`(?i)united india insurance|uiic\.co\.in`)},
	{"National Insurance", regexp.MustCompile(`(?i)national insurance|nic\.co\.in`)},
	{"Oriental Insurance", regexp.MustCompile(`(?i)oriental insurance|orientalinsurance\.org\.in`)},
	{"Acko", regexp.MustCompile(`(?i)\backo\b`)},
	{"Digit", regexp.MustCompile(`(?i)go ?digit|digit insurance|godigit\.com`)},
	{"Medi Assist", regexp.MustCompile(`(?i)medi ?assist|mediassist\.in`)},
	{"Paramount TPA", regexp.MustCompile(`(?i)paramount (?:health|tpa)|paramounttpa\.com`)},
	{"MD India", regexp.MustCompile(`(?i)md ?india|mdindia(?:online)?\.com`)},
	{"FHPL", regexp.MustCompile(`(?i)\bfhpl\b|family health plan|fhpl\.net`)},
	{"Vidal Health", regexp.MustCompile(`(?i)vidal ?health|vidalhealth(?:tpa)?\.com`)},
	{"Heritage Health", regexp.MustCompile(`(?i)heritage health|heritagehealthtpa\.com`)},
	{"Health India TPA", regexp.MustCompile(`(?i)health india (?:tpa|insurance)|healthindiatpa\.com`)},
	{"Raksha TPA", regexp.MustCompile(`(?i)raksha (?:tpa|health)|rakshatpa\.com`)},
	{"Ericson TPA", regexp.MustCompile(`(?i)ericson (?:tpa|insurance)`)},
	{"Good Health TPA", regexp.MustCompile(`(?i)good health (?:tpa|insurance)`)},
	{"Safeway TPA", regexp.MustCompile(`(?i)safeway (?:tpa|insurance)`)},
}

var (
	claimRe = regexp.MustCompile(`(?i)\bclaims?\b|pre-?auth|preauthori[sz]ation|cashless`)
	// A claim number: "Claim No. CL/2026/123456", "claim number: XX4321", "Claim ID 88231", "claim 9912345 ...".
	refRe = regexp.MustCompile(`(?i)\b(?:claim|pre-?auth(?:ori[sz]ation)?|ccn|al)\s*(?:(?:intimation|request|reference|ref|id|no|number|#)\.?\s*){0,2}[:\-]?\s*(?:is\s+)?([A-Z0-9][A-Z0-9/\-]{2,28}[0-9])\b`)
	// Health words: a motor or travel claim, or a reward "claim your cashback", is not ours.
	healthRe  = regexp.MustCompile(`(?i)health|medi ?claim|hospital|cashless|pre-?auth|patient|hospitali[sz]ation|\btpa\b|discharge|medical|treatment|surgery|reimbursement claim|insured member|floater`)
	motorRe   = regexp.MustCompile(`(?i)\bmotor\b|vehicle|\bcar\b|\bbike\b|two[- ]?wheeler|garage|accident repair|\btravel insurance\b|baggage|flight delay`)
	promoRe   = regexp.MustCompile(`(?i)claim (?:your|now|free|the offer|reward|cashback|voucher|coupon|bonus)|unclaimed|no[- ]claim bonus`)
	rejectRe  = regexp.MustCompile(`(?i)\b(rejected|repudiat\w*|denied|declined|not admissible|inadmissible|not payable)\b`)
	settleRe  = regexp.MustCompile(`(?i)\b(settled|has been paid|have been paid|paid to you|credited|transferred|disbursed|remitted|payment (?:of|for) .{0,30}(?:processed|released|made)|neft|utr)\b`)
	approveRe = regexp.MustCompile(`(?i)\b(approved|sanctioned|authori[sz]ed|admitted for|processed for)\b`)
	queryRe   = regexp.MustCompile(`(?i)\b(query|queries|deficien\w*|additional documents?|pending documents?|documents? (?:required|pending|awaited)|submit the (?:following|below|pending)|shortfall)\b`)
	fileRe    = regexp.MustCompile(`(?i)\b(registered|intimat\w*|received|submitted|initiated|lodged|acknowledg\w*|logged)\b`)
	cashRe    = regexp.MustCompile(`(?i)cashless|pre-?auth|preauthori[sz]ation|final (?:bill )?(?:authori[sz]ation|approval)|network hospital`)
	reimbRe   = regexp.MustCompile(`(?i)reimburs`)
	// "will be credited": approved, not yet paid.
	futureRe = regexp.MustCompile(`(?i)\b(?:will|shall|would) be (?:\w+ )?(?:settled|paid|credited|transferred|disbursed|remitted)\b`)

	amt = `(?:rs\.?|inr|₹)\s*([\d,]+(?:\.\d{1,2})?)`
	// "<word> ... Rs 40,000" or "Rs 40,000 ... <word>", within a few words.
	claimedAmt  = []*regexp.Regexp{regexp.MustCompile(`(?i)(?:claimed amount|amount claimed|claim amount|claimed for|claim (?:of|for))\D{0,25}?` + amt), regexp.MustCompile(`(?i)` + amt + `[^.\d]{0,20}?(?:claimed|has been registered|is registered)`)}
	approvedAmt = []*regexp.Regexp{regexp.MustCompile(`(?i)(?:approved|sanctioned|authori[sz]ed|admissible|payable)\b(?:\s+(?:amount|for|of|is|at|to))*\D{0,15}?` + amt), regexp.MustCompile(`(?i)` + amt + `[^.\d]{0,25}?(?:has been |is |was )?(?:approved|sanctioned|authori[sz]ed)`)}
	settledAmt  = []*regexp.Regexp{regexp.MustCompile(`(?i)(?:settled|paid|credited|transferred|disbursed|remitted)\b(?:\s+(?:amount|for|of|is|with|by))*\D{0,15}?` + amt), regexp.MustCompile(`(?i)` + amt + `[^.\d]{0,30}?(?:has been |is |was )?(?:settled|paid|credited|transferred|disbursed|remitted)`)}

	patientRe  = regexp.MustCompile(`(?:[Pp]atient(?: [Nn]ame)?|[Ii]nsured(?: [Mm]ember| [Pp]erson)?|[Mm]ember [Nn]ame)\s*[:\-]?\s*(?:(?:Mr|Mrs|Ms|Master|Miss|Baby)\.?\s+)?([A-Z][A-Za-z]+(?: [A-Z][A-Za-z]+){0,2})`)
	hospitalRe = regexp.MustCompile(`([A-Z][A-Za-z&.']*(?: [A-Z][A-Za-z&.']*){0,4} (?:Hospitals?|Clinic|Nursing Home|Medical Cent(?:re|er)|Healthcare|Health City|Institute of Medical Sciences|Eye Care|Diagnostics))\b`)
)

// Payer names the insurer or TPA in a message or its sender, or "".
func Payer(from, text string) string {
	for _, p := range payers {
		if p.re.MatchString(from) || p.re.MatchString(text) {
			return p.name
		}
	}
	return ""
}

// Read says whether a message is about a health-insurance claim, and what it says. The text is the
// redacted text (claim numbers of 8 or more digits arrive as XX and their last 4).
func Read(from, text string, sent time.Time) (Notice, bool) {
	var n Notice
	if !claimRe.MatchString(text) || promoRe.MatchString(text) {
		return n, false
	}
	n.Insurer = Payer(from, text)
	health := healthRe.MatchString(text)
	if !health && n.Insurer == "" {
		return n, false
	}
	if motorRe.MatchString(text) && !strings.Contains(strings.ToLower(text), "hospital") {
		return n, false
	}
	m := refRe.FindStringSubmatch(text)
	if m == nil {
		return n, false
	}
	n.Ref = NormRef(m[1])
	if len(n.Ref) < 5 || !strings.ContainsAny(n.Ref, "0123456789") {
		return n, false
	}
	n.Cashless = cashRe.MatchString(text)
	n.Reimbursement = reimbRe.MatchString(text)
	switch {
	case rejectRe.MatchString(text):
		n.Event = EvRejected
	case settleRe.MatchString(futureRe.ReplaceAllString(text, "")) && !n.Cashless:
		n.Event = EvSettled
	case approveRe.MatchString(text):
		n.Event = EvApproved
	case queryRe.MatchString(text):
		n.Event = EvQuery
	case fileRe.MatchString(text):
		n.Event = EvFiled
	case n.Cashless:
		n.Event = EvCashless
	default:
		return n, false
	}
	if n.Insurer == "" && !strings.Contains(strings.ToLower(text), "insur") && !strings.Contains(strings.ToLower(text), "tpa") &&
		!strings.Contains(strings.ToLower(text), "policy") && !strings.Contains(strings.ToLower(text), "mediclaim") {
		return n, false // a hospital's own "claim" chatter without an insurer
	}
	n.ClaimedPaise = firstAmount(claimedAmt, text)
	n.ApprovedPaise = firstAmount(approvedAmt, text)
	if n.Event == EvSettled {
		n.SettledPaise = firstAmount(settledAmt, text)
		if n.SettledPaise == 0 {
			n.SettledPaise = n.ApprovedPaise
		}
	}
	if p := patientRe.FindStringSubmatch(text); p != nil {
		n.Patient = strings.TrimSpace(p[1])
	}
	if h := hospitalRe.FindStringSubmatch(text); h != nil {
		n.Hospital = strings.TrimSpace(h[1])
	}
	n.On = sent
	return n, true
}

// NormRef is a claim number as it is keyed: upper case letters and digits only.
func NormRef(s string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(s) {
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func firstAmount(res []*regexp.Regexp, text string) int64 {
	for _, re := range res {
		if m := re.FindStringSubmatch(text); m != nil {
			if p := paise(m[1]); p > 0 {
				return p
			}
		}
	}
	return 0
}

func paise(s string) int64 {
	s = strings.ReplaceAll(s, ",", "")
	whole, frac, _ := strings.Cut(s, ".")
	r, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0
	}
	p := r * 100
	if frac != "" {
		if len(frac) == 1 {
			frac += "0"
		}
		f, _ := strconv.ParseInt(frac[:2], 10, 64)
		p += f
	}
	return p
}

// hospitalPayRe: a payment at a hospital, clinic or lab (not a pharmacy, rarely claimed alone).
var hospitalPayRe = regexp.MustCompile(`(?i)hospital|clinic|nursing home|medical cent(?:re|er)|healthcare|health city|diagnostic|patholog|imaging|scan cent|surgical|maternity|\beye (?:care|cent)|dental|apollo hosp|fortis|max (?:super|health)|manipal|narayana|medanta|kokilaben|lilavati|hinduja|jaslok|breach candy|aiims|ruby hall|sahyadri|wockhardt|kims|care hospitals|aster|metropolis|thyrocare|dr\.? ?lal|srl`)

// HospitalPayment says whether a payment's words read like a hospital, clinic or lab.
func HospitalPayment(text string) bool { return hospitalPayRe.MatchString(text) }
