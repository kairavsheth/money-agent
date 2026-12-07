package agent

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/cardstmt"
	"github.com/kairavsheth/money-agent/backend/oblig"
)

// cardStatements is the card_statements tool: each card the member can see with its latest bill
// (opened from the statement SMS, email or PDF), what was paid against it, the warning before paying
// only the minimum, and its reward points; then notices for cards not on file yet. All under the
// member's row-level security.
func (s *session) cardStatements(ctx context.Context) (any, error) {
	cards := []map[string]any{}
	unknown := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.institution, COALESCE(r.last4, ''), COALESCE(r.nickname, '') FROM account_registry r
			WHERE r.household_id = $1 AND r.kind = 'card' AND r.archived_at IS NULL ORDER BY r.institution, r.last4, r.id`, s.hh)
		if err != nil {
			return err
		}
		type card struct {
			id                int64
			inst, last4, nick string
		}
		var cs []card
		var c card
		if _, err := pgx.ForEachRow(rows, []any{&c.id, &c.inst, &c.last4, &c.nick}, func() error { cs = append(cs, c); return nil }); err != nil {
			return err
		}
		for _, c := range cs {
			d := map[string]any{"card": cardstmt.CardName(c.inst, c.last4)}
			if c.nick != "" {
				d["nickname"] = c.nick
			}
			// The latest bill for the card, and what was paid against it.
			var oid int64
			var status string
			var total *int64
			var due *string
			var matcher []byte
			var paid int64
			err := tx.QueryRow(ctx, `SELECT o.id, o.status, o.expected_paise, to_char(o.due_by, 'YYYY-MM-DD'), o.matcher,
				  COALESCE((SELECT SUM(p.amount_paise) FROM obligation_match m JOIN posting p ON p.entry_id = m.entry_id
				    JOIN account_registry r ON r.account_id = p.account_id AND r.id = $2
				    WHERE m.obligation_id = o.id AND p.amount_paise > 0), 0)::bigint
				FROM obligation o WHERE o.household_id = $1 AND o.kind = 'card_bill' AND o.status <> 'cancelled'
				  AND (o.matcher->>'registry_id')::bigint = $2
				ORDER BY o.due_by DESC NULLS LAST, o.id DESC LIMIT 1`, s.hh, c.id).Scan(&oid, &status, &total, &due, &matcher, &paid)
			if err != nil && err != pgx.ErrNoRows {
				return err
			}
			if err == nil {
				var m struct {
					MinimumPaise *int64 `json:"minimum_paise"`
				}
				_ = json.Unmarshal(matcher, &m)
				b := map[string]any{"due_id": oid, "status": status, "paid_so_far": Rupees(paid)}
				if total != nil {
					b["total_due"] = Rupees(*total)
					if *total > paid && status != "closed" {
						b["still_due"] = Rupees(*total - paid)
					}
				}
				if m.MinimumPaise != nil {
					b["minimum_due"] = Rupees(*m.MinimumPaise)
				}
				if due != nil {
					b["due_by"] = *due
					if n, ok := s.daysLeft(*due); ok && status != "closed" {
						b["days_left"] = n
					}
				}
				if status != "closed" {
					if w, _ := oblig.MinimumWarning(total, m.MinimumPaise, paid); w != "" {
						b["warning"] = w
					}
				}
				d["latest_bill"] = b
			}
			// Where the latest statement came from.
			var from, on string
			err = tx.QueryRow(ctx, `SELECT src, to_char(at AT TIME ZONE 'Asia/Kolkata', 'YYYY-MM-DD') FROM (
				  SELECT CASE source WHEN 'email' THEN 'email' ELSE 'SMS' END AS src, created_at AS at FROM card_statement WHERE registry_id = $1
				  UNION ALL SELECT 'statement file', imported_at FROM statement_import WHERE registry_id = $1) x
				ORDER BY at DESC LIMIT 1`, c.id).Scan(&from, &on)
			if err != nil && err != pgx.ErrNoRows {
				return err
			}
			if err == nil {
				d["statement_from"], d["statement_seen_on"] = from, on
			}
			if pts, err := latestPoints(ctx, tx, s, "registry_id = $1", c.id); err != nil {
				return err
			} else if pts != nil {
				d["reward_points"] = pts
			}
			cards = append(cards, d)
		}
		// Notices naming a card that isn't on file.
		rows, err = tx.Query(ctx, `SELECT DISTINCT ON (institution, COALESCE(last4, '')) institution, COALESCE(last4, ''),
			  to_char(due_date, 'YYYY-MM-DD'), total_due_paise, minimum_due_paise
			FROM card_statement WHERE household_id = $1 AND registry_id IS NULL AND created_at > now() - interval '120 days'
			ORDER BY institution, COALESCE(last4, ''), created_at DESC`, s.hh)
		if err != nil {
			return err
		}
		var inst, last4 string
		var due *string
		var total, minimum *int64
		if _, err := pgx.ForEachRow(rows, []any{&inst, &last4, &due, &total, &minimum}, func() error {
			u := map[string]any{"card": cardstmt.CardName(inst, last4), "not_on_file": true}
			if total != nil {
				u["total_due"] = Rupees(*total)
			}
			if minimum != nil {
				u["minimum_due"] = Rupees(*minimum)
			}
			if due != nil {
				u["due_by"] = *due
				if n, ok := s.daysLeft(*due); ok {
					u["days_left"] = n
				}
			}
			unknown = append(unknown, u)
			return nil
		}); err != nil {
			return err
		}
		return nil
	})
	out := map[string]any{"today": s.today().Format("2006-01-02"), "cards": cards}
	if len(unknown) > 0 {
		out["cards_not_on_file"] = unknown
	}
	return out, err
}

// latestPoints is a card's latest reward points notice.
func latestPoints(ctx context.Context, tx pgx.Tx, s *session, where string, arg any) (map[string]any, error) {
	var bal, exp *int64
	var on *string
	err := tx.QueryRow(ctx, `SELECT balance_points, expiring_points, to_char(expires_on, 'YYYY-MM-DD') FROM reward_points
		WHERE `+where+` ORDER BY stated_at DESC, id DESC LIMIT 1`, arg).Scan(&bal, &exp, &on)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := map[string]any{}
	if bal != nil {
		p["balance"] = cardstmt.Count(*bal)
	}
	if exp != nil && *exp > 0 && on != nil {
		p["expiring"] = cardstmt.Count(*exp)
		p["expire_on"] = *on
		if n, ok := s.daysLeft(*on); ok {
			p["days_left"] = n
		}
	}
	return p, nil
}
