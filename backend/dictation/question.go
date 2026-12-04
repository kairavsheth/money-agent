package dictation

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Window is the period a question asks about: [From, To).
func Window(scope string, today time.Time) (from, to time.Time, label string) {
	d := dateOf(today)
	switch scope {
	case "today":
		return d, d.AddDate(0, 0, 1), "today"
	case "week":
		off := (int(d.Weekday()) + 6) % 7 // Monday starts the week
		return d.AddDate(0, 0, -off), d.AddDate(0, 0, 1), "this week"
	case "last_month":
		first := time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, IST)
		return first.AddDate(0, -1, 0), first, "last month"
	case "year":
		// The financial year, April to March.
		y := d.Year()
		if d.Month() < time.April {
			y--
		}
		return time.Date(y, time.April, 1, 0, 0, 0, 0, IST), d.AddDate(0, 0, 1), "this financial year"
	default:
		return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, IST), d.AddDate(0, 0, 1), "this month"
	}
}

// mineSQL: the entries that are the member's spending. An entry is theirs when its attribution says
// they spent it or it was for them, or (no attribution yet) it was paid from an account they own;
// its category moves and Splitwise reclasses (same raw event) and reversals count with it. Run as
// the member, so row-level security hides anything they may not see.
const mineSQL = `WITH own AS (
	SELECT e.id, e.raw_event_id FROM journal_entry e
	WHERE e.entry_date >= $1::date - 7 AND e.entry_date < $2::date + 7
	  AND (EXISTS (SELECT 1 FROM txn_attribution t WHERE t.entry_id = e.id AND app_member() IN (t.spent_by_member_id, t.spent_for_member_id))
	       OR (NOT EXISTS (SELECT 1 FROM txn_attribution t WHERE t.entry_id = e.id)
	           AND EXISTS (SELECT 1 FROM posting x JOIN account_registry r ON r.account_id = x.account_id
	                       WHERE x.entry_id = e.id AND r.legal_owner_member_id = app_member())))),
mine AS (
	SELECT id FROM own
	UNION SELECT e.id FROM journal_entry e JOIN own o ON e.raw_event_id = o.raw_event_id WHERE o.raw_event_id IS NOT NULL
	UNION SELECT e.id FROM journal_entry e JOIN own o ON e.reverses_id = o.id)
SELECT COALESCE(sum(p.amount_paise), 0)::bigint, count(DISTINCT e.id)
FROM posting p JOIN account a ON a.id = p.account_id JOIN journal_entry e ON e.id = p.entry_id
WHERE a.kind = 'expense' AND e.entry_date >= $1::date AND e.entry_date < $2::date AND e.id IN (SELECT id FROM mine)
  AND ($3::text = '' OR a.name ILIKE '%' || $3 || '%' OR a.name = $4)`

// tripSQL: everything visible to the member that is tagged to the context (and its category moves).
const tripSQL = `WITH tagged AS (
	SELECT e.id, e.raw_event_id FROM journal_entry e JOIN txn_context t ON t.entry_id = e.id WHERE t.context_id = $1),
trip AS (
	SELECT id FROM tagged
	UNION SELECT e.id FROM journal_entry e JOIN tagged g ON e.raw_event_id = g.raw_event_id WHERE g.raw_event_id IS NOT NULL
	UNION SELECT e.id FROM journal_entry e JOIN tagged g ON e.reverses_id = g.id)
SELECT COALESCE(sum(p.amount_paise), 0)::bigint, count(DISTINCT p.entry_id)
FROM posting p JOIN account a ON a.id = p.account_id
WHERE a.kind = 'expense' AND p.entry_id IN (SELECT id FROM trip)`

// answer computes a question's answer from the ledger, as the member. No model is involved.
func (s *Service) answer(ctx context.Context, c capture.Caller, in Intent, at time.Time) (map[string]any, error) {
	if s.App == nil {
		return nil, fmt.Errorf("dictation: no member pool to answer questions")
	}
	out := map[string]any{}
	err := db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		var total int64
		var n int
		if in.Scope == "trip" {
			var cid int64
			var name string
			err := tx.QueryRow(ctx, `SELECT c.id, c.name FROM context c
				WHERE c.status = 'active' AND (c.starts_on IS NULL OR c.starts_on <= $1::date)
				  AND (c.ends_on IS NULL OR c.ends_on >= $1::date - 3)
				  AND (EXISTS (SELECT 1 FROM context_member m WHERE m.context_id = c.id AND m.member_id = app_member())
				       OR NOT EXISTS (SELECT 1 FROM context_member m WHERE m.context_id = c.id AND m.member_id IS NOT NULL))
				ORDER BY c.starts_on DESC NULLS LAST, c.id DESC LIMIT 1`, ymd(dateOf(at))).Scan(&cid, &name)
			if err == pgx.ErrNoRows {
				out["answer"] = "There's no active trip right now."
				out["found"] = false
				return nil
			}
			if err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, tripSQL, cid).Scan(&total, &n); err != nil {
				return err
			}
			out["context_id"], out["context"] = cid, name
			out["total_paise"], out["entries"] = total, n
			out["answer"] = fmt.Sprintf("%s so far on %s (%d entries).", splitwise.Rupees(total), name, n)
			return nil
		}
		from, to, label := Window(in.Scope, at)
		word := strings.TrimSpace(in.Category)
		cat := ""
		if word != "" {
			cat = CategoryFor(word)
		}
		if err := tx.QueryRow(ctx, mineSQL, ymd(from), ymd(to), word, cat).Scan(&total, &n); err != nil {
			return err
		}
		what := "spent " + label
		if word != "" {
			what = "spent on " + word + " " + label
		}
		out["from"], out["to"] = ymd(from), ymd(to.AddDate(0, 0, -1))
		out["total_paise"], out["entries"] = total, n
		if word != "" {
			out["category"] = word
		}
		out["answer"] = fmt.Sprintf("%s %s.", splitwise.Rupees(total), what)
		return nil
	})
	return out, err
}

// Spent is what the member spent in [from, to), counted as questions count it. tx must run as the
// member (row-level security decides what is theirs to see).
func Spent(ctx context.Context, tx pgx.Tx, from, to time.Time) (total int64, entries int, err error) {
	err = tx.QueryRow(ctx, mineSQL, ymd(from), ymd(to), "", "").Scan(&total, &entries)
	return total, entries, err
}
