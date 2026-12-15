// Package docread reads the PDFs institutions email that are not bank or card statements, contract
// notes or a CAS (those have their own importers): invoices and receipts, tickets, insurance
// policies, dividend and TDS papers, tax notices, and the securities market's reports (exchange
// trade confirmations and funds/securities balances, broker ledgers, margin and holding
// statements). Kairav, 2026-12-15: "an invoice from amazon should be read and context should be
// added to txn".
//
// Each file is first named (Classify): by the sender, subject and file name in code, and only when
// those don't settle it by a cheap model on the redacted first page (task pdf_classify). The kinds
// that feed something are then read (task pdf_extract, Claude Haiku first): every amount, date and
// reference the model returns must be written in the text (the router's literal checks), amounts
// become paise in code, and each kind has its own sums to agree. What is read goes where the same
// fact from any other source goes: an invoice becomes evidence and context on the payment it
// matches, a broker's closing balance checks the broker funds account, a dividend joins the
// dividend tracker, a policy's end date a renewal deadline, exchange trades a contract-note check.
//
// The model sees text redacted like an email's (account and card numbers cut to the last 4, OTPs
// and balances removed), except a broker ledger or balance report: it is a statement, so its
// balances stay (Kairav 2026-12-15: balances may be shown to the reader for statements only).
package docread

import "strings"

// Kinds of documents.
const (
	Invoice       = "invoice"         // a tax invoice or bill of purchase
	Receipt       = "receipt"         // a payment receipt, premium receipt, transfer advice
	Ticket        = "ticket"          // a flight, train, bus or event booking, boarding pass
	UtilityBill   = "utility_bill"    // electricity, gas, phone or similar bill, or a payment reminder
	Policy        = "policy"          // an insurance policy schedule, renewal or maturity letter
	FDAdvice      = "fd_advice"       // a fixed deposit opening or renewal advice
	Dividend      = "dividend"        // a dividend payment intimation
	TDSCert       = "tds_certificate" // Form 16A, a TDS or tax certificate
	TaxNotice     = "tax_notice"      // an income tax intimation, ITR acknowledgement
	Trades        = "trades"          // an exchange's "trades executed" confirmation
	BalanceReport = "balance_report"  // an exchange's funds / securities balance report
	BrokerLedger  = "broker_ledger"   // a broker's statement of funds, SOA, settlement or retention statement
	Holdings      = "holdings"        // a holding, demat transaction or securities statement
	Margin        = "margin"          // a margin statement
	IPOAllotment  = "ipo_allotment"   // an exchange's public issue allotment information
	Claim         = "claim"           // an insurance claim letter
	Corporate     = "corporate"       // AGM, annual report, chairman's statement, e-voting notice
	Other         = "other"
)

// All is every kind, in the order the classifier prompt lists them.
var All = []string{Invoice, Receipt, Ticket, UtilityBill, Policy, FDAdvice, Dividend, TDSCert, TaxNotice, Trades,
	BalanceReport, BrokerLedger, Holdings, Margin, IPOAllotment, Claim, Corporate, Other}

// Group is what reading a kind is for.
const (
	GroupPurchase = "purchase" // seller, total, items, how paid: context on the payment
	GroupFunds    = "funds"    // the client's money with the broker on a date
	GroupTrades   = "trades"   // trades the exchange says were executed
	GroupDividend = "dividend"
	GroupPolicy   = "policy"
	GroupBill     = "bill"
	GroupTax      = "tax" // kept for the CA: who deducted or assessed what, for which year
	GroupNone     = ""    // named and kept; nothing to read yet
)

// GroupOf says how a kind is read.
func GroupOf(kind string) string {
	switch kind {
	case Invoice, Receipt, Ticket:
		return GroupPurchase
	case BalanceReport, BrokerLedger:
		return GroupFunds
	case Trades:
		return GroupTrades
	case Dividend:
		return GroupDividend
	case Policy, FDAdvice:
		return GroupPolicy
	case UtilityBill:
		return GroupBill
	case TDSCert, TaxNotice:
		return GroupTax
	}
	return GroupNone
}

// Statement reports whether the group's document is a statement, whose balances the reader may see.
func Statement(group string) bool { return group == GroupFunds }

// Valid reports whether kind is one of All.
func Valid(kind string) bool {
	for _, k := range All {
		if k == kind {
			return true
		}
	}
	return false
}

// Label is how a kind is named to people ("an invoice").
func Label(kind string) string {
	switch kind {
	case Invoice:
		return "invoice"
	case Receipt:
		return "receipt"
	case Ticket:
		return "ticket"
	case UtilityBill:
		return "bill"
	case Policy:
		return "insurance policy"
	case FDAdvice:
		return "fixed deposit advice"
	case Dividend:
		return "dividend intimation"
	case TDSCert:
		return "TDS certificate"
	case TaxNotice:
		return "tax notice"
	case Trades:
		return "exchange trade confirmation"
	case BalanceReport:
		return "exchange balance report"
	case BrokerLedger:
		return "broker funds statement"
	case Holdings:
		return "holding statement"
	case Margin:
		return "margin statement"
	case IPOAllotment:
		return "IPO allotment"
	case Claim:
		return "insurance claim letter"
	case Corporate:
		return "company announcement"
	}
	return "document"
}

// FirstPage is the text of the first page of pdftotext's output (pages end with a form feed),
// cut to max bytes.
func FirstPage(text string, max int) string {
	if i := strings.IndexByte(text, '\f'); i >= 0 {
		text = text[:i]
	}
	return clip(text, max)
}

// clip cuts s to at most max bytes on a rune boundary.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8Start(s[max]) {
		max--
	}
	return s[:max]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// HeadTail keeps the start and the end of a long text (a ledger's opening lines and its closing
// balance), at most max bytes in all.
func HeadTail(text string, max int) string {
	if len(text) <= max {
		return text
	}
	head := clip(text, max*2/3)
	tail := text[len(text)-(max-len(head)):]
	for len(tail) > 0 && !utf8Start(tail[0]) {
		tail = tail[1:]
	}
	return head + "\n[...]\n" + tail
}
