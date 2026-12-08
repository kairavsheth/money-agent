// Package agent is the money agent that reasons on its own: a tool-using model loop (through the
// router) over the household's records. It answers members' questions (Ask, card replies) and runs
// passes from /tick (after new transactions, every evening, every week) that write cards.
//
// The model never computes a figure: every total, count and change comes from a tool, and an
// answer that names a rupee figure no tool returned is sent back (Check). Reads run as the member,
// under row-level security. Writes are context-lane only (cards, context tags, notes), each one
// logged to agent_log with what undoes it.
package agent

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/home"
)

// Txn is one transaction as the agent sees it: every entry of one raw event (first posting,
// category move, Splitwise reclass) folded into one, like History.
type Txn struct {
	EntryID     int64
	Date        time.Time
	Narration   string
	Category    string // full account name, "" for a transfer
	Account     string // asset or liability account the money moved in
	Kind        string // spend | income | transfer
	AmountPaise int64  // always positive
	Member      string // who spent it, when known
	Contexts    []string
	CreatedAt   time.Time
}

// txnSQL runs as the member: row-level security leaves only what they may see.
const txnSQL = `WITH e AS (
	SELECT e.id, e.entry_date, e.narration, e.created_at, COALESCE('r' || e.raw_event_id, 'e' || e.id) AS grp
	FROM journal_entry e WHERE e.entry_date >= $1::date AND e.entry_date < $2::date),
p AS (
	SELECT e.grp, a.name, a.kind, sum(p.amount_paise)::bigint AS amt
	FROM e JOIN posting p ON p.entry_id = e.id JOIN account a ON a.id = p.account_id
	GROUP BY e.grp, a.name, a.kind HAVING sum(p.amount_paise) <> 0),
head AS (SELECT DISTINCT ON (grp) grp, id, entry_date, narration, created_at FROM e ORDER BY grp, id),
rows AS (
	SELECT h.grp, h.id, h.entry_date, h.narration, h.created_at,
		COALESCE((SELECT name FROM p WHERE p.grp = h.grp AND kind IN ('expense','income') ORDER BY abs(amt) DESC, name LIMIT 1), '') AS cat,
		COALESCE((SELECT sum(amt) FROM p WHERE p.grp = h.grp AND kind = 'expense'), 0)::bigint AS spend,
		COALESCE((SELECT -sum(amt) FROM p WHERE p.grp = h.grp AND kind = 'income'), 0)::bigint AS income,
		COALESCE((SELECT sum(amt) FROM p WHERE p.grp = h.grp AND amt > 0), 0)::bigint AS moved,
		COALESCE((SELECT name FROM p WHERE p.grp = h.grp AND kind IN ('asset','liability') ORDER BY abs(amt) DESC, name LIMIT 1), '') AS acct,
		ARRAY(SELECT DISTINCT c.name FROM e e2 JOIN txn_context t ON t.entry_id = e2.id JOIN context c ON c.id = t.context_id
		      WHERE e2.grp = h.grp ORDER BY c.name) AS ctxs,
		(SELECT m.display_name FROM e e2 JOIN txn_attribution t ON t.entry_id = e2.id JOIN member m ON m.id = t.spent_by_member_id
		 WHERE e2.grp = h.grp ORDER BY e2.id LIMIT 1) AS who
	FROM head h)
SELECT id, entry_date, narration, cat, spend, income, moved, acct, ctxs, COALESCE(who, ''), created_at FROM rows
WHERE moved <> 0
  AND EXISTS (SELECT 1 FROM p WHERE p.grp = rows.grp AND p.name NOT LIKE 'Assets:Splitwise:%') ORDER BY entry_date DESC, id DESC LIMIT $3`

// maxTxns bounds one load; a household's year is a few thousand.
const maxTxns = 20000

// LoadTxns reads the member's transactions dated in [from, to). tx must run as the member.
func LoadTxns(ctx context.Context, tx pgx.Tx, from, to time.Time) ([]Txn, error) {
	rows, err := tx.Query(ctx, txnSQL, from.Format("2006-01-02"), to.Format("2006-01-02"), maxTxns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Txn
	for rows.Next() {
		var t Txn
		var spend, income, moved int64
		if err := rows.Scan(&t.EntryID, &t.Date, &t.Narration, &t.Category, &spend, &income, &moved, &t.Account, &t.Contexts,
			&t.Member, &t.CreatedAt); err != nil {
			return nil, err
		}
		switch {
		case spend != 0:
			t.Kind, t.AmountPaise = "spend", spend
		case income != 0:
			t.Kind, t.AmountPaise = "income", income
		default:
			t.Kind, t.AmountPaise, t.Category = "transfer", moved, ""
		}
		if t.AmountPaise < 0 {
			// A refund larger than the spend it reverses: money came back.
			t.AmountPaise = -t.AmountPaise
			if t.Kind == "spend" {
				t.Kind = "refund"
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Merchant is the payee word of a narration, for grouping: "UPI/SWIGGY/1234" and "Swiggy order"
// both land on "swiggy" (the first word that isn't a payment-rail word or a number).
func Merchant(narration string) string {
	n := strings.ToLower(narration)
	for _, sep := range []string{"/", "|", "-", ":", "*"} {
		n = strings.ReplaceAll(n, sep, " ")
	}
	skip := map[string]bool{"upi": true, "pos": true, "neft": true, "imps": true, "rtgs": true, "ach": true, "nach": true,
		"to": true, "from": true, "paid": true, "payment": true, "at": true, "by": true, "via": true, "txn": true, "dr": true,
		"cr": true, "debit": true, "credit": true, "card": true, "spent": true, "on": true, "for": true, "the": true, "ref": true,
		"inr": true, "rs": true, "a": true, "c": true, "ac": true, "transfer": true, "trf": true, "mmt": true, "bil": true, "onl": true}
	var words []string
	for _, w := range strings.Fields(n) {
		w = strings.Trim(w, ".,()[]#'\"")
		if len(w) < 2 || skip[w] || isDigits(w) {
			continue
		}
		words = append(words, w)
		break
	}
	if len(words) == 0 {
		return strings.TrimSpace(strings.ToLower(narration))
	}
	return strings.Join(words, " ")
}

func isDigits(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && r != 'x' {
			return false
		}
	}
	return true
}

// Rupees formats paise the Indian way: ₹1,24,000 (paise shown only when not zero).
func Rupees(p int64) string { return home.Rupees(p) }

// Short is an account name for people.
func Short(name string) string {
	if name == "" {
		return ""
	}
	return home.Short(name)
}
