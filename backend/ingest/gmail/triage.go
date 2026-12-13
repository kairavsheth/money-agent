package gmail

import (
	"context"
	"net/mail"
	"regexp"
	"slices"
	"strings"

	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
)

// Verdict is the triage's answer for one message.
type Verdict struct {
	Keep bool
	// Kind: "alert" (a bank, card or wallet transaction alert: the P2 parsers read it) or "other"
	// (orders, bookings, bills, subscriptions, refunds, broker and fund mail).
	Kind string
	Why  string // for logs and tests
}

// TriageItem is all the model sees of a message: the sender and the redacted subject.
type TriageItem struct {
	From    string
	Subject string
}

// Triager decides the messages the rules leave open, in one call per batch (the email_triage task).
// It returns one verdict per item, in order.
type Triager interface {
	Triage(ctx context.Context, householdID int64, items []TriageItem) ([]Verdict, error)
}

// Rules are the household's always/never senders and the senders its account registry knows.
type Rules struct {
	Always, Never []string // addresses or domains
	Registry      []string // account_registry.sender_ids (addresses, domains or SMS ids)
}

// Matches reports whether addr is pattern, or is at pattern's domain or a subdomain of it.
func Matches(pattern, addr string) bool {
	pattern = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(pattern), "@"))
	addr = strings.ToLower(addr)
	if pattern == "" || addr == "" {
		return false
	}
	if strings.Contains(pattern, "@") {
		return addr == pattern
	}
	domain := addr[strings.LastIndex(addr, "@")+1:]
	return domain == pattern || strings.HasSuffix(domain, "."+pattern)
}

func anyMatch(list []string, addr string) bool {
	return slices.ContainsFunc(list, func(p string) bool { return Matches(p, addr) })
}

// Address pulls the bare address out of a From or To header.
func Address(h string) string {
	if a, err := mail.ParseAddress(h); err == nil {
		return strings.ToLower(a.Address)
	}
	if i, j := strings.LastIndex(h, "<"), strings.LastIndex(h, ">"); i >= 0 && j > i {
		return strings.ToLower(strings.TrimSpace(h[i+1 : j]))
	}
	return strings.ToLower(strings.TrimSpace(h))
}

// Addresses pulls every address out of To/Cc-style headers.
func Addresses(headers []string) []string {
	var out []string
	for _, h := range headers {
		if list, err := mail.ParseAddressList(h); err == nil {
			for _, a := range list {
				out = append(out, strings.ToLower(a.Address))
			}
			continue
		}
		for _, part := range strings.Split(h, ",") {
			if a := Address(part); strings.Contains(a, "@") {
				out = append(out, a)
			}
		}
	}
	return out
}

// skipLabels: mail that is never money mail of the household's (unless a sender rule says always).
var skipLabels = []string{"SPAM", "TRASH", "DRAFT", "SENT", "CHAT", "CATEGORY_SOCIAL", "CATEGORY_FORUMS"}

// alertWords: a transaction on one of the household's accounts.
var alertWords = regexp.MustCompile(`(?i)\b(debited|credited|debit|credit alert|transaction|txn|spent|withdrawn|withdrawal|upi|neft|imps|rtgs|a/c|card ending|account ending|e-?mandate|auto-?debit|autopay|standing instruction)\b`)

// moneyWords: other mail about money: what was bought, booked, billed, paid, refunded, invested or taxed.
var moneyWords = regexp.MustCompile(`(?i)(statement|invoice|receipt|\border\b|ordered|booking|booked|e-?ticket|\bpnr\b|itinerary|reservation|\bbill\b|billing|payment|\bpaid\b|refund|cancell?ation|subscription|renewal|renewed|free trial|trial (?:ends|ending|expires)|price (?:change|increase)|autopay|mandate|premium|policy|contract note|\bcas\b|dividend|redemption|allotment|allotted|\bipo\b|\basba\b|\bsip\b|mutual fund|\bitr\b|26as|\bais\b|tax|\bemi\b|loan|due date|amount due|outstanding|cashback|reimburs|purchase|fare|recharge|wallet|settlement|payout|funds? (added|withdraw)|trade confirmation|shipped|dispatched|delivered|warranty|return (?:request|window|pickup)|\breturned\b|\bclaim (?:no|number|id|ref|status|settle|approv|regist|intimat|reject|repudiat|query|request|acknowledg)|\bclaim (?:has been|is|was)\b|cashless|pre-?auth|mediclaim|hospitali[sz]ation)`)

// financeDomains: senders whose mail is money mail unless it is plainly marketing (then the model
// decides). Banks, card issuers, brokers, registrars, depositories, payment apps.
var financeDomains = []string{
	"hdfcbank.com", "hdfcbank.net", "icicibank.com", "sbi.co.in", "onlinesbi.com", "sbicard.com", "axisbank.com",
	"kotak.com", "yesbank.in", "indusind.com", "idfcfirstbank.com", "federalbank.co.in", "aubank.in", "rblbank.com",
	"bankofbaroda.com", "bankofbaroda.co.in", "pnb.co.in", "canarabank.com", "unionbankofindia.co.in", "sc.com",
	"citi.com", "americanexpress.com", "aexp.com", "hsbc.co.in", "dbs.com", "bandhanbank.com", "equitasbank.com",
	"zerodha.com", "zerodha.net", "groww.in", "upstox.com", "angelone.in", "icicidirect.com", "hdfcsec.com",
	"kotaksecurities.com", "camsonline.com", "kfintech.com", "cdslindia.com", "cdslstatement.com", "nsdl.co.in",
	"nsdl.com", "nse.co.in", "nseindia.com", "bseindia.com", "mfcentral.com", "paytm.com", "phonepe.com",
	"razorpay.com", "cred.club", "amazonpay.in", "incometax.gov.in", "tdscpc.gov.in", "linkintime.co.in", "mufg.com", "bigshareonline.com",
	"purvashare.com", "skylinerta.com", "epfindia.gov.in", "npscra.nsdl.co.in",
}

// freeMail: personal senders. Without money words in the subject their mail is skipped unread.
var freeMail = []string{"gmail.com", "googlemail.com", "yahoo.com", "yahoo.co.in", "outlook.com", "hotmail.com",
	"live.com", "icloud.com", "me.com", "rediffmail.com", "protonmail.com", "proton.me"}

func kindOf(subject string) string {
	if alertWords.MatchString(subject) {
		return "alert"
	}
	return "other"
}

// FirstPass decides what it can from the headers and the rules alone. decided is false when the
// message needs the model.
func FirstPass(h Header, r Rules) (v Verdict, decided bool) {
	from := Address(h.From)
	subject := h.Subject
	switch {
	case anyMatch(r.Never, from):
		return Verdict{Why: "never rule"}, true
	case anyMatch(r.Always, from):
		return Verdict{Keep: true, Kind: kindOf(subject), Why: "always rule"}, true
	}
	for _, l := range h.Labels {
		if slices.Contains(skipLabels, l) {
			return Verdict{Why: "label " + l}, true
		}
	}
	if h.SizeBytes > email.MaxSize {
		return Verdict{Why: "too large"}, true
	}
	if anyMatch(r.Registry, from) {
		return Verdict{Keep: true, Kind: kindOf(subject), Why: "registry sender"}, true
	}
	promo := slices.Contains(h.Labels, "CATEGORY_PROMOTIONS")
	finance := anyMatch(financeDomains, from)
	switch {
	case alertWords.MatchString(subject) && (finance || !promo):
		return Verdict{Keep: true, Kind: "alert", Why: "alert words"}, true
	case promo && !finance:
		return Verdict{Why: "promotions"}, true
	case moneyWords.MatchString(subject) && !promo:
		return Verdict{Keep: true, Kind: "other", Why: "money words"}, true
	case anyMatch(freeMail, from):
		return Verdict{Why: "personal sender"}, true
	}
	return Verdict{}, false
}

// RedactedItem is what the model may see of a header.
func RedactedItem(h Header) TriageItem {
	from := h.From
	if a, err := mail.ParseAddress(h.From); err == nil {
		from = strings.TrimSpace(a.Name + " <" + a.Address + ">")
	}
	return TriageItem{From: ingest.Redact(from), Subject: ingest.Redact(h.Subject)}
}
