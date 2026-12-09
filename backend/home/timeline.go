package home

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Row is one transaction in History: every entry from the same raw event (the first posting, a
// category move, a Splitwise reclass) is folded into one row, and a fully reversed one is left out.
type Row struct {
	Key         string   `json:"key"`
	EntryID     int64    `json:"entry_id"`
	Date        string   `json:"date"`
	Narration   string   `json:"narration"`
	Category    string   `json:"category"`     // short, "" for a transfer
	Account     string   `json:"account"`      // short name of the account the money moved in
	AmountPaise int64    `json:"amount_paise"` // negative: spent; positive: came in or moved
	Kind        string   `json:"kind"`         // spend | income | transfer
	Contexts    []string `json:"contexts"`
	// Sources: the kinds of source behind it (sms, notification, email, statement, splitwise,
	// dictation, investments, manual, location), drawn as small icons; Place: where it happened.
	Sources []string `json:"sources"`
	Place   string   `json:"place,omitempty"`
	// ProposalID: the member's own captured payment behind it, which they can change (GET /proposals/{id}/card).
	ProposalID *int64 `json:"proposal_id,omitempty"`
	// Comments: how many comments the household left on it.
	Comments int `json:"comments"`
	// SplitwisePaise: what moved to people on Splitwise in this row (others' shares of a payment
	// the member made: positive; a settle-up they received: negative).
	SplitwisePaise int64 `json:"splitwise_paise,omitempty"`
}

// groupOf is the History row an entry belongs to: its raw event's, except that a Splitwise
// expense or settle-up matched to a bank or card payment joins that payment's row. The member then
// sees one transaction: what left the bank, their own share in its category, and what moved to the
// people on Splitwise (a settle-up is money between the bank and the person, never income).
const groupOf = `COALESCE((SELECT COALESCE('r' || be.raw_event_id, 'e' || be.id) FROM splitwise_link sl
		JOIN splitwise_match sm ON sm.link_id = sl.id JOIN journal_entry be ON be.id = sm.bank_entry_id
		WHERE e.raw_event_id IS NOT NULL AND sl.raw_event_id = e.raw_event_id LIMIT 1),
	COALESCE('r' || e.raw_event_id, 'e' || e.id))`

// swPart: the entry came from Splitwise (so a folded row is headed by the bank payment).
const swPart = `EXISTS (SELECT 1 FROM splitwise_link sl WHERE e.raw_event_id IS NOT NULL AND sl.raw_event_id = e.raw_event_id)`

// timelineSQL runs as the member: row-level security leaves only entries they may see.
// $1, $2: the date window [from, to); $3: words to look for (empty for all); $4: a context id (0 for all);
// $6: the words read as an amount in paise (0 when they aren't one), which finds a row by what was
// paid, the member's share, or what came in.
const timelineSQL = `WITH e AS (
	SELECT e.id, e.entry_date, e.narration, ` + groupOf + ` AS grp, ` + swPart + ` AS sw
	FROM journal_entry e WHERE e.entry_date >= $1::date AND e.entry_date < $2::date),
p AS (
	SELECT e.grp, a.name, a.kind, sum(p.amount_paise)::bigint AS amt
	FROM e JOIN posting p ON p.entry_id = e.id JOIN account a ON a.id = p.account_id
	GROUP BY e.grp, a.name, a.kind HAVING sum(p.amount_paise) <> 0),
head AS (SELECT DISTINCT ON (grp) grp, id, entry_date, narration FROM e ORDER BY grp, sw, id),
rows AS (
	SELECT h.grp, h.id, h.entry_date, h.narration,
		COALESCE((SELECT name FROM p WHERE p.grp = h.grp AND kind IN ('expense','income') ORDER BY abs(amt) DESC, name LIMIT 1), '') AS cat,
		COALESCE((SELECT sum(amt) FROM p WHERE p.grp = h.grp AND kind = 'expense'), 0)::bigint AS spend,
		COALESCE((SELECT -sum(amt) FROM p WHERE p.grp = h.grp AND kind = 'income'), 0)::bigint AS income,
		COALESCE((SELECT sum(amt) FROM p WHERE p.grp = h.grp AND amt > 0), 0)::bigint AS moved,
		COALESCE((SELECT name FROM p WHERE p.grp = h.grp AND kind IN ('asset','liability') AND name NOT LIKE 'Assets:Splitwise:%'
		          ORDER BY abs(amt) DESC, name LIMIT 1), '') AS acct,
		COALESCE((SELECT sum(amt) FROM p WHERE p.grp = h.grp AND name LIKE 'Assets:Splitwise:%'), 0)::bigint AS swamt,
		ARRAY(SELECT DISTINCT c.name FROM e e2 JOIN txn_context t ON t.entry_id = e2.id JOIN context c ON c.id = t.context_id
		      WHERE e2.grp = h.grp ORDER BY c.name) AS ctxs,
		EXISTS (SELECT 1 FROM e e2 JOIN txn_context t ON t.entry_id = e2.id WHERE e2.grp = h.grp AND t.context_id = $4) AS in_ctx,
		(SELECT tp.id FROM e e2 JOIN txn_proposal tp ON tp.entry_id = e2.id WHERE e2.grp = h.grp
		 AND tp.status IN ('confirmed','edited','auto_posted') ORDER BY tp.id LIMIT 1) AS pid,
		(SELECT count(*) FROM txn_comment k WHERE k.deleted_at IS NULL AND (
			k.entry_id IN (SELECT e2.id FROM e e2 WHERE e2.grp = h.grp)
			OR k.proposal_id IN (SELECT tp.id FROM e e2 JOIN txn_proposal tp ON tp.entry_id = e2.id WHERE e2.grp = h.grp)))::int AS ncom
	FROM head h)
SELECT grp, id, entry_date::text, narration, cat, spend, income, moved, acct, ctxs, pid, ncom, swamt FROM rows
WHERE moved <> 0
  AND EXISTS (SELECT 1 FROM p WHERE p.grp = rows.grp AND p.name NOT LIKE 'Assets:Splitwise:%')
  AND ($4 = 0 OR in_ctx)
  AND ($3 = '' OR narration ILIKE '%' || $3 || '%' OR cat ILIKE '%' || $3 || '%' OR acct ILIKE '%' || $3 || '%'
       OR EXISTS (SELECT 1 FROM unnest(ctxs) n WHERE n ILIKE '%' || $3 || '%')
       OR ($6 <> 0 AND $6 IN (spend, income, moved, spend + swamt)))
ORDER BY entry_date DESC, id DESC LIMIT $5`

// MaxRows caps one page of History.
const MaxRows = 400

// entriesHead replaces the window in timelineSQL: every entry folded with one of the ids in $7.
const entriesHead = `WITH sel AS (SELECT ` + groupOf + ` AS grp FROM journal_entry e WHERE e.id = ANY($7::bigint[])),
e AS (
	SELECT e.id, e.entry_date, e.narration, ` + groupOf + ` AS grp, ` + swPart + ` AS sw
	FROM journal_entry e WHERE ` + groupOf + ` IN (SELECT grp FROM sel)
	  AND $1::text IS NOT NULL AND $2::text IS NOT NULL),`

// Timeline lists the member's transactions in [from, to), newest first. tx must run as the member.
func Timeline(ctx context.Context, tx pgx.Tx, from, to time.Time, words string, contextID int64) ([]Row, error) {
	rows, err := tx.Query(ctx, timelineSQL, from.Format("2006-01-02"), to.Format("2006-01-02"), words, contextID, MaxRows, AmountPaise(words))
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

// Entries are the History rows of the given entries (an answer's citations), in the order of ids;
// ones the member may not see are left out. tx must run as the member.
func Entries(ctx context.Context, tx pgx.Tx, ids []int64) ([]Row, error) {
	if len(ids) == 0 {
		return []Row{}, nil
	}
	head := strings.Index(timelineSQL, "\np AS (") + 1
	q := entriesHead + "\n" + timelineSQL[head:]
	rows, err := tx.Query(ctx, q, "", "", "", int64(0), MaxRows, int64(0), ids)
	if err != nil {
		return nil, err
	}
	list, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	// Order as cited; a cited non-first entry of a folded row finds its row by key.
	byKey := map[string]Row{}
	for _, r := range list {
		byKey[r.Key] = r
	}
	keys, err := entryKeys(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := []Row{}
	seen := map[string]bool{}
	for _, id := range ids {
		k := keys[id]
		if r, ok := byKey[k]; ok && !seen[k] {
			seen[k] = true
			out = append(out, r)
		}
	}
	return out, nil
}

// AmountPaise reads search words as a rupee amount ("2199", "2,199", "₹2,199.50", "rs 2199"), in
// paise; 0 when they are anything else.
func AmountPaise(words string) int64 {
	w := strings.ToLower(strings.TrimSpace(words))
	w = strings.TrimPrefix(w, "₹")
	w = strings.TrimPrefix(w, "rs.")
	w = strings.TrimPrefix(w, "rs")
	w = strings.TrimPrefix(w, "inr")
	w = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(w), ",", ""), " ", "")
	if !amountRe.MatchString(w) {
		return 0
	}
	whole, frac, _ := strings.Cut(w, ".")
	r, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || r > 1e12 {
		return 0
	}
	p := r * 100
	if frac != "" {
		if len(frac) == 1 {
			frac += "0"
		}
		f, _ := strconv.ParseInt(frac, 10, 64)
		p += f
	}
	return p
}

var amountRe = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,2})?$`)

func entryKeys(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]string, error) {
	rows, err := tx.Query(ctx, `SELECT e.id, `+groupOf+` FROM journal_entry e WHERE e.id = ANY($1::bigint[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var k string
		if err := rows.Scan(&id, &k); err != nil {
			return nil, err
		}
		out[id] = k
	}
	return out, rows.Err()
}

func scanRows(rows pgx.Rows) ([]Row, error) {
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		var r Row
		var cat, acct string
		var spend, income, moved int64
		if err := rows.Scan(&r.Key, &r.EntryID, &r.Date, &r.Narration, &cat, &spend, &income, &moved, &acct, &r.Contexts, &r.ProposalID, &r.Comments, &r.SplitwisePaise); err != nil {
			return nil, err
		}
		r.Account = Short(acct)
		switch {
		case spend != 0:
			r.Kind, r.AmountPaise, r.Category = "spend", -spend, Short(cat)
		case income != 0:
			r.Kind, r.AmountPaise, r.Category = "income", income, Short(cat)
		default:
			r.Kind, r.AmountPaise = "transfer", moved
		}
		if r.Contexts == nil {
			r.Contexts = []string{}
		}
		r.Sources = []string{}
		out = append(out, r)
	}
	return out, rows.Err()
}
