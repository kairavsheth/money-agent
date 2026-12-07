package orders

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Purchases (package C3): order, shipping, delivery and invoice emails with the same merchant and
// order reference are one purchase. Each email is read once more, in code, for what it says about the
// order: placed, shipped, delivered or cancelled, the delivery expected, the return window and the
// warranty. The purchase is linked to the payment its total matched (Match above), so a reminder can
// name what was paid. agent.ReviewPurchases turns them into cards.

// Facts is what one email says about its order.
type Facts struct {
	Event          string // ordered | shipped | delivered | cancelled | invoice | ""
	Item           string
	ExpectedBy     *time.Time
	ReturnBy       *time.Time
	ReturnDays     int
	WarrantyUntil  *time.Time
	WarrantyMonths int
}

// Useful: the email says something a reminder can use.
func (f Facts) Useful() bool {
	return (f.Event != "" && f.Event != "invoice") || f.ReturnBy != nil || f.ReturnDays > 0 || f.WarrantyUntil != nil || f.WarrantyMonths > 0
}

const dateRe = `((?:[a-z]{3,9},?\s+)?\d{1,2}(?:st|nd|rd|th)?(?:\s+|[-/.])(?:[a-z]{3,9}|\d{1,2})(?:(?:,?\s*|[-/.])(?:\d{4}|\d{2}))?` +
	`|[a-z]{3,9}\s+\d{1,2}(?:st|nd|rd|th)?(?:,?\s+\d{4})?|\d{4}-\d{2}-\d{2})`

var (
	cancelledRe = regexp.MustCompile(`(?i)\b(cancell?ed|cancell?ation)\b`)
	deliveredRe = regexp.MustCompile(`(?i)\bdelivered\b`)
	notYetRe    = regexp.MustCompile(`(?i)\b(will be|to be|being|not|be)\s+delivered\b|out for delivery`)
	shippedRe   = regexp.MustCompile(`(?i)\b(shipped|dispatched|out for delivery|on (?:its|the) way|in transit)\b`)
	orderedRe   = regexp.MustCompile(`(?i)\b(order (?:placed|confirm\w*|received|successful)|thanks? (?:you )?for (?:your )?(?:order|shopping|purchase)|your (?:\S+ )?order\b|ordered)`)
	invoiceRe   = regexp.MustCompile(`(?i)\b(invoice|receipt)\b`)

	quotedRe = regexp.MustCompile(`["“'‘]([^"”'’]{3,80})["”'’]`)
	idLike   = regexp.MustCompile(`(?i)#|\d{5,}|^(?:id|no|number)\b`)
	itemRe   = regexp.MustCompile(`(?i)\b(?:order(?:ed)?|delivered|shipped|dispatched)\s*(?:of|for|:)\s+(.{3,70}?)(?:\s+(?:has|have|is|was|were|and|with)\b|\s*[|(]|$)`)

	expectedRe   = regexp.MustCompile(`(?i)\b(?:arriving|arrives|expected\s+(?:delivery\s+)?(?:by|on|date)?|estimated\s+delivery(?:\s+date)?|delivery\s+(?:by|expected\s+by|date)|will\s+be\s+delivered\s+(?:by|on))\s*[:\-]?\s*(?:on\s+|by\s+)?` + dateRe)
	returnByRe   = regexp.MustCompile(`(?i)\b(?:return|replacement)[a-z /]{0,40}?\b(?:till|until|upto|up to|by|before|through|closes on|ends on|closes|ends)\s*[:\-]?\s*` + dateRe)
	returnDaysRe = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(\d{1,3})[\s-]*days?\s+(?:easy\s+|free\s+|no[\s-]questions?[\s-]asked\s+)?(?:return|replacement|exchange)`),
		regexp.MustCompile(`(?i)\b(?:return|replace)\w*\s+(?:it\s+)?within\s+(\d{1,3})\s+days`),
	}
	warrantyByRe     = regexp.MustCompile(`(?i)\bwarranty[a-z ]{0,30}?\b(?:till|until|upto|up to|expires on|expires|ends on|ends)\s*[:\-]?\s*` + dateRe)
	warrantyMonthsRe = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(\d{1,2})[\s-]*(years?|yrs?|months?)\s+(?:[a-z']+\s+){0,2}warranty`),
		regexp.MustCompile(`(?i)\bwarranty(?:\s+period)?(?:\s+of)?\s*[:\-]?\s*(\d{1,2})\s*(years?|yrs?|months?)`),
	}
)

// ReadFacts takes what an email says about its order. sent dates a year-less date.
func ReadFacts(subject, text string, sent time.Time) Facts {
	var f Facts
	switch {
	case cancelledRe.MatchString(subject):
		f.Event = "cancelled"
	case deliveredRe.MatchString(subject) && !notYetRe.MatchString(subject):
		f.Event = "delivered"
	case shippedRe.MatchString(subject):
		f.Event = "shipped"
	case orderedRe.MatchString(subject):
		f.Event = "ordered"
	case invoiceRe.MatchString(subject):
		f.Event = "invoice"
	}
	if m := quotedRe.FindStringSubmatch(subject); m != nil {
		f.Item = strings.TrimSpace(m[1])
	} else if m := itemRe.FindStringSubmatch(subject); m != nil && !idLike.MatchString(m[1]) {
		f.Item = strings.Trim(strings.TrimSpace(m[1]), ".!")
	}
	body := subject + "\n" + text
	date := func(re *regexp.Regexp) *time.Time {
		if m := re.FindStringSubmatch(body); m != nil {
			if t, ok := ParseWhen(m[len(m)-1], sent); ok {
				return &t
			}
		}
		return nil
	}
	if f.Event != "delivered" && f.Event != "cancelled" {
		f.ExpectedBy = date(expectedRe)
	}
	f.ReturnBy = date(returnByRe)
	for _, re := range returnDaysRe {
		if m := re.FindStringSubmatch(body); m != nil {
			if n, _ := strconv.Atoi(m[1]); n >= 1 && n <= 365 {
				f.ReturnDays = n
				break
			}
		}
	}
	f.WarrantyUntil = date(warrantyByRe)
	for _, re := range warrantyMonthsRe {
		if m := re.FindStringSubmatch(body); m != nil {
			n, _ := strconv.Atoi(m[1])
			if !strings.HasPrefix(strings.ToLower(m[2]), "m") {
				n *= 12
			}
			if n >= 1 && n <= 240 {
				f.WarrantyMonths = n
				break
			}
		}
	}
	return f
}

var (
	ordinal   = regexp.MustCompile(`(?i)(\d)(?:st|nd|rd|th)\b`)
	seps      = regexp.MustCompile(`[\s,\-/.]+`)
	withYear  = []string{"2 1 2006", "2 1 06", "2 Jan 2006", "2 January 2006", "2 Jan 06", "Jan 2 2006", "January 2 2006", "2006 1 2"}
	withoutYr = []string{"2 Jan", "2 January", "Jan 2", "January 2"}
)

// ParseWhen reads "12 Dec 2026", "Thursday, 12 December", "Dec 12, 2026", "12/12/2026" (days first),
// "2026-12-12". A date without a year is the one nearest after sent less a month.
func ParseWhen(s string, sent time.Time) (time.Time, bool) {
	s = strings.TrimSpace(seps.ReplaceAllString(ordinal.ReplaceAllString(s, "$1"), " "))
	for try := 0; try < 2; try++ {
		for _, l := range withYear {
			if t, err := time.Parse(l, s); err == nil {
				return sane(t, sent)
			}
		}
		for _, l := range withoutYr {
			if t, err := time.Parse(l, s); err == nil {
				t = t.AddDate(sent.Year()-t.Year(), 0, 0)
				if t.Before(sent.AddDate(0, -1, 0)) {
					t = t.AddDate(1, 0, 0)
				}
				return sane(t, sent)
			}
		}
		// A weekday or other word in front: drop it once.
		i := strings.IndexByte(s, ' ')
		if i < 0 {
			break
		}
		s = s[i+1:]
	}
	return time.Time{}, false
}

func sane(t, sent time.Time) (time.Time, bool) {
	if t.Before(sent.AddDate(-2, 0, 0)) || t.After(sent.AddDate(21, 0, 0)) {
		return time.Time{}, false
	}
	return t, true
}

// PurchaseStats is one ReadPurchases pass.
type PurchaseStats struct {
	Read      int `json:"read"`
	Purchases int `json:"purchases"` // emails filed on a purchase
}

// ReadPurchases reads the household's order emails not yet read for their order and files each on
// its purchase. q is the owner role.
func ReadPurchases(ctx context.Context, q db.Q, hh int64, limit int) (PurchaseStats, error) {
	var st PurchaseStats
	rows, err := q.Query(ctx, `SELECT o.raw_event_id, o.member_id, coalesce(o.merchant, ''), coalesce(o.order_ref, ''), o.amount_paise,
			o.proposal_id, o.sent_at, m.subject, r.body_redacted
		FROM order_email o JOIN email_message m ON m.raw_event_id = o.raw_event_id JOIN raw_event r ON r.id = o.raw_event_id
		WHERE o.household_id = $1 AND NOT o.purchase_read ORDER BY o.sent_at, o.raw_event_id LIMIT $2`, hh, limit)
	if err != nil {
		return st, err
	}
	type mail struct {
		id                     int64
		member, amount, pid    *int64
		merchant, ref, subject string
		text                   string
		sent                   time.Time
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mail, error) {
		var m mail
		return m, r.Scan(&m.id, &m.member, &m.merchant, &m.ref, &m.amount, &m.pid, &m.sent, &m.subject, &m.text)
	})
	if err != nil {
		return st, err
	}
	for _, m := range list {
		st.Read++
		f := ReadFacts(m.subject, m.text, m.sent)
		ref := m.ref
		if ref == "" && m.pid != nil {
			ref = fmt.Sprintf("pay:%d", *m.pid)
		}
		var purchase *int64
		if m.merchant != "" && ref != "" {
			// An invoice or a payment-only email joins a purchase; it opens one only with something to remind about.
			var exists bool
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM purchase WHERE household_id = $1 AND merchant = $2 AND lower(order_ref) = lower($3))`,
				hh, m.merchant, ref).Scan(&exists); err != nil {
				return st, err
			}
			if exists || f.Useful() {
				day := m.sent.In(ist).Format("2006-01-02")
				on := func(ev string) *string {
					if f.Event == ev {
						return &day
					}
					return nil
				}
				var item *string
				if f.Item != "" {
					item = &f.Item
				}
				var id int64
				err := q.QueryRow(ctx, `INSERT INTO purchase AS p (household_id, member_id, merchant, order_ref, item, proposal_id, amount_paise,
						ordered_on, expected_by, shipped_on, delivered_on, cancelled_on, return_days, return_by, warranty_months, warranty_until)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8::date, $9, $10::date, $11::date, $12::date, NULLIF($13, 0), $14, NULLIF($15, 0), $16)
					ON CONFLICT (household_id, merchant, order_ref) DO UPDATE SET
						member_id = coalesce(p.member_id, EXCLUDED.member_id),
						item = coalesce(p.item, EXCLUDED.item),
						proposal_id = coalesce(p.proposal_id, EXCLUDED.proposal_id),
						amount_paise = coalesce(p.amount_paise, EXCLUDED.amount_paise),
						ordered_on = least(p.ordered_on, EXCLUDED.ordered_on),
						expected_by = coalesce(EXCLUDED.expected_by, p.expected_by),
						shipped_on = coalesce(p.shipped_on, EXCLUDED.shipped_on),
						delivered_on = coalesce(p.delivered_on, EXCLUDED.delivered_on),
						cancelled_on = coalesce(p.cancelled_on, EXCLUDED.cancelled_on),
						return_days = coalesce(EXCLUDED.return_days, p.return_days),
						return_by = coalesce(EXCLUDED.return_by, p.return_by),
						warranty_months = coalesce(EXCLUDED.warranty_months, p.warranty_months),
						warranty_until = coalesce(EXCLUDED.warranty_until, p.warranty_until),
						updated_at = now()
					RETURNING id`,
					hh, m.member, m.merchant, ref, item, m.pid, m.amount, day, f.ExpectedBy, on("shipped"), on("delivered"), on("cancelled"),
					f.ReturnDays, f.ReturnBy, f.WarrantyMonths, f.WarrantyUntil).Scan(&id)
				if err != nil {
					return st, err
				}
				purchase = &id
				st.Purchases++
			}
		}
		var ev *string
		if f.Event != "" {
			ev = &f.Event
		}
		if _, err := q.Exec(ctx, `UPDATE order_email SET purchase_read = true, event = $2, purchase_id = $3 WHERE raw_event_id = $1`,
			m.id, ev, purchase); err != nil {
			return st, err
		}
	}
	// A payment matched after the purchase was opened (a late alert): link it, with its amount.
	_, err = q.Exec(ctx, `UPDATE purchase p SET proposal_id = o.proposal_id, amount_paise = coalesce(p.amount_paise, o.amount_paise), updated_at = now()
		FROM order_email o WHERE o.purchase_id = p.id AND p.household_id = $1 AND p.proposal_id IS NULL AND o.proposal_id IS NOT NULL`, hh)
	return st, err
}
