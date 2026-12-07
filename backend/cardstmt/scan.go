package cardstmt

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// KindPointsExpiring is the inbox kind for reward points about to lapse (migration 083).
const KindPointsExpiring = "reward_points_expiring"

// Points warnings, in days before they expire.
const pointsFirstWarn, pointsLastWarn = 30, 7

// scanBatch bounds one pass; the cursor carries on next tick.
const scanBatch = 2000

// Result counts one Scan.
type Result struct {
	Read       int `json:"read"`
	Statements int `json:"statements"`
	Points     int `json:"points"`
	Warned     int `json:"warned"`
}

// Scan reads the household's new SMS, notifications and emails (by a cursor over raw_event, so a
// backfill's older messages are read too) for card statements and reward points, keeps what it
// finds, then warns about points expiring within 30 and 7 days. q is the system pool. Idempotent.
func Scan(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	var cur int64
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT last_raw_event_id FROM card_notice_cursor WHERE household_id = $1), 0)`,
		hh).Scan(&cur); err != nil {
		return res, err
	}
	type ev struct {
		id       int64
		member   *int64
		source   string
		sender   string
		body     string
		received time.Time
	}
	rows, err := q.Query(ctx, `SELECT id, member_id, source, COALESCE(sender, ''), body_redacted, received_at FROM raw_event
		WHERE household_id = $1 AND id > $2 AND source IN ('sms','notification','email') ORDER BY id LIMIT $3`, hh, cur, scanBatch)
	if err != nil {
		return res, err
	}
	var evs []ev
	var e ev
	if _, err := pgx.ForEachRow(rows, []any{&e.id, &e.member, &e.source, &e.sender, &e.body, &e.received}, func() error {
		evs = append(evs, e)
		return nil
	}); err != nil {
		return res, err
	}
	for _, e := range evs {
		cur = e.id
		res.Read++
		n, ok := Read(e.body, e.sender, e.received)
		if !ok {
			continue
		}
		reg, err := findCard(ctx, q, hh, n.Institution, n.Last4)
		if err != nil {
			return res, err
		}
		if s := n.Statement; s != nil {
			stmtDate := s.StatementDate
			if stmtDate == nil {
				d := day(e.received)
				stmtDate = &d
			}
			tag, err := q.Exec(ctx, `INSERT INTO card_statement (household_id, member_id, registry_id, institution, last4,
				statement_date, due_date, total_due_paise, minimum_due_paise, source, raw_event_id)
				VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, $8, $9, $10, $11) ON CONFLICT (raw_event_id) DO NOTHING`,
				hh, e.member, reg, n.Institution, n.Last4, stmtDate, s.DueDate, s.TotalPaise, s.MinimumPaise, e.source, e.id)
			if err != nil {
				return res, fmt.Errorf("card statement: %w", err)
			}
			res.Statements += int(tag.RowsAffected())
		}
		if p := n.Points; p != nil {
			tag, err := q.Exec(ctx, `INSERT INTO reward_points (household_id, member_id, registry_id, institution, last4,
				balance_points, expiring_points, expires_on, source, raw_event_id, stated_at)
				VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, $8, $9, $10, $11) ON CONFLICT (raw_event_id) DO NOTHING`,
				hh, e.member, reg, n.Institution, n.Last4, p.Balance, p.Expiring, p.ExpiresOn, e.source, e.id, e.received)
			if err != nil {
				return res, fmt.Errorf("reward points: %w", err)
			}
			res.Points += int(tag.RowsAffected())
		}
	}
	if len(evs) > 0 {
		if _, err := q.Exec(ctx, `INSERT INTO card_notice_cursor (household_id, last_raw_event_id) VALUES ($1, $2)
			ON CONFLICT (household_id) DO UPDATE SET last_raw_event_id = EXCLUDED.last_raw_event_id, updated_at = now()`,
			hh, cur); err != nil {
			return res, err
		}
	}
	// A card added since a notice arrived: tie the notice to it.
	for _, t := range []string{"card_statement", "reward_points"} {
		if _, err := q.Exec(ctx, `UPDATE `+t+` c SET registry_id = r.id FROM account_registry r
			WHERE c.household_id = $1 AND c.registry_id IS NULL AND c.last4 IS NOT NULL
			  AND r.household_id = c.household_id AND r.kind = 'card' AND r.last4 = c.last4
			  AND r.id = (SELECT r2.id FROM account_registry r2 WHERE r2.household_id = c.household_id AND r2.kind = 'card'
			    AND r2.last4 = c.last4 ORDER BY (c.institution <> '' AND r2.institution ILIKE '%' || split_part(c.institution, ' ', 1) || '%') DESC, r2.id LIMIT 1)`,
			hh); err != nil {
			return res, err
		}
	}
	n, err := warnExpiring(ctx, q, hh, now)
	res.Warned = n
	return res, err
}

// findCard is the household's card with these last 4 digits (the one from the same bank first).
func findCard(ctx context.Context, q db.Q, hh int64, inst, last4 string) (*int64, error) {
	if last4 == "" {
		return nil, nil
	}
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM account_registry WHERE household_id = $1 AND kind = 'card' AND last4 = $2
		ORDER BY ($3 <> '' AND institution ILIKE '%' || split_part($3, ' ', 1) || '%') DESC, id LIMIT 1`, hh, last4, inst).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// warnExpiring opens a card for each card's latest points notice whose points expire within 30 days,
// and again within 7, for the card's manager (else whoever got the message).
func warnExpiring(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	t := day(now)
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (institution, COALESCE(last4, '')) id, registry_id, member_id, institution,
		  COALESCE(last4, ''), expiring_points, expires_on, balance_points
		FROM reward_points WHERE household_id = $1 AND stated_at >= $2::date - 400
		ORDER BY institution, COALESCE(last4, ''), stated_at DESC, id DESC`, hh, t)
	if err != nil {
		return 0, err
	}
	type pts struct {
		id                int64
		reg, member       *int64
		inst, last4       string
		expiring, balance *int64
		expires           *time.Time
	}
	var ps []pts
	var p pts
	if _, err := pgx.ForEachRow(rows, []any{&p.id, &p.reg, &p.member, &p.inst, &p.last4, &p.expiring, &p.expires, &p.balance}, func() error {
		ps = append(ps, p)
		return nil
	}); err != nil {
		return 0, err
	}
	opened := 0
	for _, p := range ps {
		if p.expiring == nil || *p.expiring == 0 || p.expires == nil {
			continue
		}
		days := int(p.expires.Sub(t).Hours() / 24)
		stage := ""
		switch {
		case days < 0:
			continue
		case days <= pointsLastWarn:
			stage = fmt.Sprintf("%dd", pointsLastWarn)
		case days <= pointsFirstWarn:
			stage = fmt.Sprintf("%dd", pointsFirstWarn)
		default:
			continue
		}
		member := p.member
		if p.reg != nil {
			var m int64
			if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT member_id FROM account_access WHERE registry_id = r.id AND role = 'manager'
				ORDER BY member_id LIMIT 1), r.legal_owner_member_id) FROM account_registry r WHERE r.id = $1`, *p.reg).Scan(&m); err != nil {
				return opened, err
			}
			member = &m
		}
		card := CardName(p.inst, p.last4)
		title := fmt.Sprintf("%s reward points on your %s expire %s", Count(*p.expiring), card, p.expires.Format("2 Jan"))
		isNew, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: member, Kind: KindPointsExpiring,
			DedupeKey: fmt.Sprintf("reward_expiring:%s:%s:%s:%s", strings.ToLower(p.inst), p.last4, p.expires.Format("2006-01-02"), stage),
			Title:     title,
			Payload: map[string]any{"reward_points_id": p.id, "registry_id": p.reg, "card": card, "expiring_points": *p.expiring,
				"balance_points": p.balance, "expires_on": p.expires.Format("2006-01-02"), "days_left": days, "stage": stage}})
		if err != nil {
			return opened, err
		}
		if isNew {
			opened++
		}
	}
	return opened, nil
}

// CardName is "HDFC Bank card ending 1234" (as much as is known).
func CardName(inst, last4 string) string {
	s := strings.TrimSpace(inst + " card")
	if inst == "" {
		s = "Card"
	}
	if last4 != "" {
		s += " ending " + last4
	}
	return s
}

// Count writes a count with Indian grouping: 12,34,567.
func Count(n int64) string {
	s := fmt.Sprint(n)
	if len(s) <= 3 {
		return s
	}
	head, tail := s[:len(s)-3], s[len(s)-3:]
	var parts []string
	for len(head) > 2 {
		parts = append([]string{head[len(head)-2:]}, parts...)
		head = head[:len(head)-2]
	}
	if head != "" {
		parts = append([]string{head}, parts...)
	}
	return strings.Join(parts, ",") + "," + tail
}

func day(t time.Time) time.Time {
	ist := t.In(time.FixedZone("IST", 5*3600+1800))
	return time.Date(ist.Year(), ist.Month(), ist.Day(), 0, 0, 0, 0, time.UTC)
}
