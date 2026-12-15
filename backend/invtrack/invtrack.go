package invtrack

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/match"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound = errors.New("not found")
	ErrDecided  = errors.New("already answered")
)

const (
	// Batch: messages read per run (the cursor moves on; the next run reads the rest).
	Batch = 500
	// LookBack: bank lines this many days back are looked at.
	LookBack = 100
	// sipGrace: days after a SIP date before a missing instalment is a card.
	sipGrace = 5
	// dividendGrace: days after the payment date before a dividend that never came is a card.
	dividendGrace = 10
	// ipoGrace: days after a non-allotment before money still blocked is a card.
	ipoGrace = 3
	// ipoQuiet: days after a bid with no allotment news before the member is asked to check.
	ipoQuiet = 14
)

// Result counts what a run did.
type Result struct {
	Read            int `json:"read"`
	Notices         int `json:"notices"`
	SIPs            int `json:"sips_found"`
	Instalments     int `json:"sip_instalments"`
	Dividends       int `json:"dividends_found"`
	DividendsBooked int `json:"dividends_booked"`
	IPOs            int `json:"ipo_updates"`
	IPODebits       int `json:"ipo_debits_booked"`
	Cards           int `json:"cards"`
}

func day(t time.Time) time.Time {
	l := t.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

func ds(t time.Time) string { return t.Format("2006-01-02") }

// Rupees renders paise for card text: ₹1,23,456 (paise shown only when there are any).
func Rupees(p int64) string {
	neg := p < 0
	if neg {
		p = -p
	}
	whole, frac := p/100, p%100
	s := fmt.Sprintf("%d", whole)
	if len(s) > 3 {
		head, tail := s[:len(s)-3], s[len(s)-3:]
		var parts []string
		for len(head) > 2 {
			parts = append([]string{head[len(head)-2:]}, parts...)
			head = head[:len(head)-2]
		}
		if head != "" {
			parts = append([]string{head}, parts...)
		}
		s = strings.Join(parts, ",") + "," + tail
	}
	if frac != 0 {
		s += fmt.Sprintf(".%02d", frac)
	}
	if neg {
		return "-₹" + s
	}
	return "₹" + s
}

// Run reads the household's new messages, then its bank lines and CAS purchases, then posts the
// cards that are due. q: the owner role (system pool). Idempotent.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	if err := scanMessages(ctx, q, hh, now, &res); err != nil {
		return res, err
	}
	if err := casSIPs(ctx, q, hh, now, &res); err != nil {
		return res, fmt.Errorf("cas sips: %w", err)
	}
	lines, err := bankLines(ctx, q, hh, day(now).AddDate(0, 0, -LookBack))
	if err != nil {
		return res, fmt.Errorf("bank lines: %w", err)
	}
	if err := paymentSIPs(ctx, q, hh, lines, now, &res); err != nil {
		return res, fmt.Errorf("sip payments: %w", err)
	}
	if err := matchDividends(ctx, q, hh, lines, now, &res); err != nil {
		return res, fmt.Errorf("dividends: %w", err)
	}
	if err := matchIPODebits(ctx, q, hh, lines, now, &res); err != nil {
		return res, fmt.Errorf("ipo debits: %w", err)
	}
	if err := review(ctx, q, hh, lines, now, &res); err != nil {
		return res, fmt.Errorf("review: %w", err)
	}
	return res, nil
}

func scanMessages(ctx context.Context, q db.Q, hh int64, now time.Time, res *Result) error {
	var last int64
	if err := q.QueryRow(ctx, `INSERT INTO invtrack_scan (household_id) VALUES ($1)
		ON CONFLICT (household_id) DO UPDATE SET household_id = EXCLUDED.household_id RETURNING last_raw_event_id`, hh).Scan(&last); err != nil {
		return err
	}
	rows, err := q.Query(ctx, `SELECT r.id, r.member_id, COALESCE(NULLIF(m.header_from, ''), r.sender, m.envelope_from, ''),
		COALESCE(m.subject || E'\n', '') || r.body_redacted, COALESCE(m.sent_at, r.received_at)
		FROM raw_event r LEFT JOIN email_message m ON m.raw_event_id = r.id
		WHERE r.household_id = $1 AND r.id > $2 AND r.source IN ('sms','notification','email','gmail')
		ORDER BY r.id LIMIT $3`, hh, last, Batch)
	if err != nil {
		return err
	}
	type msg struct {
		id     int64
		member *int64
		from   string
		text   string
		sent   time.Time
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (msg, error) {
		var m msg
		return m, r.Scan(&m.id, &m.member, &m.from, &m.text, &m.sent)
	})
	if err != nil {
		return err
	}
	for _, m := range list {
		last = m.id
		res.Read++
		if m.member == nil {
			continue
		}
		n, ok := Read(m.from, m.text, m.sent.In(IST))
		if !ok {
			continue
		}
		res.Notices++
		if err := handle(ctx, q, hh, *m.member, m.id, n, day(m.sent), res); err != nil {
			return fmt.Errorf("invtrack: raw event %d: %w", m.id, err)
		}
	}
	if len(list) > 0 {
		_, err = q.Exec(ctx, `UPDATE invtrack_scan SET last_raw_event_id = $2, updated_at = now() WHERE household_id = $1`, hh, last)
	}
	return err
}

// Keep handles one notice read from elsewhere than the message scan (an emailed PDF: a registrar's
// dividend intimation carries the gross, TDS and net the email's text often leaves out). sent is
// the message's day. q: the owner role.
func Keep(ctx context.Context, q db.Q, hh, member, raw int64, n Notice, sent time.Time) error {
	var res Result
	return handle(ctx, q, hh, member, raw, n, day(sent), &res)
}

func handle(ctx context.Context, q db.Q, hh, member, raw int64, n Notice, sent time.Time, res *Result) error {
	switch n.Kind {
	case SIPPaid, SIPFailed, SIPRegistered, SIPUpcoming, SIPStopped:
		return handleSIP(ctx, q, hh, member, &raw, n, sent, res)
	case DividendPaid, DividendDeclared:
		return handleDividend(ctx, q, hh, member, raw, n, sent, res)
	default:
		return handleIPO(ctx, q, hh, member, raw, n, sent, res)
	}
}

// ---- SIPs ----

type sipRow struct {
	id, member     int64
	scheme, house  string
	folio, status  string
	amount         *int64
	dom            *int
	nextDue        *time.Time
	lastPaid       *time.Time
	firstSeen      time.Time
	source         string
	createdAt      time.Time
	missedRecently int
}

func loadSIPs(ctx context.Context, q db.Q, hh int64, member *int64) ([]sipRow, error) {
	rows, err := q.Query(ctx, `SELECT s.id, s.member_id, s.scheme, s.fund_house, s.folio_ref, s.status, s.amount_paise, s.day_of_month,
		s.next_due_on, s.last_paid_on, s.first_seen_on, s.source, s.created_at,
		(SELECT count(*) FROM sip_instalment i WHERE i.sip_id = s.id AND i.status <> 'paid' AND i.due_on >= current_date - 365)
		FROM sip s WHERE s.household_id = $1 AND ($2::bigint IS NULL OR s.member_id = $2) ORDER BY s.id`, hh, member)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (sipRow, error) {
		var s sipRow
		return s, r.Scan(&s.id, &s.member, &s.scheme, &s.house, &s.folio, &s.status, &s.amount, &s.dom, &s.nextDue, &s.lastPaid,
			&s.firstSeen, &s.source, &s.createdAt, &s.missedRecently)
	})
}

// sameSIP: the notice is about this SIP (same member; same scheme, else same folio, else the only
// SIP of that amount on a scheme-less notice).
func sameSIP(s sipRow, name, folio string, amount int64) bool {
	if name != "" && s.scheme != "" {
		a, b := Key(name), Key(s.scheme)
		return a == b || match.TextScore(a, b) >= 0.8 && (folio == "" || s.folio == "" || folio == s.folio)
	}
	if folio != "" && s.folio != "" {
		return folio == s.folio
	}
	return name == "" && amount > 0 && s.amount != nil && *s.amount == amount
}

func sipFor(list []sipRow, member int64, name, folio string, amount int64) (sipRow, bool) {
	var hit []sipRow
	for _, s := range list {
		if s.member == member && sameSIP(s, name, folio, amount) {
			hit = append(hit, s)
		}
	}
	if len(hit) == 1 {
		return hit[0], true
	}
	for _, s := range hit { // several: the active one
		if s.status == "active" {
			return s, true
		}
	}
	return sipRow{}, false
}

// dueIn is the SIP date in the month of t (clamped to the month's last day).
func dueIn(t time.Time, dom int) time.Time {
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1).Day()
	if dom > last {
		dom = last
	}
	return time.Date(t.Year(), t.Month(), dom, 0, 0, 0, 0, time.UTC)
}

// instalmentDue is the SIP date an instalment on day t belongs to: the nearest SIP date.
func instalmentDue(t time.Time, dom int) time.Time {
	best := dueIn(t, dom)
	for _, c := range []time.Time{dueIn(t.AddDate(0, -1, 0), dom), dueIn(t.AddDate(0, 1, 0), dom)} {
		if abs(int(c.Sub(t).Hours())) < abs(int(best.Sub(t).Hours())) {
			best = c
		}
	}
	return best
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func fundHouse(name string) string {
	f := strings.Fields(name)
	if len(f) == 0 {
		return ""
	}
	if len(f) > 1 && len(f[0]) <= 4 && strings.ToUpper(f[0]) == f[0] {
		return f[0]
	}
	return f[0]
}

func upsertSIP(ctx context.Context, q db.Q, hh, member int64, name, folio string, amount int64, dom int, source string, raw *int64, seen time.Time) (sipRow, bool, error) {
	list, err := loadSIPs(ctx, q, hh, &member)
	if err != nil {
		return sipRow{}, false, err
	}
	if s, ok := sipFor(list, member, name, folio, amount); ok {
		_, err := q.Exec(ctx, `UPDATE sip SET scheme = CASE WHEN scheme = '' THEN $2 ELSE scheme END,
			fund_house = CASE WHEN fund_house = '' THEN $3 ELSE fund_house END,
			folio_ref = CASE WHEN folio_ref = '' THEN $4 ELSE folio_ref END,
			amount_paise = COALESCE($5, amount_paise), day_of_month = COALESCE($6, day_of_month), updated_at = now()
			WHERE id = $1`, s.id, name, fundHouse(name), folio, nz64(amount), nzInt(dom))
		if err != nil {
			return s, false, err
		}
		list, err = loadSIPs(ctx, q, hh, &member)
		for _, x := range list {
			if x.id == s.id {
				return x, false, err
			}
		}
		return s, false, err
	}
	key := fmt.Sprintf("m%d:", member)
	switch {
	case name != "":
		key += "s:" + Key(name)
	case folio != "":
		key += "f:" + folio
	default:
		key += fmt.Sprintf("a:%d", amount)
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO sip (household_id, member_id, scheme, fund_house, folio_ref, amount_paise, day_of_month,
		source, first_seen_on, raw_event_id, dedupe_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (household_id, dedupe_key) DO UPDATE SET updated_at = now() RETURNING id`,
		hh, member, name, fundHouse(name), folio, nz64(amount), nzInt(dom), source, ds(seen), raw, key).Scan(&id)
	if err != nil {
		return sipRow{}, false, err
	}
	list, err = loadSIPs(ctx, q, hh, &member)
	for _, x := range list {
		if x.id == id {
			return x, true, err
		}
	}
	return sipRow{}, false, fmt.Errorf("sip %d vanished", id)
}

func nz64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nzInt(v int) any {
	if v == 0 {
		return nil
	}
	return v
}

// recordInstalment notes one month's instalment (a later word about the same month wins, except
// that a paid one stays paid).
func recordInstalment(ctx context.Context, q db.Q, s sipRow, due time.Time, status string, amount int64, entry, raw *int64, reason string) (bool, error) {
	tag, err := q.Exec(ctx, `INSERT INTO sip_instalment (sip_id, household_id, member_id, due_on, status, amount_paise, entry_id, raw_event_id, reason)
		SELECT $1, household_id, member_id, $2, $3, $4, $5, $6, NULLIF($7, '') FROM sip WHERE id = $1
		ON CONFLICT (sip_id, due_on) DO UPDATE SET status = CASE WHEN sip_instalment.status = 'paid' THEN 'paid' ELSE EXCLUDED.status END,
			entry_id = COALESCE(sip_instalment.entry_id, EXCLUDED.entry_id), amount_paise = COALESCE(sip_instalment.amount_paise, EXCLUDED.amount_paise),
			reason = COALESCE(EXCLUDED.reason, sip_instalment.reason)
		WHERE sip_instalment.status <> 'paid' OR (sip_instalment.entry_id IS NULL AND EXCLUDED.entry_id IS NOT NULL)`,
		s.id, ds(due), status, nz64(amount), entry, raw, reason)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if status == "paid" {
		next := dueIn(due.AddDate(0, 1, 0), due.Day())
		if s.dom != nil {
			next = dueIn(due.AddDate(0, 1, 0), *s.dom)
		}
		if _, err := q.Exec(ctx, `UPDATE sip SET last_paid_on = GREATEST(COALESCE(last_paid_on, $2), $2),
			next_due_on = GREATEST(COALESCE(next_due_on, $3), $3), status = 'active', updated_at = now() WHERE id = $1`,
			s.id, ds(due), ds(next)); err != nil {
			return false, err
		}
		if err := resolveCard(ctx, q, s.member, fmt.Sprintf("sip_missed:%d:%s", s.id, ds(due))); err != nil {
			return false, err
		}
	}
	return true, nil
}

func resolveCard(ctx context.Context, q db.Q, member int64, key string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE dedupe_key = $1 AND member_id = $2 AND status = 'open'`, key, member)
	return err
}

func resolveLike(ctx context.Context, q db.Q, hh int64, prefix string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND dedupe_key LIKE $2 || '%' AND status = 'open'`, hh, prefix)
	return err
}

func handleSIP(ctx context.Context, q db.Q, hh, member int64, raw *int64, n Notice, sent time.Time, res *Result) error {
	if n.Kind == SIPStopped {
		list, err := loadSIPs(ctx, q, hh, &member)
		if err != nil {
			return err
		}
		s, ok := sipFor(list, member, n.Name, n.FolioRef, n.Paise)
		if !ok {
			return nil
		}
		on := sent
		if n.Date != nil {
			on = *n.Date
		}
		if _, err := q.Exec(ctx, `UPDATE sip SET status = 'stopped', stopped_on = $2, next_due_on = NULL, updated_at = now() WHERE id = $1`,
			s.id, ds(on)); err != nil {
			return err
		}
		return resolveLike(ctx, q, hh, fmt.Sprintf("sip_missed:%d:", s.id))
	}
	s, isNew, err := upsertSIP(ctx, q, hh, member, n.Name, n.FolioRef, n.Paise, n.DayOfMonth, "message", raw, sent)
	if err != nil {
		return err
	}
	if isNew {
		res.SIPs++
	}
	dom := n.DayOfMonth
	if s.dom != nil {
		dom = *s.dom
	}
	switch n.Kind {
	case SIPRegistered:
		_, err = q.Exec(ctx, `UPDATE sip SET status = 'active', stopped_on = NULL, next_due_on = COALESCE($2, next_due_on), updated_at = now() WHERE id = $1`,
			s.id, datePtr(n.Date))
		return err
	case SIPUpcoming:
		_, err = q.Exec(ctx, `UPDATE sip SET next_due_on = $2, updated_at = now() WHERE id = $1 AND status = 'active'`, s.id, ds(*n.Date))
		return err
	case SIPPaid:
		due := instalmentDue(*n.Date, dom)
		ok, err := recordInstalment(ctx, q, s, due, "paid", n.Paise, nil, raw, "")
		if ok {
			res.Instalments++
		}
		return err
	case SIPFailed:
		due := instalmentDue(*n.Date, dom)
		ok, err := recordInstalment(ctx, q, s, due, "failed", n.Paise, nil, raw, n.Reason)
		if err != nil || !ok {
			return err
		}
		res.Instalments++
		return sipCard(ctx, q, hh, s, due, n.Reason, true, res)
	}
	return nil
}

func datePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ds(*t)
}

func sipName(s sipRow) string {
	switch {
	case s.scheme != "":
		return s.scheme
	case s.folio != "":
		return "folio ending " + s.folio
	}
	return "your fund"
}

func sipCard(ctx context.Context, q db.Q, hh int64, s sipRow, due time.Time, reason string, failed bool, res *Result) error {
	amt := ""
	if s.amount != nil {
		amt = Rupees(*s.amount) + " "
	}
	title := fmt.Sprintf("Your %sSIP in %s didn't go through on %s", amt, sipName(s), due.Format("2 Jan"))
	body := "The fund house said it failed"
	if reason != "" {
		body += " (" + reason + ")"
	}
	body += ". Pay it once from the fund's site or app if you want this month's units, and check the bank mandate."
	if !failed {
		title = fmt.Sprintf("No sign of your %sSIP in %s for %s", amt, sipName(s), due.Format("January"))
		body = fmt.Sprintf("It was due on %s, and neither the fund house nor your bank has shown it since. It may have bounced or the SIP may have ended.", due.Format("2 Jan"))
	}
	m := s.member
	ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "sip_missed",
		DedupeKey: fmt.Sprintf("sip_missed:%d:%s", s.id, ds(due)), Title: title,
		Payload: map[string]any{"sip_id": s.id, "due_on": ds(due), "body": body, "failed": failed}})
	if ok {
		res.Cards++
	}
	return err
}

// casSIPs: SIP purchases in imported CAS statements are SIPs and their paid instalments.
func casSIPs(ctx context.Context, q db.Q, hh int64, now time.Time, res *Result) error {
	rows, err := q.Query(ctx, `SELECT t.owner_member_id, i.name, t.trade_date, t.gross_paise + t.deductible_paise + t.other_paise, t.raw_event_id
		FROM trade t JOIN instrument i ON i.id = t.instrument_id JOIN raw_event r ON r.id = t.raw_event_id
		WHERE t.household_id = $1 AND t.source = 'cas' AND t.side = 'buy' AND t.trade_date >= $2
		  AND r.body_redacted LIKE '% purchase_sip %'
		ORDER BY t.trade_date, t.id`, hh, ds(day(now).AddDate(0, 0, -LookBack)))
	if err != nil {
		return err
	}
	type buy struct {
		member int64
		name   string
		date   time.Time
		paise  int64
		raw    *int64
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (buy, error) {
		var b buy
		return b, r.Scan(&b.member, &b.name, &b.date, &b.paise, &b.raw)
	})
	if err != nil {
		return err
	}
	for _, b := range list {
		s, isNew, err := upsertSIP(ctx, q, hh, b.member, b.name, "", b.paise, 0, "cas", b.raw, b.date)
		if err != nil {
			return err
		}
		if isNew {
			res.SIPs++
			if _, err := q.Exec(ctx, `UPDATE sip SET day_of_month = $2 WHERE id = $1 AND day_of_month IS NULL`, s.id, b.date.Day()); err != nil {
				return err
			}
			d := b.date.Day()
			s.dom = &d
		}
		dom := b.date.Day()
		if s.dom != nil {
			dom = *s.dom
		}
		ok, err := recordInstalment(ctx, q, s, instalmentDue(b.date, dom), "paid", b.paise, nil, b.raw, "")
		if err != nil {
			return err
		}
		if ok {
			res.Instalments++
		}
	}
	return nil
}

// ---- bank lines ----

type line struct {
	entry, proposal *int64
	owner           int64
	last4           string
	date            time.Time
	paise           int64 // + into the bank, - out of it
	text            string
	counter         int64  // the entry's other account
	counterName     string // its name
}

func (l line) key() string {
	if l.entry != nil {
		return fmt.Sprintf("entry:%d", *l.entry)
	}
	return fmt.Sprintf("prop:%d", *l.proposal)
}

func (l line) uncategorized() bool {
	return l.proposal != nil || strings.HasPrefix(l.counterName, "Income:Uncategori") || strings.HasPrefix(l.counterName, "Expenses:Uncategori") ||
		strings.HasPrefix(l.counterName, "Assets:Investing:") // filed as an investment, not yet the exact holding
}

// bankLines: the household's two-legged bank entries and its unanswered bank proposals since from,
// leaving out transfers, investment settlements and lines already taken as dividends.
func bankLines(ctx context.Context, q db.Q, hh int64, from time.Time) ([]line, error) {
	var out []line
	rows, err := q.Query(ctx, `SELECT e.id, r.legal_owner_member_id, COALESCE(r.last4, ''), e.entry_date, p.amount_paise,
			concat_ws(' ', e.narration, re.body_redacted, (SELECT string_agg(concat_ws(' ', x.counterparty, x.merchant_key), ' ')
				FROM txn_proposal x WHERE x.entry_id = e.id)),
			o.account_id, a.name
		FROM journal_entry e
		JOIN posting p ON p.entry_id = e.id
		JOIN account_registry r ON r.account_id = p.account_id AND r.kind = 'bank' AND r.legal_owner_member_id IS NOT NULL
		JOIN posting o ON o.entry_id = e.id AND o.id <> p.id
		JOIN account a ON a.id = o.account_id
		LEFT JOIN raw_event re ON re.id = e.raw_event_id
		WHERE e.household_id = $1 AND e.entry_date >= $2 AND e.reverses_id IS NULL
		  AND (SELECT count(*) FROM posting x WHERE x.entry_id = e.id) = 2
		  AND NOT EXISTS (SELECT 1 FROM account_registry rx WHERE rx.account_id = o.account_id)
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.status = 'pending')
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE e.id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement s WHERE s.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM dividend d WHERE d.entry_id = e.id)
		ORDER BY e.entry_date, e.id`, hh, ds(from))
	if err != nil {
		return nil, err
	}
	var l line
	var eid int64
	if _, err := pgx.ForEachRow(rows, []any{&eid, &l.owner, &l.last4, &l.date, &l.paise, &l.text, &l.counter, &l.counterName}, func() error {
		x := l
		id := eid
		x.entry = &id
		out = append(out, x)
		return nil
	}); err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `SELECT p.id, r.legal_owner_member_id, COALESCE(r.last4, ''), p.occurred_on,
		CASE WHEN p.direction = 'debit' THEN -p.amount_paise ELSE p.amount_paise END,
		concat_ws(' ', p.counterparty, p.merchant_key, re.body_redacted)
		FROM txn_proposal p
		JOIN account_registry r ON r.id = p.registry_id AND r.kind = 'bank' AND r.legal_owner_member_id IS NOT NULL
		LEFT JOIN raw_event re ON re.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.status = 'pending' AND p.occurred_on >= $2
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE p.entry_id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement s WHERE s.entry_id = p.entry_id)
		  AND NOT EXISTS (SELECT 1 FROM dividend d WHERE d.proposal_id = p.id)
		ORDER BY p.occurred_on, p.id`, hh, ds(from))
	if err != nil {
		return nil, err
	}
	var pid int64
	l = line{}
	_, err = pgx.ForEachRow(rows, []any{&pid, &l.owner, &l.last4, &l.date, &l.paise, &l.text}, func() error {
		x := l
		id := pid
		x.proposal = &id
		out = append(out, x)
		return nil
	})
	return out, err
}

// moveTo books a line's other side into account: an unanswered proposal is placed straight there; a
// posted entry gets a reclassifying entry. It returns the bank entry and the reclass (nil for a
// proposal).
func moveTo(ctx context.Context, q db.Q, hh int64, l line, account int64, narration, decidedBy string, now time.Time) (int64, *int64, error) {
	if l.proposal != nil {
		e, err := capture.PostTransfer(ctx, q, *l.proposal, account, now)
		if err != nil {
			return 0, nil, err
		}
		if e == nil {
			return 0, nil, fmt.Errorf("proposal %d was not posted", *l.proposal)
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET decided_by = $2 WHERE id = $1`, *l.proposal, decidedBy); err != nil {
			return 0, nil, err
		}
		return *e, nil, nil
	}
	var paise int64
	if err := q.QueryRow(ctx, `SELECT amount_paise FROM posting WHERE entry_id = $1 AND account_id = $2`, *l.entry, l.counter).Scan(&paise); err != nil {
		return 0, nil, err
	}
	id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: l.date, CreatedBy: "system", Narration: narration,
		Postings: []ledger.Posting{{AccountID: l.counter, Paise: -paise}, {AccountID: account, Paise: paise}}})
	if err != nil {
		return 0, nil, err
	}
	return *l.entry, &id, nil
}

func ownerComponent(ctx context.Context, q db.Q, hh, member int64) (string, error) {
	var name string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&name); err != nil {
		return "", err
	}
	return ledger.Component(name), nil
}

// mfWords name the registrars and platforms mutual-fund money moves through.
var mfWords = []string{"cams", "kfin", "kfintech", "karvy", "bse star", "bsestar", "bse limited", "bse ltd", "iccl",
	"indian clearing", "nse mfss", "nsemf", "mfss", "nse clearing", "mutual fund", "mutualfund", " mf ", "-mf-", "/mf/",
	"mfcentral", "mf utilities", "mfu", "amc", "asset management", "sip"}

func namesFund(text string) bool {
	low := " " + strings.ToLower(text) + " "
	for _, w := range mfWords {
		if strings.Contains(low, w) {
			return true
		}
	}
	return false
}

// paymentSIPs: debits to a fund platform link to the SIP of that amount (paid instalment), and the
// same debit in two months a month apart is a SIP nobody told us about.
func paymentSIPs(ctx context.Context, q db.Q, hh int64, lines []line, now time.Time, res *Result) error {
	// Fund debits already matched to a CAS line are investment settlements; look at those too.
	rows, err := q.Query(ctx, `SELECT e.id, r.legal_owner_member_id, e.entry_date, -p.amount_paise, e.narration
		FROM fund_settlement f JOIN journal_entry e ON e.id = f.bank_entry_id
		JOIN posting p ON p.entry_id = e.id JOIN account_registry r ON r.account_id = p.account_id AND r.kind = 'bank'
		WHERE f.household_id = $1 AND f.kind = 'purchase' AND e.entry_date >= $2 AND r.legal_owner_member_id IS NOT NULL`,
		hh, ds(day(now).AddDate(0, 0, -LookBack)))
	if err != nil {
		return err
	}
	debits := []line{}
	var l line
	var eid int64
	if _, err := pgx.ForEachRow(rows, []any{&eid, &l.owner, &l.date, &l.paise, &l.text}, func() error {
		x := l
		id := eid
		x.entry, x.paise = &id, -x.paise
		debits = append(debits, x)
		return nil
	}); err != nil {
		return err
	}
	for _, b := range lines {
		if b.paise < 0 && namesFund(b.text) {
			debits = append(debits, b)
		}
	}
	sips, err := loadSIPs(ctx, q, hh, nil)
	if err != nil {
		return err
	}
	for _, d := range debits {
		amt := -d.paise
		var hit []sipRow
		for _, s := range sips {
			if s.member != d.owner || s.status != "active" || s.amount == nil || *s.amount != amt || s.dom == nil {
				continue
			}
			due := instalmentDue(d.date, *s.dom)
			if match.DayDistance(due, d.date) <= sipGrace {
				hit = append(hit, s)
			}
		}
		if len(hit) == 1 {
			s := hit[0]
			ok, err := recordInstalment(ctx, q, s, instalmentDue(d.date, *s.dom), "paid", amt, d.entry, nil, "")
			if err != nil {
				return err
			}
			if ok {
				res.Instalments++
			}
		}
	}
	// The same amount to a fund platform a month apart, with no SIP of that amount: a SIP.
	type k struct {
		owner int64
		paise int64
	}
	byKey := map[k][]line{}
	for _, d := range debits {
		byKey[k{d.owner, -d.paise}] = append(byKey[k{d.owner, -d.paise}], d)
	}
	for key, ds := range byKey {
		known := false
		for _, s := range sips {
			if s.member == key.owner && s.amount != nil && *s.amount == key.paise && s.status == "active" {
				known = true
			}
		}
		if known || len(ds) < 2 {
			continue
		}
		var pair []line
		for i := 1; i < len(ds) && pair == nil; i++ {
			for j := 0; j < i; j++ {
				gap := match.DayDistance(ds[i].date, ds[j].date)
				dd := abs(ds[i].date.Day() - ds[j].date.Day())
				if gap >= 25 && gap <= 35 && (dd <= 3 || dd >= 27) {
					pair = []line{ds[j], ds[i]}
					break
				}
			}
		}
		if pair == nil {
			continue
		}
		s, isNew, err := upsertSIP(ctx, q, hh, key.owner, "", "", key.paise, pair[1].date.Day(), "payments", nil, pair[0].date)
		if err != nil {
			return err
		}
		if isNew {
			res.SIPs++
		}
		for _, d := range ds {
			if _, err := recordInstalment(ctx, q, s, instalmentDue(d.date, pair[1].date.Day()), "paid", key.paise, d.entry, nil, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- dividends ----

type divRow struct {
	id, member      int64
	company, key    string
	payDate, record *time.Time
	gross, tds, net *int64
	status          string
	created         time.Time
	acctRef         string
}

func handleDividend(ctx context.Context, q db.Q, hh, member, raw int64, n Notice, sent time.Time, res *Result) error {
	key := Key(n.Name)
	if n.Kind == DividendDeclared {
		shares, err := sharesAt(ctx, q, hh, member, n.Name, *n.RecordDate)
		if err != nil || shares == nil || shares.Sign() <= 0 {
			return err // nobody here held it on the record date
		}
		per, ok := new(big.Rat).SetString(n.PerShare)
		if !ok {
			return nil
		}
		gross := roundRat(new(big.Rat).Mul(new(big.Rat).Mul(per, shares), big.NewRat(100, 1)))
		if gross <= 0 {
			return nil
		}
		pay := n.Date
		if pay == nil {
			p := n.RecordDate.AddDate(0, 0, 30) // companies pay within 30 days of declaring
			pay = &p
		}
		tag, err := q.Exec(ctx, `INSERT INTO dividend (household_id, member_id, company, company_key, record_date, pay_date, per_share, shares,
			gross_paise, status, raw_event_id, source, dedupe_key)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8::numeric, $9, 'expected', $10, 'message', $11)
			ON CONFLICT (household_id, dedupe_key) DO NOTHING`, hh, member, n.Name, key, ds(*n.RecordDate), ds(*pay), n.PerShare,
			shares.FloatString(4), gross, raw, fmt.Sprintf("decl:%d:%s:%s", member, key, ds(*n.RecordDate)))
		if err == nil && tag.RowsAffected() == 1 {
			res.Dividends++
		}
		return err
	}
	// Paid: the same dividend told twice (registrar mail and bank SMS) is one row.
	when := sent
	if n.Date != nil {
		when = *n.Date
	}
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM dividend WHERE household_id = $1 AND member_id = $2 AND company_key = $3
		AND status IN ('expected','asked','received','missing')
		AND (net_paise = $4 OR (net_paise IS NULL AND gross_paise >= $4 AND $4 * 100 >= gross_paise * 85))
		AND abs(COALESCE(pay_date, created_at::date) - $5::date) <= 20 ORDER BY id LIMIT 1`, hh, member, key, n.Paise, ds(when)).Scan(&id)
	switch {
	case err == nil:
		_, err = q.Exec(ctx, `UPDATE dividend SET net_paise = $2, gross_paise = GREATEST(COALESCE(gross_paise, 0), $3),
			tds_paise = COALESCE(NULLIF($4, 0), tds_paise), pay_date = $5 WHERE id = $1`, id, n.Paise, n.GrossPaise, n.TDSPaise, ds(when))
		return err
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	tag, err := q.Exec(ctx, `INSERT INTO dividend (household_id, member_id, company, company_key, pay_date, gross_paise, tds_paise, net_paise,
		status, raw_event_id, source, dedupe_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'expected', $9, 'message', $10)
		ON CONFLICT (household_id, dedupe_key) DO NOTHING`, hh, member, n.Name, key, ds(when), nz64(n.GrossPaise), n.TDSPaise, n.Paise,
		raw, fmt.Sprintf("raw:%d", raw))
	if err == nil && tag.RowsAffected() == 1 {
		res.Dividends++
	}
	return err
}

func roundRat(r *big.Rat) int64 {
	n := new(big.Int).Set(r.Num())
	d := r.Denom()
	n.Mul(n, big.NewInt(2))
	n.Add(n, d)
	n.Quo(n, new(big.Int).Mul(d, big.NewInt(2)))
	return n.Int64()
}

// sharesAt: the units of a company the member held at the record date (bought before it, less
// sold), across their demat accounts; nil when no holding names the company.
func sharesAt(ctx context.Context, q db.Q, hh, member int64, company string, record time.Time) (*big.Rat, error) {
	rows, err := q.Query(ctx, `SELECT i.id, i.name, COALESCE(i.symbol, '') FROM instrument i
		WHERE EXISTS (SELECT 1 FROM trade t WHERE t.instrument_id = i.id AND t.household_id = $1 AND t.owner_member_id = $2)`, hh, member)
	if err != nil {
		return nil, err
	}
	type inst struct {
		id           int64
		name, symbol string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (inst, error) {
		var x inst
		return x, r.Scan(&x.id, &x.name, &x.symbol)
	})
	if err != nil {
		return nil, err
	}
	want := Key(company)
	var ids []int64
	for _, i := range list {
		k := Key(i.name)
		if k == want || (k != "" && match.TextScore(k, want) >= 0.8) || (i.symbol != "" && strings.EqualFold(i.symbol, want)) {
			ids = append(ids, i.id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var qty string
	if err := q.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN side = 'buy' THEN qty ELSE -qty END), 0)::text FROM trade
		WHERE household_id = $1 AND owner_member_id = $2 AND instrument_id = ANY($3) AND trade_date < $4`,
		hh, member, ids, ds(record)).Scan(&qty); err != nil {
		return nil, err
	}
	r, ok := new(big.Rat).SetString(qty)
	if !ok {
		return nil, fmt.Errorf("qty %q", qty)
	}
	return r, nil
}

var divWordRe = regexp.MustCompile(`(?i)\bdividends?\b|\bdiv\b|\bfinal div|\binterim div|\bint div|\bdivd\b`)

func loadOpenDividends(ctx context.Context, q db.Q, hh int64) ([]divRow, error) {
	rows, err := q.Query(ctx, `SELECT d.id, d.member_id, d.company, d.company_key, d.pay_date, d.record_date, d.gross_paise, d.tds_paise,
		d.net_paise, d.status, d.created_at::date, COALESCE(substring(r.body_redacted from '(?i)(?:a/c|account)[^0-9]{0,20}(\d{4})'), '')
		FROM dividend d LEFT JOIN raw_event r ON r.id = d.raw_event_id
		WHERE d.household_id = $1 AND d.status IN ('expected','missing') AND d.entry_id IS NULL AND d.proposal_id IS NULL ORDER BY d.id`, hh)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (divRow, error) {
		var d divRow
		return d, r.Scan(&d.id, &d.member, &d.company, &d.key, &d.payDate, &d.record, &d.gross, &d.tds, &d.net, &d.status, &d.created, &d.acctRef)
	})
}

// matchDividends pairs dividend notices with bank credits and books them; a credit whose narration
// says dividend and names the company is a dividend on its own; one that says dividend without a
// payer is asked about.
func matchDividends(ctx context.Context, q db.Q, hh int64, lines []line, now time.Time, res *Result) error {
	open, err := loadOpenDividends(ctx, q, hh)
	if err != nil {
		return err
	}
	// Mutual-fund dividends wait for the CAS (ReconcileFunds matches them).
	mfOpen := map[string]bool{}
	rows, err := q.Query(ctx, `SELECT owner_member_id, amount_paise FROM fund_settlement WHERE household_id = $1 AND kind = 'dividend'
		AND bank_entry_id IS NULL`, hh)
	if err != nil {
		return err
	}
	var om, op int64
	if _, err := pgx.ForEachRow(rows, []any{&om, &op}, func() error { mfOpen[fmt.Sprintf("%d:%d", om, op)] = true; return nil }); err != nil {
		return err
	}
	used := map[string]bool{}
	for _, d := range open {
		var cands []int
		for i, l := range lines {
			if used[l.key()] || l.paise <= 0 || l.owner != d.member {
				continue
			}
			if d.acctRef != "" && l.last4 != "" && d.acctRef != l.last4 {
				continue
			}
			when := d.created
			if d.payDate != nil {
				when = *d.payDate
			}
			switch {
			case d.net != nil:
				if l.paise != *d.net || match.DayDistance(when, l.date) > 10 {
					continue
				}
			case d.gross != nil:
				// Declared: TDS (10% above the threshold) may come off; the narration must name it.
				if l.paise > *d.gross || l.paise*100 < *d.gross*85 || match.DayDistance(when, l.date) > 15 {
					continue
				}
				if match.TextScore(d.company, l.text) < 0.5 && !divWordRe.MatchString(l.text) {
					continue
				}
			default:
				continue
			}
			if !l.uncategorized() && !strings.HasPrefix(l.counterName, "Income:Dividends") {
				continue // the member filed it as something else
			}
			cands = append(cands, i)
		}
		if len(cands) != 1 {
			continue
		}
		l := lines[cands[0]]
		used[l.key()] = true
		tds := int64(0)
		if d.tds != nil {
			tds = *d.tds
		}
		if d.net == nil && d.gross != nil {
			tds = *d.gross - l.paise // what was held back is TDS
		}
		if err := bookDividend(ctx, q, hh, d.id, d.member, d.company, l, tds, now); err != nil {
			return err
		}
		res.DividendsBooked++
	}
	for _, l := range lines {
		if used[l.key()] || l.paise <= 0 || !divWordRe.MatchString(l.text) || !l.uncategorized() {
			continue
		}
		if mfOpen[fmt.Sprintf("%d:%d", l.owner, l.paise)] || namesFund(l.text) {
			continue
		}
		company := divCompany(l.text)
		status := "received"
		if company == "" {
			status = "asked"
		}
		var id int64
		err := q.QueryRow(ctx, `INSERT INTO dividend (household_id, member_id, company, company_key, pay_date, gross_paise, tds_paise, net_paise,
			status, entry_id, proposal_id, source, dedupe_key) VALUES ($1, $2, $3, $4, $5, $6, 0, $6, $7, $8, $9, 'bank', $10)
			ON CONFLICT (household_id, dedupe_key) DO NOTHING RETURNING id`, hh, l.owner, orUnknown(company), Key(company), ds(l.date), l.paise,
			status, l.entryIfAsked(status), l.proposalIfAsked(status), l.key()).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		res.Dividends++
		if status == "asked" {
			m := l.owner
			ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "dividend_check",
				DedupeKey: fmt.Sprintf("dividend_check:%d", id),
				Title:     fmt.Sprintf("Is the %s credited on %s a dividend?", Rupees(l.paise), l.date.Format("2 Jan")),
				Payload: map[string]any{"dividend_id": id, "amount_paise": l.paise, "on": ds(l.date),
					"body": "The bank's narration says dividend but doesn't name the company. If it is, I'll book it as dividend income for your tax."}})
			if ok {
				res.Cards++
			}
			if err != nil {
				return err
			}
			continue
		}
		if err := bookDividend(ctx, q, hh, id, l.owner, company, l, 0, now); err != nil {
			return err
		}
		res.DividendsBooked++
	}
	return nil
}

func (l line) entryIfAsked(status string) any {
	if status == "asked" && l.entry != nil {
		return *l.entry
	}
	return nil
}

func (l line) proposalIfAsked(status string) any {
	if status == "asked" && l.proposal != nil {
		return *l.proposal
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown payer"
	}
	return s
}

// bookDividend files a bank credit as the member's dividend income (and grosses up the TDS taken
// off it as a tax credit), and links it to the dividend row.
func bookDividend(ctx context.Context, q db.Q, hh, id, owner int64, company string, l line, tds int64, now time.Time) error {
	comp, err := ownerComponent(ctx, q, hh, owner)
	if err != nil {
		return err
	}
	divAcc, err := ledger.EnsureAccount(ctx, q, hh, "Income:Dividends:"+comp, "income", &owner)
	if err != nil {
		return err
	}
	var entry int64
	var reclass *int64
	if strings.HasPrefix(l.counterName, "Income:Dividends") {
		entry = *l.entry // already filed as a dividend
	} else if entry, reclass, err = moveTo(ctx, q, hh, l, divAcc, "Dividend from "+orUnknown(company), "dividend", now); err != nil {
		return err
	}
	var tdsEntry *int64
	if tds > 0 {
		tdsAcc, err := ledger.EnsureAccount(ctx, q, hh, "Assets:Tax-Credits:"+comp+":TDS", "asset", &owner)
		if err != nil {
			return err
		}
		e, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: l.date, CreatedBy: "system",
			Narration: "TDS on dividend from " + orUnknown(company),
			Postings:  []ledger.Posting{{AccountID: tdsAcc, Paise: tds}, {AccountID: divAcc, Paise: -tds}}})
		if err != nil {
			return err
		}
		tdsEntry = &e
	}
	_, err = q.Exec(ctx, `UPDATE dividend SET status = 'received', entry_id = $2, proposal_id = NULL, booked_entry_id = $3, tds_entry_id = $4,
		net_paise = $5::bigint, gross_paise = GREATEST(COALESCE(gross_paise, 0), $5::bigint + $6::bigint), tds_paise = $6::bigint, decided_at = now() WHERE id = $1`,
		id, entry, reclass, tdsEntry, l.paise, tds)
	if err != nil {
		return err
	}
	return resolveLike(ctx, q, hh, fmt.Sprintf("dividend_missing:%d", id))
}

// ---- IPOs ----

type ipoRow struct {
	id, member      int64
	company, key    string
	acctRef, status string
	applied         time.Time
	blocked         *int64
	shares          *int
	allotted        *int64
	allottedOn      *time.Time
	debited         *int64
	debitEntry      *int64
	releasedOn      *time.Time
}

func loadIPOs(ctx context.Context, q db.Q, hh int64, member *int64) ([]ipoRow, error) {
	rows, err := q.Query(ctx, `SELECT id, member_id, company, company_key, account_ref, status, applied_on, blocked_paise, shares_allotted,
		allotted_paise, allotted_on, debited_paise, debit_entry_id, released_on FROM ipo_application
		WHERE household_id = $1 AND ($2::bigint IS NULL OR member_id = $2) ORDER BY applied_on DESC, id DESC`, hh, member)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ipoRow, error) {
		var x ipoRow
		return x, r.Scan(&x.id, &x.member, &x.company, &x.key, &x.acctRef, &x.status, &x.applied, &x.blocked, &x.shares, &x.allotted,
			&x.allottedOn, &x.debited, &x.debitEntry, &x.releasedOn)
	})
}

func handleIPO(ctx context.Context, q db.Q, hh, member, raw int64, n Notice, sent time.Time, res *Result) error {
	key := Key(n.Name)
	when := sent
	if n.Date != nil && !n.Date.After(sent.AddDate(0, 0, 1)) {
		when = *n.Date // a future date is a mandate's end, not the event's
	}
	// Ensure the application (a bid seen only through its allotment still counts).
	_, err := q.Exec(ctx, `INSERT INTO ipo_application (household_id, member_id, company, company_key, account_ref, applied_on, blocked_paise, last_raw_event_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (household_id, member_id, company_key) DO NOTHING`,
		hh, member, n.Name, key, n.AccountRef, ds(when), func() any {
			if n.Kind == IPOApplied {
				return nz64(n.Paise)
			}
			return nil
		}(), raw)
	if err != nil {
		return err
	}
	res.IPOs++
	switch n.Kind {
	case IPOApplied:
		_, err = q.Exec(ctx, `UPDATE ipo_application SET blocked_paise = COALESCE(blocked_paise, $4),
			account_ref = CASE WHEN account_ref = '' THEN $5 ELSE account_ref END, last_raw_event_id = $6, updated_at = now()
			WHERE household_id = $1 AND member_id = $2 AND company_key = $3`, hh, member, key, nz64(n.Paise), n.AccountRef, raw)
	case IPOAllotted:
		_, err = q.Exec(ctx, `UPDATE ipo_application SET status = CASE WHEN status IN ('applied','not_allotted') THEN 'allotted' ELSE status END,
			shares_allotted = $4, allotted_paise = COALESCE($5, allotted_paise), allotted_on = COALESCE(allotted_on, $6),
			last_raw_event_id = $7, updated_at = now() WHERE household_id = $1 AND member_id = $2 AND company_key = $3`,
			hh, member, key, n.Shares, nz64(n.Paise), ds(when), raw)
	case IPONotAllotted:
		_, err = q.Exec(ctx, `UPDATE ipo_application SET status = CASE WHEN status = 'applied' THEN 'not_allotted' ELSE status END,
			shares_allotted = 0, allotted_on = COALESCE(allotted_on, $4), last_raw_event_id = $5, updated_at = now()
			WHERE household_id = $1 AND member_id = $2 AND company_key = $3`, hh, member, key, ds(when), raw)
	case IPOReleased:
		_, err = q.Exec(ctx, `UPDATE ipo_application SET status = CASE WHEN status IN ('applied','not_allotted') THEN 'released' ELSE status END,
			released_on = $4, last_raw_event_id = $5, updated_at = now() WHERE household_id = $1 AND member_id = $2 AND company_key = $3`,
			hh, member, key, ds(when), raw)
		if err == nil {
			err = resolveIPOCards(ctx, q, hh, member, key)
		}
	case IPODebited:
		_, err = q.Exec(ctx, `UPDATE ipo_application SET status = CASE WHEN status = 'applied' THEN 'allotted' ELSE status END,
			debited_paise = $4, allotted_on = COALESCE(allotted_on, $5), last_raw_event_id = $6, updated_at = now()
			WHERE household_id = $1 AND member_id = $2 AND company_key = $3`, hh, member, key, n.Paise, ds(when), raw)
	}
	return err
}

func resolveIPOCards(ctx context.Context, q db.Q, hh, member int64, key string) error {
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM ipo_application WHERE household_id = $1 AND member_id = $2 AND company_key = $3`, hh, member, key).Scan(&id)
	if err != nil {
		return err
	}
	return resolveLike(ctx, q, hh, fmt.Sprintf("ipo_blocked:%d:", id))
}

var ipoWordRe = regexp.MustCompile(`(?i)\bipo\b|\basba\b`)

// matchIPODebits books the debit for allotted shares as an investment (Assets:Investments:<owner>:IPO).
func matchIPODebits(ctx context.Context, q db.Q, hh int64, lines []line, now time.Time, res *Result) error {
	apps, err := loadIPOs(ctx, q, hh, nil)
	if err != nil {
		return err
	}
	for _, a := range apps {
		if a.debitEntry != nil || (a.status != "allotted" && a.status != "applied") {
			continue
		}
		var want []int64
		for _, v := range []*int64{a.debited, a.allotted} {
			if v != nil {
				want = append(want, *v)
			}
		}
		var cands []int
		for i, l := range lines {
			if l.paise >= 0 || l.owner != a.member || !l.uncategorized() || l.date.Before(a.applied) || l.date.After(a.applied.AddDate(0, 0, 20)) {
				continue
			}
			if a.acctRef != "" && l.last4 != "" && a.acctRef != l.last4 {
				continue
			}
			amt := -l.paise
			named := ipoWordRe.MatchString(l.text) && (match.TextScore(a.company, l.text) >= 0.5 || strings.Contains(strings.ToLower(l.text), a.key))
			exact := false
			for _, w := range want {
				exact = exact || w == amt
			}
			if a.blocked != nil && amt > *a.blocked {
				continue
			}
			if exact && (named || ipoWordRe.MatchString(l.text)) || named && a.status == "allotted" {
				cands = append(cands, i)
			}
		}
		if len(cands) != 1 {
			continue
		}
		l := lines[cands[0]]
		comp, err := ownerComponent(ctx, q, hh, a.member)
		if err != nil {
			return err
		}
		m := a.member
		acc, err := ledger.EnsureAccount(ctx, q, hh, "Assets:Investments:"+comp+":IPO", "asset", &m)
		if err != nil {
			return err
		}
		entry, _, err := moveTo(ctx, q, hh, l, acc, "Shares allotted in the "+a.company+" IPO", "ipo", now)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO ipo_settlement (entry_id, household_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, entry, hh); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE ipo_application SET status = 'allotted', debit_entry_id = $2, debited_paise = $3,
			allotted_on = COALESCE(allotted_on, $4), updated_at = now() WHERE id = $1`, a.id, entry, -l.paise, ds(l.date)); err != nil {
			return err
		}
		res.IPODebits++
	}
	return nil
}

// ---- review: cards that are due ----

func review(ctx context.Context, q db.Q, hh int64, lines []line, now time.Time, res *Result) error {
	today := day(now)
	// SIPs: last SIP date past its grace with nothing to show for it.
	sips, err := loadSIPs(ctx, q, hh, nil)
	if err != nil {
		return err
	}
	lastBank := map[int64]time.Time{}
	for _, l := range lines {
		if l.date.After(lastBank[l.owner]) {
			lastBank[l.owner] = l.date
		}
	}
	for _, s := range sips {
		if s.status != "active" || s.dom == nil || s.amount == nil {
			continue
		}
		due := dueIn(today, *s.dom)
		if today.Sub(due) < sipGrace*24*time.Hour {
			due = dueIn(today.AddDate(0, -1, 0), *s.dom)
		}
		if due.Before(s.firstSeen) || (s.nextDue != nil && due.Before(*s.nextDue)) || today.Sub(due) > 40*24*time.Hour {
			continue
		}
		if s.lastPaid != nil && !s.lastPaid.Before(due) {
			continue
		}
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sip_instalment WHERE sip_id = $1 AND due_on = $2)`, s.id, ds(due)).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		// Only when the member's bank lines are arriving past the date (else we just can't see it).
		if lb, ok := lastBank[s.member]; !ok || lb.Before(due.AddDate(0, 0, 2)) {
			continue
		}
		if _, err := recordInstalment(ctx, q, s, due, "missed", *s.amount, nil, nil, ""); err != nil {
			return err
		}
		res.Instalments++
		if err := sipCard(ctx, q, hh, s, due, "", false, res); err != nil {
			return err
		}
	}

	// Dividends that should have arrived.
	open, err := loadOpenDividends(ctx, q, hh)
	if err != nil {
		return err
	}
	for _, d := range open {
		if d.status != "expected" || d.payDate == nil {
			continue
		}
		late := today.Sub(*d.payDate) / (24 * time.Hour)
		if late < dividendGrace || late > 60 {
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE dividend SET status = 'missing' WHERE id = $1`, d.id); err != nil {
			return err
		}
		amt := ""
		switch {
		case d.net != nil:
			amt = Rupees(*d.net) + " "
		case d.gross != nil:
			amt = "about " + Rupees(*d.gross) + " "
		}
		m := d.member
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "dividend_missing",
			DedupeKey: fmt.Sprintf("dividend_missing:%d", d.id),
			Title:     fmt.Sprintf("%s's %sdividend hasn't reached your bank", d.company, amt),
			Payload: map[string]any{"dividend_id": d.id, "pay_date": ds(*d.payDate),
				"body": fmt.Sprintf("It was due by %s. Check the bank account on your demat with the registrar: a dividend sent to an old account bounces back to the company.", d.payDate.Format("2 Jan"))}})
		if ok {
			res.Cards++
		}
		if err != nil {
			return err
		}
	}

	// IPO money still blocked.
	apps, err := loadIPOs(ctx, q, hh, nil)
	if err != nil {
		return err
	}
	for _, a := range apps {
		if a.blocked == nil || a.releasedOn != nil {
			continue
		}
		var title, body, key string
		switch {
		case a.status == "not_allotted" && a.allottedOn != nil && today.Sub(*a.allottedOn) >= ipoGrace*24*time.Hour &&
			today.Sub(*a.allottedOn) <= 45*24*time.Hour:
			key = "not_allotted"
			title = fmt.Sprintf("%s still blocked for the %s IPO", Rupees(*a.blocked), a.company)
			body = fmt.Sprintf("You weren't allotted shares on %s, and I haven't seen the block released since. Banks must release it within a day; if your bank shows it blocked, ask them to revoke the UPI mandate.", a.allottedOn.Format("2 Jan"))
		case a.status == "allotted" && a.allottedOn != nil && today.Sub(*a.allottedOn) >= ipoGrace*24*time.Hour &&
			today.Sub(*a.allottedOn) <= 45*24*time.Hour && a.debited != nil && *a.debited < *a.blocked:
			key = "partly"
			title = fmt.Sprintf("%s of your %s IPO block may still be held", Rupees(*a.blocked-*a.debited), a.company)
			body = fmt.Sprintf("%s was debited for the shares allotted; the rest of the %s block should have been released by now.", Rupees(*a.debited), Rupees(*a.blocked))
		case a.status == "applied" && today.Sub(a.applied) >= ipoQuiet*24*time.Hour && today.Sub(a.applied) <= 60*24*time.Hour:
			key = "quiet"
			title = fmt.Sprintf("Did you get %s IPO shares? %s has been blocked since %s", a.company, Rupees(*a.blocked), a.applied.Format("2 Jan"))
			body = "No allotment, debit or release has reached your mail or SMS. Check the registrar's allotment status, or tell me what happened."
		default:
			continue
		}
		m := a.member
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "ipo_blocked",
			DedupeKey: fmt.Sprintf("ipo_blocked:%d:%s", a.id, key), Title: title,
			Payload: map[string]any{"ipo_id": a.id, "body": body, "stage": key, "blocked_paise": *a.blocked}})
		if ok {
			res.Cards++
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ---- answers from cards ----

func owned(ctx context.Context, q db.Q, table string, hh, member, id int64) error {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1 AND household_id = $2 AND member_id = $3)`, id, hh, member).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// StopSIP: the member says the SIP has ended; no more instalments are expected.
func StopSIP(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) error {
	if err := owned(ctx, q, "sip", hh, member, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE sip SET status = 'stopped', stopped_on = $2, next_due_on = NULL, updated_at = now() WHERE id = $1`,
		id, ds(day(now))); err != nil {
		return err
	}
	return resolveLike(ctx, q, hh, fmt.Sprintf("sip_missed:%d:", id))
}

// SIPWentThrough: the member says the month's instalment was paid after all.
func SIPWentThrough(ctx context.Context, q db.Q, hh, member, id int64, due time.Time) error {
	if err := owned(ctx, q, "sip", hh, member, id); err != nil {
		return err
	}
	list, err := loadSIPs(ctx, q, hh, &member)
	if err != nil {
		return err
	}
	for _, s := range list {
		if s.id == id {
			if _, err := q.Exec(ctx, `UPDATE sip_instalment SET status = 'paid', reason = 'member said so' WHERE sip_id = $1 AND due_on = $2`,
				id, ds(due)); err != nil {
				return err
			}
			_, err := recordInstalment(ctx, q, s, due, "paid", 0, nil, nil, "")
			if err != nil {
				return err
			}
			return resolveCard(ctx, q, member, fmt.Sprintf("sip_missed:%d:%s", id, ds(due)))
		}
	}
	return ErrNotFound
}

// AnswerDividend: yes books an asked credit as dividend income; no leaves it as it was.
func AnswerDividend(ctx context.Context, q db.Q, hh, member, id int64, yes bool, now time.Time) (string, error) {
	if err := owned(ctx, q, "dividend", hh, member, id); err != nil {
		return "", err
	}
	var status string
	var entry, prop *int64
	if err := q.QueryRow(ctx, `SELECT status, entry_id, proposal_id FROM dividend WHERE id = $1 FOR UPDATE`, id).Scan(&status, &entry, &prop); err != nil {
		return "", err
	}
	if !yes {
		if status == "received" {
			return "", ErrDecided
		}
		if _, err := q.Exec(ctx, `UPDATE dividend SET status = 'not_ours', entry_id = NULL, proposal_id = NULL, decided_at = now() WHERE id = $1`, id); err != nil {
			return "", err
		}
		return "Left as it was", resolveLike(ctx, q, hh, fmt.Sprintf("dividend_check:%d", id))
	}
	if status != "asked" {
		return "", ErrDecided
	}
	lines, err := bankLines(ctx, q, hh, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		return "", err
	}
	for _, l := range lines {
		if (entry != nil && l.entry != nil && *l.entry == *entry) || (prop != nil && l.proposal != nil && *l.proposal == *prop) {
			if _, err := q.Exec(ctx, `UPDATE dividend SET entry_id = NULL, proposal_id = NULL WHERE id = $1`, id); err != nil {
				return "", err
			}
			if err := bookDividend(ctx, q, hh, id, member, "", l, 0, now); err != nil {
				return "", err
			}
			return "Booked as dividend income", resolveLike(ctx, q, hh, fmt.Sprintf("dividend_check:%d", id))
		}
	}
	// Bank lines exclude rows already taken by this dividend; look it up directly.
	if entry != nil {
		var l line
		l.entry = entry
		if err := q.QueryRow(ctx, `SELECT r.legal_owner_member_id, COALESCE(r.last4, ''), e.entry_date, p.amount_paise, o.account_id, a.name
			FROM journal_entry e JOIN posting p ON p.entry_id = e.id JOIN account_registry r ON r.account_id = p.account_id
			JOIN posting o ON o.entry_id = e.id AND o.id <> p.id JOIN account a ON a.id = o.account_id WHERE e.id = $1 LIMIT 1`, *entry).
			Scan(&l.owner, &l.last4, &l.date, &l.paise, &l.counter, &l.counterName); err != nil {
			return "", err
		}
		if err := bookDividend(ctx, q, hh, id, member, "", l, 0, now); err != nil {
			return "", err
		}
		return "Booked as dividend income", resolveLike(ctx, q, hh, fmt.Sprintf("dividend_check:%d", id))
	}
	if prop != nil {
		var l line
		l.proposal = prop
		if err := q.QueryRow(ctx, `SELECT occurred_on, amount_paise FROM txn_proposal WHERE id = $1`, *prop).Scan(&l.date, &l.paise); err != nil {
			return "", err
		}
		l.owner = member
		if err := bookDividend(ctx, q, hh, id, member, "", l, 0, now); err != nil {
			return "", err
		}
		return "Booked as dividend income", resolveLike(ctx, q, hh, fmt.Sprintf("dividend_check:%d", id))
	}
	return "", ErrNotFound
}

// DividendNotMine: a missing dividend the member isn't owed (sold before the record date, say).
func DividendNotMine(ctx context.Context, q db.Q, hh, member, id int64) error {
	if err := owned(ctx, q, "dividend", hh, member, id); err != nil {
		return err
	}
	tag, err := q.Exec(ctx, `UPDATE dividend SET status = 'not_ours', decided_at = now() WHERE id = $1 AND status IN ('expected','missing')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrDecided
	}
	return resolveLike(ctx, q, hh, fmt.Sprintf("dividend_missing:%d", id))
}

// IPOReleasedNow: the member says the blocked money is free again.
func IPOReleasedNow(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) error {
	if err := owned(ctx, q, "ipo_application", hh, member, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE ipo_application SET status = CASE WHEN status IN ('applied','not_allotted') THEN 'released' ELSE status END,
		released_on = $2, updated_at = now() WHERE id = $1`, id, ds(day(now))); err != nil {
		return err
	}
	return resolveLike(ctx, q, hh, fmt.Sprintf("ipo_blocked:%d:", id))
}

// IPOWithdrawn: the member withdrew the bid (or it never went in).
func IPOWithdrawn(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) error {
	if err := owned(ctx, q, "ipo_application", hh, member, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE ipo_application SET status = 'withdrawn', released_on = COALESCE(released_on, $2), updated_at = now() WHERE id = $1`,
		id, ds(day(now))); err != nil {
		return err
	}
	return resolveLike(ctx, q, hh, fmt.Sprintf("ipo_blocked:%d:", id))
}
