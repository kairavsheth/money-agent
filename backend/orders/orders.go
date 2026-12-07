// Package orders reads order, invoice, booking and bill emails for the payment they name, and files
// each one as evidence on that payment, whoever's phone reported it.
//
// The usual case it is for (Kairav, 2026-12-07): his card pays on Dad's Amazon account, so the order
// email lands in Dad's mailbox while the payment alert reaches Kairav's phone. Matching the email to
// the payment shares the payment with Dad (migration 119's trigger) so he can say what it was.
//
// Reading is code, never a model: the total is taken only from a labelled line ("Order Total",
// "Amount Paid", "Grand Total" ...) and parsed with money.ParsePaise; the merchant comes from the
// sender's domain. A match needs the same amount, a debit within days of the email and, when more
// than one payment fits, the merchant's name in the payee.
package orders

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/money"
)

// RetryDays: an email with a total is tried again this long, for a payment that is reported late
// (a statement line, an alert read from a backfill).
const RetryDays = 10

// Window: a payment may be this many days before the email (an invoice after the order) or after it
// (a card alert that came late, a pay-on-delivery order).
const (
	DaysBefore = 3
	DaysAfter  = 5
)

// Order is what an email says about the payment.
type Order struct {
	Merchant    string // "amazon"
	Ref         string // the order or invoice number
	AmountPaise int64  // 0: no total found
}

// totalLabels, most specific first: the first label that carries an amount wins.
var totalLabels = []string{
	`order total`, `grand total`, `amount paid`, `total paid`, `paid amount`, `you paid`, `total amount paid`,
	`amount charged`, `total charged`, `invoice total`, `invoice amount`, `total payable`, `amount payable`,
	`net payable`, `bill amount`, `total amount`, `booking amount`, `total fare`, `order amount`, `item total`, `total`,
}

var totalRes = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(totalLabels))
	for i, l := range totalLabels {
		out[i] = regexp.MustCompile(`(?i)\b` + strings.ReplaceAll(l, " ", `\s+`) +
			`\b[^0-9₹\n]{0,20}?(?:₹|rs\.?|inr)\s*([0-9][0-9,]*(?:\.[0-9]{1,2})?)`)
	}
	return out
}()

var refRe = regexp.MustCompile(`(?i)\b(?:order|invoice|booking|bill)\s*(?:id|no\.?|number|#|ref(?:erence)?)\s*[:#]?\s*([A-Z0-9][A-Z0-9\-/]{4,39})`)

// aliases: sender domains that don't spell the name payees show.
var aliases = map[string]string{
	"amzn": "amazon", "amazonpay": "amazon", "fkrt": "flipkart", "bundl": "swiggy", "grofers": "blinkit",
	"zomato": "zomato", "makemytrip": "makemytrip", "mmt": "makemytrip", "goibibo": "goibibo",
	"bigbasket": "bigbasket", "nykaa": "nykaa", "myntra": "myntra", "uber": "uber", "olacabs": "ola",
	"irctc": "irctc", "airtel": "airtel", "jio": "jio", "zeptonow": "zepto",
}

// generic: domain words that never name a merchant.
var generic = map[string]bool{"mail": true, "email": true, "info": true, "noreply": true, "no-reply": true, "alerts": true,
	"notifications": true, "notification": true, "orders": true, "order": true, "billing": true, "news": true, "updates": true,
	"co": true, "com": true, "in": true, "net": true, "org": true, "www": true, "mailer": true, "transaction": true, "txn": true}

// Merchant names the sender: "Amazon.in <auto-confirm@amazon.in>" → "amazon".
func Merchant(from string) string {
	from = strings.ToLower(from)
	if i := strings.LastIndex(from, "@"); i >= 0 {
		from = from[i+1:]
	}
	from = strings.Trim(from, "<> \t")
	parts := strings.Split(from, ".")
	// The registrable name: the last label that isn't a TLD or a generic word.
	for i := len(parts) - 1; i >= 0; i-- {
		p := strings.TrimSpace(parts[i])
		if p == "" || generic[p] || len(p) <= 2 {
			continue
		}
		if a, ok := aliases[p]; ok {
			return a
		}
		return p
	}
	return ""
}

// Read takes what an order email says. AmountPaise is 0 when no labelled total is written.
func Read(from, subject, text string) Order {
	o := Order{Merchant: Merchant(from)}
	body := subject + "\n" + text
	for _, re := range totalRes {
		if m := re.FindStringSubmatch(body); m != nil {
			if p, err := money.ParsePaise(m[1]); err == nil && p > 0 {
				o.AmountPaise = p
				break
			}
		}
	}
	if m := refRe.FindStringSubmatch(body); m != nil && strings.ContainsAny(m[1], "0123456789") {
		o.Ref = m[1]
	}
	return o
}

// Stats is one run's outcome.
type Stats struct {
	Read      int `json:"read"`
	WithTotal int `json:"with_total"`
	Matched   int `json:"matched"`
	Ambiguous int `json:"ambiguous"`
	// What each email says about its order (purchase.go).
	Purchases PurchaseStats `json:"purchases"`
}

// Process reads the household's new 'other' emails and matches the open ones. pool is the owner role.
func Process(ctx context.Context, pool *pgxpool.Pool, hh int64, now time.Time, limit int) (Stats, error) {
	var st Stats
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT m.raw_event_id, m.member_id, coalesce(nullif(m.header_from, ''), r.sender, m.envelope_from, ''),
			m.subject, r.body_redacted, coalesce(m.sent_at, r.received_at)
			FROM email_message m JOIN raw_event r ON r.id = m.raw_event_id
			WHERE m.household_id = $1 AND m.kind = 'other'
			  AND NOT EXISTS (SELECT 1 FROM order_email o WHERE o.raw_event_id = m.raw_event_id)
			ORDER BY m.created_at, m.raw_event_id LIMIT $2`, hh, limit)
		if err != nil {
			return err
		}
		type mail struct {
			id, member          int64
			from, subject, text string
			sent                time.Time
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mail, error) {
			var m mail
			return m, r.Scan(&m.id, &m.member, &m.from, &m.subject, &m.text, &m.sent)
		})
		if err != nil {
			return err
		}
		for _, m := range list {
			o := Read(m.from, m.subject, m.text)
			status := "none"
			var amt *int64
			if o.AmountPaise > 0 {
				status, amt = "unmatched", &o.AmountPaise
				st.WithTotal++
			}
			if _, err := tx.Exec(ctx, `INSERT INTO order_email (raw_event_id, household_id, member_id, merchant, order_ref, amount_paise, sent_at, status)
				VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8) ON CONFLICT DO NOTHING`,
				m.id, hh, m.member, o.Merchant, o.Ref, amt, m.sent, status); err != nil {
				return err
			}
			st.Read++
		}
		if err := Match(ctx, tx, hh, now, &st); err != nil {
			return err
		}
		st.Purchases, err = ReadPurchases(ctx, tx, hh, limit)
		return err
	})
	return st, err
}

// Match tries every open order email of the household against its payments.
func Match(ctx context.Context, q db.Q, hh int64, now time.Time, st *Stats) error {
	rows, err := q.Query(ctx, `SELECT raw_event_id, coalesce(member_id, 0), coalesce(merchant, ''), coalesce(order_ref, ''), amount_paise, sent_at
		FROM order_email WHERE household_id = $1 AND status IN ('unmatched','ambiguous') AND sent_at > $2
		ORDER BY sent_at`, hh, now.AddDate(0, 0, -RetryDays))
	if err != nil {
		return err
	}
	type open struct {
		id, member    int64
		merchant, ref string
		amount        int64
		sent          time.Time
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (open, error) {
		var o open
		return o, r.Scan(&o.id, &o.member, &o.merchant, &o.ref, &o.amount, &o.sent)
	})
	if err != nil {
		return err
	}
	for _, o := range list {
		pid, status, err := pick(ctx, q, hh, o.member, o.merchant, o.ref, o.amount, o.sent)
		if err != nil {
			return err
		}
		if pid == 0 {
			if status == "ambiguous" {
				st.Ambiguous++
			}
			if _, err := q.Exec(ctx, `UPDATE order_email SET status = $2, checked_at = now() WHERE raw_event_id = $1`, o.id, status); err != nil {
				return err
			}
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE order_email SET status = 'matched', proposal_id = $2, checked_at = now() WHERE raw_event_id = $1`, o.id, pid); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO proposal_evidence (proposal_id, raw_event_id, household_id, kind)
			VALUES ($1, $2, $3, 'order') ON CONFLICT DO NOTHING`, pid, o.id, hh); err != nil {
			return err
		}
		st.Matched++
	}
	return nil
}

// pick finds the one payment an order email is about: another email with the same order reference
// already matched one; else a debit of the same amount within the window, the merchant's name in
// its payee deciding between several. Without the merchant's name, only a lone payment of the
// mailbox member's own, within two days, is matched: another member's payment is never shared on
// amount alone.
func pick(ctx context.Context, q db.Q, hh, member int64, merchant, ref string, amount int64, sent time.Time) (int64, string, error) {
	if ref != "" {
		var pid int64
		err := q.QueryRow(ctx, `SELECT proposal_id FROM order_email WHERE household_id = $1 AND lower(order_ref) = lower($2)
			AND amount_paise = $3 AND status = 'matched' ORDER BY sent_at LIMIT 1`, hh, ref, amount).Scan(&pid)
		if err == nil {
			return pid, "matched", nil
		}
		if err != pgx.ErrNoRows {
			return 0, "", err
		}
	}
	day := sent.In(ist).Format("2006-01-02")
	rows, err := q.Query(ctx, `SELECT p.id, coalesce(p.member_id, 0), lower(coalesce(p.counterparty, '') || ' ' || coalesce(p.merchant_key, '')),
			abs(p.occurred_on - $3::date)
		FROM txn_proposal p
		WHERE p.household_id = $1 AND p.direction = 'debit' AND p.status <> 'rejected' AND p.amount_paise = $2
		  AND p.occurred_on BETWEEN $3::date - $4::int AND $3::date + $5::int
		ORDER BY abs(p.occurred_on - $3::date), p.id`, hh, amount, day, DaysBefore, DaysAfter)
	if err != nil {
		return 0, "", err
	}
	type cand struct {
		id, member int64
		payee      string
		days       int
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.id, &c.member, &c.payee, &c.days)
	})
	if err != nil {
		return 0, "", err
	}
	var named []cand
	for _, c := range cs {
		if merchant != "" && strings.Contains(strings.ReplaceAll(c.payee, " ", ""), merchant) {
			named = append(named, c)
		}
	}
	switch {
	case len(named) == 1:
		return named[0].id, "matched", nil
	case len(named) > 1:
		return 0, "ambiguous", nil
	case len(cs) == 1 && cs[0].days <= 2 && cs[0].member == member:
		// Card alerts often name a gateway ("PAYU*", "RAZORPAY"), not the shop. On amount alone only
		// the mailbox member's own payment: matching another member's would share a private payment
		// (a ₹499 UPI to a friend) with them just because an order of the same amount reached them.
		return cs[0].id, "matched", nil
	case len(cs) > 1:
		return 0, "ambiguous", nil
	}
	return 0, "unmatched", nil
}

var ist = time.FixedZone("IST", 5*3600+1800)
