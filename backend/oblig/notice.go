package oblig

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Subscription creep (package C2): a free trial that is about to turn paid and a price change a
// service announces are read from its emails (and SMS), deterministically. Each becomes a card on
// the subscription with two taps ("Keep it" / "I'll cancel it") and room for words; the agent
// handles the taps without a model (agent.answerFlag).

// Flag kinds on subscription cards (agent card payload "flag").
const (
	KindSubTrial       = "sub_trial"        // a free trial ends soon and turns paid
	KindSubPrice       = "sub_price"        // the price is going up (announced) or went up (charged)
	KindSubUnused      = "sub_unused"       // still using it?
	KindSubDuplicate   = "sub_duplicate"    // the same service paid twice
	KindSubShare       = "sub_share"        // split every charge the way the last one was?
	KindSubAfterCancel = "sub_after_cancel" // charged again after the member said they'd cancel
)

// Card options on subscription cards.
const (
	SubKeep      = "Keep it"
	SubCancel    = "I'll cancel it"
	SubUsing     = "Still using it"
	SubSplitYes  = "Yes, every time"
	SubSplitNo   = "No"
	SubNotCancel = "Not cancelled yet"
	SubRefundDue = "Refund due"
)

// NoticeKind is what a service's message announces.
const (
	NoticeTrial = "trial"
	NoticePrice = "price"
)

// Notice is a trial ending or a price change read from a message.
type Notice struct {
	Kind        string
	On          *time.Time // the trial's last day, or when the new price starts
	AmountPaise int64      // what it will charge
	Recurrence  string     // monthly | yearly
}

var (
	trialRe = regexp.MustCompile(`(?i)\b(?:free\s+)?trial\b.{0,60}?\b(?:ends?|ending|expires?|expiring|will\s+(?:end|expire|convert|renew)|is\s+(?:ending|over)|converts?)\b`)
	priceRe = regexp.MustCompile(`(?i)\b(?:price\s+(?:change|increase|update|revision|is\s+changing|will\s+(?:change|increase|go\s+up))|new\s+price|prices?\s+(?:are|is)\s+(?:going\s+up|increasing)|revised\s+(?:price|pricing|plan\s+price)|will\s+now\s+(?:cost|be\s+charged))\b`)
	// A date: 14/12/2026, 14-12-26, 14 Dec 2026, 14 December, December 14, 2026.
	noticeDateRe = regexp.MustCompile(`(?i)\b(\d{1,2}[-/.]\d{1,2}[-/.]\d{2,4}|\d{1,2}(?:st|nd|rd|th)?[- ]?(?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?,?(?:[- ]\d{4})?|(?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+\d{1,2}(?:st|nd|rd|th)?,?(?:\s+\d{4})?)\b`)
	ordinalRe    = regexp.MustCompile(`(?i)(\d)(?:st|nd|rd|th)`)
)

// DetectNotice reads a free-trial-ending or price-change notice. Deterministic: words and patterns.
// The date is the first one in the text, read against now when it has no year.
func DetectNotice(text string, now time.Time) (Notice, bool) {
	var n Notice
	switch {
	case trialRe.MatchString(text):
		n.Kind = NoticeTrial
	case priceRe.MatchString(text):
		n.Kind = NoticePrice
	default:
		return n, false
	}
	n.Recurrence = "monthly"
	if yearlyRe.MatchString(text) {
		n.Recurrence = "yearly"
	}
	amounts := amountRe.FindAllStringSubmatch(text, -1)
	if len(amounts) > 0 {
		// The new price is the last one stated ("from ₹499 to ₹649"); a trial's charge is the first.
		a := amounts[0]
		if n.Kind == NoticePrice {
			a = amounts[len(amounts)-1]
		}
		n.AmountPaise, _ = parsePaise(a[1])
	}
	if m := noticeDateRe.FindStringSubmatch(text); m != nil {
		if d, ok := noticeDay(m[1], now); ok {
			n.On = &d
		}
	}
	if n.Kind == NoticeTrial && n.On == nil {
		return n, false // a trial with no end date is marketing, not a notice
	}
	if n.Kind == NoticePrice && n.AmountPaise == 0 {
		return n, false
	}
	return n, true
}

func noticeDay(s string, now time.Time) (time.Time, bool) {
	s = strings.TrimSpace(strings.TrimRight(ordinalRe.ReplaceAllString(s, "$1"), ",."))
	s = strings.ReplaceAll(strings.ReplaceAll(s, ".", ""), ",", "")
	if d, ok := parseDay(s); ok {
		return d, true
	}
	for _, l := range []string{"January 2 2006", "Jan 2 2006", "2 January 2006", "2 Jan 2006"} {
		if d, err := time.Parse(l, s); err == nil {
			return d, true
		}
	}
	// No year: the next such day from today.
	t := today(now)
	for _, l := range []string{"January 2", "Jan 2", "2 January", "2 Jan", "02 Jan", "2-Jan"} {
		if d, err := time.Parse(l, s); err == nil {
			d = time.Date(t.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
			if d.Before(t.AddDate(0, -1, 0)) {
				d = d.AddDate(1, 0, 0)
			}
			return d, true
		}
	}
	return time.Time{}, false
}

// FromNotice handles a service's trial or price notice (an email from service, or an SMS whose
// sender is it). A trial opens (or finds) the subscription it turns into, due on the trial's last
// day, and asks the member whether to keep it. A price change on a subscription the household has
// is noted and asked about; one about a subscription it doesn't have is ignored. ok is false when
// the text is no such notice.
func FromNotice(ctx context.Context, q db.Q, m Message, service string) (bool, error) {
	n, ok := DetectNotice(m.Text, m.ReceivedAt)
	if !ok {
		return false, nil
	}
	service = strings.TrimSpace(service)
	if service == "" {
		service = strings.TrimSpace(m.Counterparty)
	}
	words := Words(service)
	if len(words) == 0 {
		return false, nil
	}
	o, found, err := subscriptionNamed(ctx, q, m.HouseholdID, service)
	if err != nil {
		return true, err
	}
	member := m.MemberID
	if found && o.member != nil {
		member = *o.member
	}
	day := today(m.ReceivedAt)
	switch n.Kind {
	case NoticeTrial:
		if n.On.Before(day) {
			return true, nil // already over: the charge (or not) will tell
		}
		id := o.id
		if !found {
			var amount *int64
			if n.AmountPaise > 0 {
				amount = &n.AmountPaise
			}
			title := "Subscription: " + service + " (free trial)"
			raw := m.RawEventID
			id, _, err = Open(ctx, q, Obligation{HouseholdID: m.HouseholdID, MemberID: &member, Kind: Subscription,
				Title: title, ExpectedPaise: amount, DueBy: n.On, Counterparty: service, OpenedBy: "system",
				Matcher: Matcher{Direction: "debit", CounterpartyWords: words, AmountTolerancePct: subPricePct,
					Recurrence: n.Recurrence}.Map(),
				SourceRawEvent: &raw, DedupeKey: "subscription:trial:" + strings.Join(words, " ")})
			if err != nil {
				return true, err
			}
		}
		if _, err := q.Exec(ctx, `INSERT INTO subscription_info (obligation_id, household_id, trial_ends_on) VALUES ($1, $2, $3)
			ON CONFLICT (obligation_id) DO UPDATE SET trial_ends_on = EXCLUDED.trial_ends_on, updated_at = now()`,
			id, m.HouseholdID, *n.On); err != nil {
			return true, err
		}
		then := "then it starts charging"
		if n.AmountPaise > 0 {
			per := "a month"
			if n.Recurrence == "yearly" {
				per = "a year"
			}
			then = fmt.Sprintf("then it charges %s %s", splitwise.Rupees(n.AmountPaise), per)
		}
		return true, SubCard(ctx, q, m.HouseholdID, member, fmt.Sprintf("trial:%d", id),
			fmt.Sprintf("%s free trial ends %s", service, n.On.Format("2 Jan")),
			fmt.Sprintf("Your trial runs until %s, %s. If you don't want it, cancel before then. I'll tell you if it charges after you say you cancelled.",
				n.On.Format("2 Jan"), then),
			[]string{SubKeep, SubCancel}, map[string]any{"kind": KindSubTrial, "obligation_id": id})
	case NoticePrice:
		if !found || o.expected == nil || n.AmountPaise <= *o.expected {
			return true, nil
		}
		from := day
		if n.On != nil {
			from = *n.On
		}
		if _, err := q.Exec(ctx, `INSERT INTO subscription_info (obligation_id, household_id, new_price_paise, new_price_from)
			VALUES ($1, $2, $3, $4) ON CONFLICT (obligation_id) DO UPDATE SET new_price_paise = EXCLUDED.new_price_paise,
			new_price_from = EXCLUDED.new_price_from, updated_at = now()`, o.id, m.HouseholdID, n.AmountPaise, from); err != nil {
			return true, err
		}
		return true, priceCard(ctx, q, m.HouseholdID, member, o, *o.expected, n.AmountPaise, from, false)
	}
	return true, nil
}

// priceCard asks about a price rise, announced (from a day) or already charged.
func priceCard(ctx context.Context, q db.Q, hh, member int64, o row, old, now int64, from time.Time, charged bool) error {
	name := nameOr(o.counterparty, o.title)
	per := "month"
	if o.matcher.Recurrence == "yearly" {
		per = "year"
	}
	rise := now - old
	title := fmt.Sprintf("%s is going up to %s", name, splitwise.Rupees(now))
	body := fmt.Sprintf("From %s it charges %s a %s instead of %s: %s more a %s.", from.Format("2 Jan"),
		splitwise.Rupees(now), per, splitwise.Rupees(old), splitwise.Rupees(rise), per)
	if charged {
		title = fmt.Sprintf("%s went up to %s", name, splitwise.Rupees(now))
		body = fmt.Sprintf("It charged %s on %s, up from %s: %s more a %s.", splitwise.Rupees(now), from.Format("2 Jan"),
			splitwise.Rupees(old), splitwise.Rupees(rise), per)
	}
	return SubCard(ctx, q, hh, member, fmt.Sprintf("price:%d:%d", o.id, now), title, body+" Still worth it?",
		[]string{SubKeep, SubCancel}, map[string]any{"kind": KindSubPrice, "obligation_id": o.id})
}

// SubCard posts a subscription card: an agent question with taps the agent handles without a model.
func SubCard(ctx context.Context, q db.Q, hh, member int64, key, title, body string, options []string, flag map[string]any) error {
	_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "agent_question",
		DedupeKey: fmt.Sprintf("agent:%d:%s", member, key), Title: title,
		Payload: map[string]any{"body": body, "key": key, "options": options, "flag": flag}})
	return err
}

// subscriptionNamed is the open subscription whose payee is this service, if any.
func subscriptionNamed(ctx context.Context, q db.Q, hh int64, service string) (row, bool, error) {
	open, err := loadOpen(ctx, q, hh, Subscription)
	if err != nil {
		return row{}, false, err
	}
	want := strings.Join(Words(service), " ")
	best, bestScore := row{}, 0.0
	for _, o := range open {
		s := match.TextScore(want, strings.Join(o.matcher.CounterpartyWords, " ")+" "+o.counterparty)
		if s > bestScore {
			best, bestScore = o, s
		}
	}
	return best, bestScore >= 0.5, nil
}
