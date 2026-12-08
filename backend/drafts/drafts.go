// Package drafts writes the emails behind the agent's money actions: disputing a charge, reporting
// one the member doesn't know, chasing a refund, cancelling a subscription, asking for a statement,
// chasing an order, asking for a return or a warranty repair. Each draft is a template filled with
// facts from the records (no model, nothing invented) plus the steps if the email doesn't work.
//
// Nothing is ever sent from here. The phone opens the draft in its own mail app, where the member
// reads it, edits it and presses send themselves; Gmail access stays read-only.
package drafts

import (
	"fmt"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Kinds of draft.
const (
	DisputeCharge      = "dispute_charge"      // to the merchant: charged twice, overcharged, charged after cancelling
	ReportUnauthorised = "report_unauthorised" // to the bank: a charge the member doesn't know
	CancelSubscription = "cancel_subscription"
	RequestStatement   = "request_statement"
	ChaseOrder         = "chase_order" // paid, never delivered
	ReturnRequest      = "return_request"
	WarrantyClaim      = "warranty_claim"
)

// Why a charge is disputed.
const (
	ChargedTwice       = "charged twice"
	Overcharged        = "overcharged"
	ChargedAfterCancel = "charged after cancelling"
)

// Draft is an email ready to open in the phone's mail app.
type Draft struct {
	Kind    string `json:"kind"`
	Label   string `json:"label"`          // the button: "Email Swiggy"
	To      string `json:"to,omitempty"`   // a reply-able address seen in the household's mail, else empty
	From    string `json:"from,omitempty"` // the mailbox address the merchant or bank already writes to
	Subject string `json:"subject"`
	Body    string `json:"body"`
	// Steps: what to do if the email doesn't work, shown on the card.
	Steps []string `json:"steps,omitempty"`
}

// Facts are what a draft names. Zero values are left out of the text.
type Facts struct {
	Who         string    // merchant, service or bank, as people write it
	AmountPaise int64     // the charge (or the order)
	BackPaise   int64     // what is asked back, when not the whole charge
	On          time.Time // the charge or order date
	Count       int       // charges seen (charged twice)
	Ref         string    // order number or payment reference
	Item        string    // what was bought
	Account     string    // "HDFC Bank card ending 4417"
	Why         string    // ChargedTwice | Overcharged | ChargedAfterCancel
	Until       time.Time // return window or warranty end; statement period end
	Since       time.Time // statement period start
	Signer      string    // the member's name, to sign with
}

func (f Facts) who(or string) string {
	if w := strings.TrimSpace(f.Who); w != "" {
		return w
	}
	return or
}

func money(p int64) string { return splitwise.Rupees(p) }

func day(t time.Time) string { return t.Format("2 January 2006") }

func (f Facts) sign(body string) string {
	s := "\n\nThank you."
	if n := strings.TrimSpace(f.Signer); n != "" {
		s = "\n\nThank you,\n" + n
	}
	return body + s
}

// payment describes the charge: "a payment of ₹499 on 3 December 2026 (reference 1234) from my HDFC Bank card ending 4417".
func (f Facts) payment() string {
	s := "a payment"
	if f.AmountPaise > 0 {
		s += " of " + money(f.AmountPaise)
	}
	if !f.On.IsZero() {
		s += " on " + day(f.On)
	}
	if f.Ref != "" {
		s += " (reference " + f.Ref + ")"
	}
	if f.Account != "" {
		s += " from my " + f.Account
	}
	return s
}

// Write fills the template for kind. ok is false for an unknown kind.
func Write(kind string, f Facts) (Draft, bool) {
	switch kind {
	case DisputeCharge:
		return dispute(f), true
	case ReportUnauthorised:
		return unauthorised(f), true
	case CancelSubscription:
		return cancel(f), true
	case RequestStatement:
		return statement(f), true
	case ChaseOrder:
		return chase(f), true
	case ReturnRequest:
		return returnReq(f), true
	case WarrantyClaim:
		return warranty(f), true
	}
	return Draft{}, false
}

func dispute(f Facts) Draft {
	who := f.who("the merchant")
	back := f.BackPaise
	if back <= 0 {
		back = f.AmountPaise
	}
	ask := "the amount"
	if back > 0 {
		ask = money(back)
	}
	var what, subject string
	switch f.Why {
	case ChargedTwice:
		n := "twice"
		if f.Count > 2 {
			n = fmt.Sprintf("%d times", f.Count)
		}
		what = fmt.Sprintf("I was charged %s for the same purchase: %s. Only one charge is mine.", n, f.payment())
		subject = "Charged " + n + ": please refund the extra charge"
	case Overcharged:
		what = fmt.Sprintf("I was charged more than I should have been: %s. That is %s above what I expected to pay.", f.payment(), ask)
		subject = "Overcharged: please refund " + ask
	case ChargedAfterCancel:
		what = fmt.Sprintf("I cancelled my subscription, but was still charged: %s.", f.payment())
		subject = "Charged after cancelling: please refund " + ask
	default:
		what = fmt.Sprintf("I'd like to dispute %s.", f.payment())
		subject = "Disputed charge: please refund " + ask
	}
	return Draft{Kind: DisputeCharge, Label: "Email " + who, Subject: subject,
		Body: f.sign(fmt.Sprintf("Hello %s,\n\n%s\n\nPlease refund %s to the original payment method and send me the "+
			"refund reference number (ARN or RRN) so I can trace it with my bank.", who, what, ask)),
		Steps: []string{
			"No reply in 7 days: raise a dispute on the charge with your bank (a chargeback for a card, a complaint on the transaction in your UPI app).",
			"I'm watching for the money and will tell you when it's back or late.",
		}}
}

func unauthorised(f Facts) Draft {
	bank := f.who("my bank")
	pay := f.payment()
	return Draft{Kind: ReportUnauthorised, Label: "Email " + bank,
		Subject: "Unauthorised transaction: please block and dispute",
		Body: f.sign(fmt.Sprintf("Dear %s,\n\nI don't recognise %s, and I did not make or authorise it.\n\n"+
			"Please block further use of the card or UPI on this account, raise a dispute for this transaction, "+
			"and credit the amount back as per the RBI's rules on unauthorised electronic transactions. "+
			"Please send me the complaint reference number.", bank, pay)),
		Steps: []string{
			"Call the bank's 24-hour helpline first to block the card or UPI now; this email is your written record.",
			"Report it within 3 days: under RBI rules your loss is then nil if it wasn't your fault.",
			"Also report it at cybercrime.gov.in or on 1930.",
		}}
}

func cancel(f Facts) Draft {
	who := f.who("the service")
	acct := ""
	if f.Account != "" {
		acct = fmt.Sprintf(" It is charged to my %s.", f.Account)
	}
	last := ""
	if f.AmountPaise > 0 && !f.On.IsZero() {
		last = fmt.Sprintf(" The last charge was %s on %s.", money(f.AmountPaise), day(f.On))
	}
	return Draft{Kind: CancelSubscription, Label: "Email " + who, Subject: "Please cancel my subscription",
		Body: f.sign(fmt.Sprintf("Hello %s,\n\nPlease cancel my subscription and stop all future charges, including "+
			"any auto-renewal or e-mandate.%s%s\n\nPlease confirm the cancellation in writing, with the date it takes effect.",
			who, acct, last)),
		Steps: []string{
			"Most services cancel fastest in their own app or website (account, subscription settings).",
			"If an autopay mandate is behind it, also cancel it in your bank's or UPI app.",
			"If it charges again, I'll put a card up to get the money back.",
		}}
}

func statement(f Facts) Draft {
	bank := f.who("the bank")
	period := "for the last month"
	switch {
	case !f.Since.IsZero() && !f.Until.IsZero():
		period = fmt.Sprintf("from %s to %s", day(f.Since), day(f.Until))
	case !f.Since.IsZero():
		period = "from " + day(f.Since) + " to date"
	}
	acct := "my account"
	if f.Account != "" {
		acct = "my " + f.Account
	}
	return Draft{Kind: RequestStatement, Label: "Email " + bank, Subject: "Request for account statement",
		Body: f.sign(fmt.Sprintf("Dear %s,\n\nPlease email me the statement of %s %s as a PDF, to this email address.",
			bank, acct, period)),
		Steps: []string{
			"Most banks also let you download it in net banking or their app (Statements); upload that PDF here instead.",
			"If statements stopped coming, ask them to turn monthly e-statements back on for this address.",
		}}
}

func chase(f Facts) Draft {
	who := f.who("the seller")
	order := "my order"
	if f.Ref != "" {
		order = "my order " + f.Ref
	}
	if f.Item != "" {
		order += " (" + f.Item + ")"
	}
	paid := ""
	if f.AmountPaise > 0 {
		paid = ", for which I paid " + money(f.AmountPaise) + ","
	}
	placed := ""
	if !f.On.IsZero() {
		placed = " placed on " + day(f.On)
	}
	return Draft{Kind: ChaseOrder, Label: "Email " + who, Subject: "Order not delivered" + refSuffix(f.Ref),
		Body: f.sign(fmt.Sprintf("Hello %s,\n\n%s%s%s has not been delivered.\n\nPlease deliver it within 3 days or "+
			"refund the full amount to the original payment method, and tell me which it will be.",
			who, capital(order), placed, paid)),
		Steps: []string{
			fmt.Sprintf("You can also raise it in the %s app or website under the order.", who),
			"No answer in 7 days: dispute the payment with your bank, or complain at the National Consumer Helpline (1915 or consumerhelpline.gov.in).",
		}}
}

func returnReq(f Facts) Draft {
	who := f.who("the seller")
	order := "my order"
	if f.Ref != "" {
		order = "my order " + f.Ref
	}
	if f.Item != "" {
		order += " (" + f.Item + ")"
	}
	window := ""
	if !f.Until.IsZero() {
		window = fmt.Sprintf(" This is within the return window, which ends on %s.", day(f.Until))
	}
	paid := ""
	if f.AmountPaise > 0 {
		paid = " of " + money(f.AmountPaise)
	}
	return Draft{Kind: ReturnRequest, Label: "Email " + who, Subject: "Return request" + refSuffix(f.Ref),
		Body: f.sign(fmt.Sprintf("Hello %s,\n\nI'd like to return %s.%s\n\nPlease arrange the pickup and refund the "+
			"amount%s to the original payment method.", who, order, window, paid)),
		Steps: []string{
			fmt.Sprintf("Returns are usually quickest in the %s app or website under the order; keep the box and tags.", who),
			"I'm watching for the refund and will tell you when it's back or late.",
		}}
}

func warranty(f Facts) Draft {
	who := f.who("the seller")
	what, subject := "the product", "the product"
	bought := ""
	if !f.On.IsZero() {
		bought = " bought on " + day(f.On)
	}
	switch {
	case f.Item != "":
		what, subject = f.Item, f.Item
		if f.Ref != "" {
			bought += " (order " + f.Ref + ")"
		}
	case f.Ref != "":
		what, subject = "the product from my order "+f.Ref, "order "+f.Ref
	}
	until := ""
	if !f.Until.IsZero() {
		until = fmt.Sprintf(" It is under warranty until %s.", day(f.Until))
	}
	return Draft{Kind: WarrantyClaim, Label: "Claim warranty", Subject: "Warranty claim: " + subject,
		Body: f.sign(fmt.Sprintf("Hello %s,\n\nI'd like to make a warranty claim for %s%s.%s\n\nThe problem: "+
			"[describe what is wrong]\n\nPlease let me know how to get it repaired or replaced. The invoice is attached.",
			who, what, bought, until)),
		Steps: []string{
			"Attach the invoice from the order email, and a photo or video of the fault.",
			"The brand's own service centre often handles warranty repairs faster than the seller.",
		}}
}

func refSuffix(ref string) string {
	if ref == "" {
		return ""
	}
	return ": order " + ref
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
