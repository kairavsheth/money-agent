package docread

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/orders"
)

// Doc is one pdf_document row to save.
type Doc struct {
	AttachmentID, HouseholdID, MemberID, RawEventID int64
	Kind, ClassifiedBy, ReadBy                      string
	Facts                                           any
	Status                                          string
	Date                                            *time.Time
	TotalPaise                                      int64
	Note                                            string
}

// Save writes (or rewrites) a document's row. q: the owner role.
func Save(ctx context.Context, q db.Q, d Doc) error {
	var facts []byte
	if d.Facts != nil {
		var err error
		if facts, err = json.Marshal(d.Facts); err != nil {
			return err
		}
	}
	var total *int64
	if d.TotalPaise != 0 {
		total = &d.TotalPaise
	}
	_, err := q.Exec(ctx, `INSERT INTO pdf_document (attachment_id, household_id, member_id, raw_event_id, kind, classified_by, read_by,
			facts, status, doc_date, total_paise, note)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $9, $10, $11, NULLIF($12, ''))
		ON CONFLICT (attachment_id) DO UPDATE SET kind = EXCLUDED.kind, classified_by = EXCLUDED.classified_by,
			read_by = EXCLUDED.read_by, facts = EXCLUDED.facts, status = EXCLUDED.status, doc_date = EXCLUDED.doc_date,
			total_paise = EXCLUDED.total_paise, note = EXCLUDED.note, proposal_id = NULL, updated_at = now()`,
		d.AttachmentID, d.HouseholdID, d.MemberID, d.RawEventID, d.Kind, d.ClassifiedBy, d.ReadBy, facts, d.Status, d.Date,
		total, d.Note)
	return err
}

// ---- Purchases: an invoice, receipt or ticket names its payment ----

// RetryDays: a purchase document is matched again on each run this long after it was read, for a
// payment reported late (a statement line, an alert from a backfill).
const RetryDays = 10

// Window around the document's date in which its payment is looked for.
const (
	DaysBefore = 3 // a payment before the invoice (an invoice mailed after the order)
	DaysAfter  = 5 // a card alert that came late
)

// MatchStats is one MatchPurchases run.
type MatchStats struct {
	Tried     int `json:"tried"`
	Matched   int `json:"matched"`
	Ambiguous int `json:"ambiguous"`
}

// MatchPurchases links the household's unmatched invoices, receipts and tickets to their payments:
// the amount paid by card, UPI or bank (else the total), a debit within the window around the
// document's date, and the seller's or sender's name in the payee to choose between several.
// Matched, the document becomes evidence on the payment (its source trail) and its seller, items
// and invoice number show on the payment's page; an open purchase on that payment takes its item.
func MatchPurchases(ctx context.Context, q db.Q, hh int64, now time.Time) (MatchStats, error) {
	var st MatchStats
	rows, err := q.Query(ctx, `SELECT d.attachment_id, d.member_id, d.raw_event_id, d.facts, COALESCE(d.doc_date, (COALESCE(m.sent_at, e.received_at) AT TIME ZONE 'Asia/Kolkata')::date),
			COALESCE(m.header_from, '')
		FROM pdf_document d JOIN email_message m ON m.raw_event_id = d.raw_event_id JOIN raw_event e ON e.id = d.raw_event_id
		WHERE d.household_id = $1 AND d.status IN ('unmatched','ambiguous') AND d.updated_at > $2
		ORDER BY d.attachment_id`, hh, now.AddDate(0, 0, -RetryDays))
	if err != nil {
		return st, err
	}
	type open struct {
		id, member, raw int64
		facts           []byte
		on              time.Time
		from            string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (open, error) {
		var o open
		return o, r.Scan(&o.id, &o.member, &o.raw, &o.facts, &o.on, &o.from)
	})
	if err != nil {
		return st, err
	}
	for _, o := range list {
		var p Purchase
		if err := json.Unmarshal(o.facts, &p); err != nil {
			continue
		}
		st.Tried++
		pid, status, err := pickPayment(ctx, q, hh, o.member, p, o.from, o.on)
		if err != nil {
			return st, err
		}
		if pid == 0 {
			if status == "ambiguous" {
				st.Ambiguous++
			}
			// updated_at is left alone: it dates the reading, and the retry window runs from it.
			if _, err := q.Exec(ctx, `UPDATE pdf_document SET status = $2 WHERE attachment_id = $1`, o.id, status); err != nil {
				return st, err
			}
			continue
		}
		if err := Link(ctx, q, hh, o.id, o.raw, pid, p); err != nil {
			return st, err
		}
		st.Matched++
	}
	return st, nil
}

// Link files a purchase document on a payment.
func Link(ctx context.Context, q db.Q, hh, attachment, raw, proposal int64, p Purchase) error {
	if _, err := q.Exec(ctx, `UPDATE pdf_document SET status = 'matched', proposal_id = $2, updated_at = now() WHERE attachment_id = $1`,
		attachment, proposal); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO proposal_evidence (proposal_id, raw_event_id, household_id, kind)
		VALUES ($1, $2, $3, 'invoice') ON CONFLICT DO NOTHING`, proposal, raw, hh); err != nil {
		return err
	}
	if what := p.What(); what != "" {
		if _, err := q.Exec(ctx, `UPDATE purchase SET item = $3, updated_at = now() WHERE household_id = $1 AND proposal_id = $2 AND item IS NULL`,
			hh, proposal, what); err != nil {
			return err
		}
	}
	return nil
}

// What the purchase was, in a few words: the reader's summary, else the items.
func (p Purchase) What() string {
	if p.Summary != "" {
		return p.Summary
	}
	var names []string
	for _, it := range p.Items {
		names = append(names, it.Description)
	}
	s := strings.Join(names, ", ")
	if len(s) > 120 {
		s = clip(s, 117) + "..."
	}
	return s
}

// amounts are what the payment may be for: each part paid by card, UPI, bank or wallet (points and
// cash never reach a payment), else the total.
func (p Purchase) amounts() []int64 {
	var out []int64
	for _, x := range p.Paid {
		if x.Method != "points" && x.Method != "cash" {
			out = append(out, x.AmountPaise)
		}
	}
	if len(out) == 0 && p.TotalPaise > 0 {
		out = append(out, p.TotalPaise)
	}
	return out
}

var word = regexp.MustCompile(`[a-z0-9]{4,}`)

// common words that say nothing about who was paid
var noise = map[string]bool{"private": true, "limited": true, "india": true, "technologies": true, "services": true,
	"solutions": true, "store": true, "invoice": true, "payment": true, "retail": true, "online": true, "aviation": true,
	"travels": true, "enterprises": true, "company": true, "bank": true, "noreply": true, "reply": true, "mail": true,
	"info": true, "billing": true, "support": true}

// names are the words that may appear in the payment's payee: the seller's and the sender's.
func names(p Purchase, from string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		for _, w := range word.FindAllString(strings.ToLower(s), -1) {
			if !noise[w] && !seen[w] {
				seen[w] = true
				out = append(out, w)
			}
		}
	}
	add(p.Seller)
	add(orders.Merchant(from))
	return out
}

// pickPayment finds the payment a purchase document is about, like an order email's: a debit of
// one of its amounts in the window, the seller's name in the payee choosing between several. Without
// a name, only a lone payment of the mailbox member's own within two days matches: another member's
// payment is never shared on amount alone.
func pickPayment(ctx context.Context, q db.Q, hh, member int64, p Purchase, from string, on time.Time) (int64, string, error) {
	amts := p.amounts()
	if len(amts) == 0 {
		return 0, "unmatched", nil
	}
	day := on.Format("2006-01-02")
	rows, err := q.Query(ctx, `SELECT p.id, COALESCE(p.member_id, 0), lower(COALESCE(p.counterparty, '') || ' ' || COALESCE(p.merchant_key, '')),
			abs(p.occurred_on - $3::date)
		FROM txn_proposal p
		WHERE p.household_id = $1 AND p.direction = 'debit' AND p.status <> 'rejected' AND p.amount_paise = ANY($2)
		  AND p.occurred_on BETWEEN $3::date - $4::int AND $3::date + $5::int
		  AND NOT EXISTS (SELECT 1 FROM pdf_document d WHERE d.proposal_id = p.id AND d.status = 'matched')
		ORDER BY abs(p.occurred_on - $3::date), p.id`, hh, amts, day, DaysBefore, DaysAfter)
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
	ns := names(p, from)
	var named []cand
	for _, c := range cs {
		payee := strings.ReplaceAll(c.payee, " ", "")
		for _, n := range ns {
			if strings.Contains(payee, n) {
				named = append(named, c)
				break
			}
		}
	}
	switch {
	case len(named) == 1:
		return named[0].id, "matched", nil
	case len(named) > 1:
		return 0, "ambiguous", nil
	case len(cs) == 1 && cs[0].days <= 2 && cs[0].member == member:
		return cs[0].id, "matched", nil
	case len(cs) > 1:
		return 0, "ambiguous", nil
	}
	return 0, "unmatched", nil
}

// ---- Exchange trades: did a contract note book them? ----

// ConfirmDays: trades the exchange confirmed are looked for in contract notes this many days on.
const ConfirmDays = 3

// TradeStats is one CheckTrades run.
type TradeStats struct {
	Checked     int `json:"checked"`
	Unconfirmed int `json:"unconfirmed"`
}

// CheckTrades compares each exchange trade confirmation, once its last trade is ConfirmDays old,
// with the trades contract notes booked for the member: per day and side, the quantity booked must
// cover the quantity the exchange confirmed. What isn't covered (a contract note that never came or
// couldn't be read) goes on one trades_unconfirmed card per member, while no contract-note mail
// from those days is still waiting to be read. q: the owner role.
func CheckTrades(ctx context.Context, q db.Q, hh int64, now time.Time) (TradeStats, error) {
	var st TradeStats
	rows, err := q.Query(ctx, `SELECT attachment_id, member_id, facts FROM pdf_document
		WHERE household_id = $1 AND kind = $2 AND status = 'read' ORDER BY attachment_id`, hh, Trades)
	if err != nil {
		return st, err
	}
	type doc struct {
		id, member int64
		facts      []byte
	}
	docs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (doc, error) {
		var d doc
		return d, r.Scan(&d.id, &d.member, &d.facts)
	})
	if err != nil {
		return st, err
	}
	cutoff := now.AddDate(0, 0, -ConfirmDays)
	missing := map[int64][]string{} // member -> "12 Nov: buy 10 INFY"
	for _, d := range docs {
		var tl TradeList
		if json.Unmarshal(d.facts, &tl) != nil || len(tl.Trades) == 0 {
			continue
		}
		last := tl.Trades[0].Date.Time
		for _, t := range tl.Trades {
			if t.Date.After(last) {
				last = t.Date.Time
			}
		}
		if last.After(cutoff) {
			continue
		}
		// A contract note from those days still waiting (locked, pending) may yet book them.
		var waiting bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM email_attachment a JOIN email_message m ON m.raw_event_id = a.raw_event_id
			WHERE a.household_id = $1 AND a.status IN ('pending','locked')
			  AND (m.subject ~* 'contract[[:space:]_-]*note' OR a.file_name ~* 'contract[[:space:]_-]*note|^CN_')
			  AND COALESCE(m.sent_at, a.created_at) BETWEEN $2::date AND $3::date + 6)`, hh, tl.Trades[0].Date.Time, last).Scan(&waiting); err != nil {
			return st, err
		}
		if waiting {
			continue
		}
		short, err := uncovered(ctx, q, hh, d.member, tl)
		if err != nil {
			return st, err
		}
		status := "checked"
		if len(short) > 0 {
			missing[d.member] = append(missing[d.member], short...)
			st.Unconfirmed++
			status = "checked"
		}
		if _, err := q.Exec(ctx, `UPDATE pdf_document SET status = $2, note = NULLIF($3, ''), updated_at = now() WHERE attachment_id = $1`,
			d.id, status, strings.Join(short, "; ")); err != nil {
			return st, err
		}
		st.Checked++
	}
	for member, lines := range missing {
		m := member
		sort.Strings(lines)
		if len(lines) > 12 {
			lines = append(lines[:12], fmt.Sprintf("and %d more", len(lines)-12))
		}
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "trades_unconfirmed",
			DedupeKey: fmt.Sprintf("trades_unconfirmed:%d:%s", member, now.Format("2006-01-02")),
			Title:     "Trades the exchange confirmed that no contract note has booked",
			Payload: map[string]any{"lines": lines, "body": "The exchange says these were traded, but no contract note for them " +
				"has reached your mail or been read. Holdings and gains leave them out until one is. Ask the broker for the " +
				"contract notes, or forward them here."}}); err != nil {
			return st, err
		}
	}
	return st, nil
}

// uncovered lists the confirmed trades whose day and side contract notes booked less of.
func uncovered(ctx context.Context, q db.Q, hh, member int64, tl TradeList) ([]string, error) {
	type key struct {
		day  string
		side string
	}
	want := map[key]*big.Rat{}
	label := map[key][]string{}
	for _, t := range tl.Trades {
		k := key{t.Date.Format("2006-01-02"), t.Side}
		qty, ok := new(big.Rat).SetString(t.Quantity)
		if !ok {
			continue
		}
		if want[k] == nil {
			want[k] = new(big.Rat)
		}
		want[k].Add(want[k], qty)
		label[k] = append(label[k], fmt.Sprintf("%s %s %s", t.Side, t.Quantity, t.Security))
	}
	var out []string
	for k, qty := range want {
		var booked string
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0)::text FROM trade WHERE household_id = $1 AND owner_member_id = $2
			AND trade_date = $3::date AND side = $4 AND source = 'contract_note'`, hh, member, k.day, k.side).Scan(&booked); err != nil {
			return nil, err
		}
		b, _ := new(big.Rat).SetString(booked)
		if b == nil || b.Cmp(qty) < 0 {
			d, _ := time.Parse("2006-01-02", k.day)
			out = append(out, d.Format("2 Jan 2006")+": "+strings.Join(label[k], ", "))
		}
	}
	return out, nil
}
