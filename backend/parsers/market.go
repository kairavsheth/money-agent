package parsers

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/orders"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// A broker's, exchange's, registrar's or fund house's own mail ("SIP debit intimation", "IPO bid
// reported to the exchange", "withdrawal processed") is about money a bank moves, and the bank's own
// alert or statement line is the transaction. Reading the mail as a payment counted it twice, on the
// wrong account (Kairav 2026-12-16: "why not match these with the bank txns and add as context? we may
// miss something if we ignore"). So it is kept as a money_notice: matched to the bank's payment of the
// same amount as context on it, and asked about only when no bank line shows up.

const (
	// NoticeDaysBefore / NoticeDaysAfter: a bank line from this many days before the mail's date to this
	// many after (a "will be debited" notice comes first; an intimation, after).
	NoticeDaysBefore = 5
	NoticeDaysAfter  = 5
	// NoticeWaitDays: a notice with no bank line is asked about this many days after its date, when
	// a late SMS or the month's statement has had time to come.
	NoticeWaitDays = 10
	// NoticeAskDays: older notices (a backfill's) are left unmatched without a card.
	NoticeAskDays = 45
)

// MarketMail reports whether an event is a market sender's own mail.
func MarketMail(channel, sender string) bool {
	return channel == "email" && docread.FromAny(sender, docread.MarketSenders)
}

var (
	reSIP      = regexp.MustCompile(`(?i)\bsip\b|systematic investment`)
	reIPO      = regexp.MustCompile(`(?i)\bipo\b|\basba\b|\bbid\b`)
	reWithdraw = regexp.MustCompile(`(?i)withdraw|pay\s*-?\s*out|redemption|redeemed`)
	rePayIn    = regexp.MustCompile(`(?i)add(?:ed)?\s+(?:funds|money)|pay\s*-?\s*in|funds?\s+(?:added|received)`)
)

// noticeKind is what the mail says happened, in words for the payment page.
func noticeKind(text string) string {
	switch {
	case reSIP.MatchString(text):
		return "sip"
	case reIPO.MatchString(text):
		return "ipo"
	case reWithdraw.MatchString(text):
		return "withdrawal"
	case rePayIn.MatchString(text):
		return "pay_in"
	}
	return "other"
}

// saveNotice keeps a market mail's reading as a notice to match, instead of a payment.
func saveNotice(ctx context.Context, q db.Q, hh, member, raw int64, sender, text string, p capture.Parsed, received time.Time) error {
	on := received
	switch {
	case p.OccurredAt != nil:
		on = *p.OccurredAt
	case p.PrintedDate != nil:
		on = *p.PrintedDate
	}
	_, err := q.Exec(ctx, `INSERT INTO money_notice (raw_event_id, household_id, member_id, amount_paise, direction, notice_on,
			kind, broker, about)
		VALUES ($1, $2, $3, $4, $5, $6::date, $7, $8, NULLIF($9, '')) ON CONFLICT (raw_event_id) DO NOTHING`,
		raw, hh, member, p.AmountPaise, p.Direction, on.In(capture.IST).Format("2006-01-02"), noticeKind(text),
		orders.Merchant(sender), strings.TrimSpace(p.Counterparty))
	return err
}

// NoticeStats is one MatchNotices run.
type NoticeStats struct {
	Linked int `json:"linked"`
	Asked  int `json:"asked"`
}

// MatchNotices links each waiting market notice to the bank's payment of its amount: a payment of the
// mail's member first, else the household's only one. The amount decides, not the direction (a
// broker's "withdrawal" is a credit at the bank, and readers flip it). Linked, the mail is context on
// the payment (its source trail and a "Broker says" line); after NoticeWaitDays without a bank line,
// a recent notice becomes a notice_unmatched card. q: the owner role.
func MatchNotices(ctx context.Context, q db.Q, hh int64, now time.Time) (NoticeStats, error) {
	var st NoticeStats
	// Unmatched notices keep looking too: a statement read late can still bring the bank line.
	rows, err := q.Query(ctx, `SELECT raw_event_id, member_id, amount_paise, direction, notice_on, kind, broker, COALESCE(about, ''),
			status = 'unmatched'
		FROM money_notice WHERE household_id = $1 AND status IN ('waiting','unmatched') ORDER BY notice_on, raw_event_id`, hh)
	if err != nil {
		return st, err
	}
	type notice struct {
		raw, member, paise  int64
		dir                 string
		on                  time.Time
		kind, broker, about string
		late                bool
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (notice, error) {
		var n notice
		return n, r.Scan(&n.raw, &n.member, &n.paise, &n.dir, &n.on, &n.kind, &n.broker, &n.about, &n.late)
	})
	if err != nil {
		return st, err
	}
	today := now.In(capture.IST)
	for _, n := range list {
		pid, several, err := noticePayment(ctx, q, hh, n.member, n.paise, n.dir, n.on)
		if err != nil {
			return st, err
		}
		if pid != 0 {
			if _, err := q.Exec(ctx, `UPDATE money_notice SET status = 'linked', proposal_id = $2, updated_at = $3 WHERE raw_event_id = $1`,
				n.raw, pid, now); err != nil {
				return st, err
			}
			if _, err := q.Exec(ctx, `INSERT INTO proposal_evidence (proposal_id, raw_event_id, household_id, kind)
				VALUES ($1, $2, $3, 'broker_mail') ON CONFLICT DO NOTHING`, pid, n.raw, hh); err != nil {
				return st, err
			}
			// A card asked before the bank line came is settled.
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = $3
				WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, fmt.Sprintf("notice_unmatched:%d", n.raw), now); err != nil {
				return st, err
			}
			st.Linked++
			continue
		}
		if n.late || today.Sub(n.on) < NoticeWaitDays*24*time.Hour {
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE money_notice SET status = 'unmatched', updated_at = $2 WHERE raw_event_id = $1`, n.raw, now); err != nil {
			return st, err
		}
		if today.Sub(n.on) > NoticeAskDays*24*time.Hour {
			continue
		}
		m := n.member
		title := fmt.Sprintf("%s mailed about %s on %s, but no bank payment shows it", n.broker, splitwise.Rupees(n.paise), n.on.Format("2 Jan"))
		body := noticeBody(n.kind, n.broker, n.about)
		if several {
			title = fmt.Sprintf("%s mailed about %s on %s, and several bank payments could be it", n.broker, splitwise.Rupees(n.paise), n.on.Format("2 Jan"))
			body = fmt.Sprintf("More than one payment of %s around that day could be the one %s's mail is about, so it isn't linked to any. "+
				"Nothing is booked from the mail itself.", splitwise.Rupees(n.paise), n.broker)
		}
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "notice_unmatched",
			DedupeKey: fmt.Sprintf("notice_unmatched:%d", n.raw),
			Title:     title,
			Payload: map[string]any{"raw_event_id": n.raw, "amount_paise": n.paise, "notice_on": n.on.Format("2006-01-02"),
				"kind": n.kind, "about": n.about, "body": body}}); err != nil {
			return st, err
		}
		st.Asked++
	}
	return st, nil
}

func noticeBody(kind, broker, about string) string {
	what := map[string]string{"sip": "an SIP payment", "ipo": "an IPO application", "withdrawal": "a withdrawal to your bank",
		"pay_in": "money added to your broker account"}[kind]
	if what == "" {
		what = "money moving"
	}
	if about != "" {
		what += " (" + about + ")"
	}
	return fmt.Sprintf("%s's mail is about %s, but no bank SMS, alert or statement line of that amount has come. "+
		"If the money did move, the bank's statement will bring it; if it didn't, the SIP or order may have failed.", broker, what)
}

// noticePayment picks the bank's payment a notice is about: not another market mail's, not already
// another notice's, the mail's member's own first.
func noticePayment(ctx context.Context, q db.Q, hh, member, paise int64, dir string, on time.Time) (id int64, several bool, err error) {
	rows, err := q.Query(ctx, `SELECT p.id, COALESCE(p.member_id, 0) = $5, p.direction = $6
		FROM txn_proposal p JOIN raw_event re ON re.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.status <> 'rejected' AND p.amount_paise = $2
		  AND p.occurred_on BETWEEN $3::date - $7::int AND $3::date + $8::int
		  AND NOT (re.source = 'email' AND re.sender ~* $4)
		  AND NOT EXISTS (SELECT 1 FROM money_notice o WHERE o.proposal_id = p.id)
		ORDER BY abs(p.occurred_on - $3::date), p.id`,
		hh, paise, on.Format("2006-01-02"), MarketMailPattern, member, dir, NoticeDaysBefore, NoticeDaysAfter)
	if err != nil {
		return 0, false, err
	}
	type cand struct {
		id        int64
		own, same bool
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.id, &c.own, &c.same)
	})
	if err != nil {
		return 0, false, err
	}
	pick := func(keep func(cand) bool) []cand {
		var out []cand
		for _, c := range cs {
			if keep(c) {
				out = append(out, c)
			}
		}
		return out
	}
	for _, set := range [][]cand{pick(func(c cand) bool { return c.own && c.same }), pick(func(c cand) bool { return c.own }), cs} {
		if len(set) == 1 {
			return set[0].id, false, nil
		}
		if len(set) > 1 {
			return 0, true, nil // several fit: wait (a later bank line or statement may not settle it, but a guess is worse)
		}
	}
	return 0, false, nil
}

// MarketMailPattern matches a market sender's address in raw_event.sender (Postgres ~*).
var MarketMailPattern = func() string {
	var ds []string
	for _, d := range docread.MarketSenders {
		ds = append(ds, regexp.QuoteMeta(d))
	}
	return `[@.](` + strings.Join(ds, "|") + `)>?\s*$`
}()

// NoticeFromProposal turns a payment that was read from a market mail (before such mail became
// notices) into its notice. The payment itself is set aside by the caller.
func NoticeFromProposal(ctx context.Context, q db.Q, proposal int64) error {
	var hh, member, raw, paise int64
	var dir, sender, text, about string
	var on time.Time
	err := q.QueryRow(ctx, `SELECT p.household_id, COALESCE(p.member_id, pa.member_id), p.raw_event_id, p.amount_paise, p.direction,
			COALESCE(re.sender, ''), re.body_redacted, COALESCE(p.counterparty, ''), p.occurred_on
		FROM txn_proposal p JOIN raw_event re ON re.id = p.raw_event_id LEFT JOIN parse_attempt pa ON pa.raw_event_id = p.raw_event_id
		WHERE p.id = $1`, proposal).Scan(&hh, &member, &raw, &paise, &dir, &sender, &text, &about, &on)
	if err != nil {
		return err
	}
	return saveNotice(ctx, q, hh, member, raw, sender, text, capture.Parsed{AmountPaise: paise, Direction: dir, Counterparty: about,
		OccurredAt: &on}, on)
}
