package home

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// Row is one transaction in History: every entry from the same raw event (the first posting, a
// category move, a Splitwise reclass) is folded into one row, and a fully reversed one is left out.
//
// What the member paid and what is theirs are worked out here, never on the phone (Kairav,
// 2026-12-10, "Widgets and UI rework" item 1):
//
//	case                                  paid_by_me  my_share           payer       share_status
//	paid, split and on Splitwise          paid        Splitwise share    me          final
//	paid, split, not on Splitwise yet     paid        share as told      me          expected
//	someone else paid (Splitwise only)    0           Splitwise share    person      final
//	paid for another member               paid        0                  me          none (relation for_member)
//	another member made it (joint a/c)    paid        0                  member      none (relation by_member)
//	another member paid for me            0           all of it          member      none (relation paid_for_you)
//	settle-up, loan, card bill            -           0 (a transfer)     -           none
//	refund                                -           minus your share   -           none (relation refund)
//	paid on Splitwise, no bank match yet  Splitwise   Splitwise share    me          final (relation unpaired)
type Row struct {
	// Key: the head entry's id ("e123"). It doesn't change when Splitwise matches the payment.
	Key       string `json:"key"`
	EntryID   int64  `json:"entry_id"`
	Date      string `json:"date"`
	Narration string `json:"narration"`
	// Name: the payee as a person reads it ("CAS*SWIGGY 4021" is "Swiggy").
	Name        string   `json:"name"`
	Category    string   `json:"category"`     // short, "" for a transfer
	Account     string   `json:"account"`      // short name of the account the money moved in
	AmountPaise int64    `json:"amount_paise"` // negative: spent (the member's ledger share); positive: came in or moved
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

	// PaidByMePaise: what left the member's own accounts (0 when someone else paid).
	PaidByMePaise int64 `json:"paid_by_me_paise"`
	// MySharePaise: what counts as the member's spending (negative for a refund). Day totals add these.
	MySharePaise int64 `json:"my_share_paise"`
	// OthersSharePaise: the other people's part of what was paid.
	OthersSharePaise int64 `json:"others_share_paise"`
	// Payer: who paid. Nil when the member did.
	Payer *Payer `json:"payer,omitempty"`
	// ShareStatus: final (Splitwise or the ledger says so), expected (a split the member told,
	// not on Splitwise yet) or none (not split).
	ShareStatus string `json:"share_status"`
	// Relation: settle_up | loan | for_member | by_member | paid_for_you | refund | card_bill | unpaired
	// (the member paid on Splitwise and no bank or card payment is matched yet), or "".
	Relation string `json:"relation,omitempty"`
	// Person: who the relation is with (the person settled with, lent to, paid for, or who made it).
	Person string `json:"person,omitempty"`

	// CategoryAccount: the full category account ("Expenses:Food:Delivery"), for code that groups rows
	// (backend/spending); not sent to the phone.
	CategoryAccount string `json:"-"`

	grp      string
	daySpent int64
}

// Payer is who paid a row the member didn't pay themselves.
type Payer struct {
	Kind      string `json:"kind"` // member | person
	Name      string `json:"name"`
	PaidPaise int64  `json:"paid_paise,omitempty"`
	MemberID  *int64 `json:"member_id,omitempty"`
}

// groupOf is the History row an entry belongs to: its raw event's, except that
//   - a Splitwise expense or settle-up matched to a bank or card payment joins that payment's row.
//     The member then sees one transaction: what left the bank, their own share in its category,
//     and what moved to the people on Splitwise (a settle-up is money between the bank and the
//     person, never income);
//   - the side of a transfer between household accounts that the money reached (and the entries
//     that moved either side to the transfer clearing account) joins the side it left: a
//     self-transfer or card bill payment is one row, not two (Kairav, 2026-12-11);
//   - a reversal joins the row of the entry it reverses (read through reverses_id: reversals made
//     before migration 300 carry no raw event), so a fully reversed payment nets to nothing and
//     drops out instead of showing as a spend and a refund.
//
// It reads the tf CTE (transferFold), so every query using it starts WITH transferFold.
const groupOf = `COALESCE((SELECT COALESCE('r' || be.raw_event_id, 'e' || be.id) FROM splitwise_link sl
		JOIN splitwise_match sm ON sm.link_id = sl.id JOIN journal_entry be ON be.id = sm.bank_entry_id
		WHERE ` + baseRaw + ` IS NOT NULL AND sl.raw_event_id = ` + baseRaw + ` LIMIT 1),
	(SELECT tf.key FROM tf WHERE tf.entry_id = ` + baseID + ` OR (` + baseRaw + ` IS NOT NULL AND tf.raw = ` + baseRaw + `) LIMIT 1),
	COALESCE('r' || ` + baseRaw + `, 'e' || ` + baseID + `))`

// baseID and baseRaw: the entry a reversal undoes (else the entry itself) and its raw event.
const (
	baseID  = `COALESCE(e.reverses_id, e.id)`
	baseRaw = `COALESCE(e.raw_event_id, (SELECT rv.raw_event_id FROM journal_entry rv WHERE rv.id = e.reverses_id))`
)

// transferFold maps the entries of a transfer other than the side the money left (that side's
// row key): the side it reached and both clearing moves. Materialised once per query (RLS: a
// transfer shows folded only when the member can see both sides).
const transferFold = `tf AS MATERIALIZED (
	SELECT x.id AS entry_id, x.raw_event_id AS raw, COALESCE('r' || oe.raw_event_id, 'e' || oe.id) AS key, t.out_entry_id AS out_id
	FROM household_transfer t JOIN journal_entry oe ON oe.id = t.out_entry_id
	CROSS JOIN LATERAL (VALUES (t.in_entry_id), (t.out_reclass_entry_id), (t.in_reclass_entry_id)) v(id)
	JOIN journal_entry x ON x.id = v.id)`

// swPart: the entry came from Splitwise (so a folded row is headed by the bank payment).
const swPart = `EXISTS (SELECT 1 FROM splitwise_link sl WHERE e.raw_event_id IS NOT NULL AND sl.raw_event_id = e.raw_event_id)`

// windowEntries: entries on or after $1, plus the other entries of their raw events (a category
// moved later, or the first posting of a row whose later move is in the window), so a row is
// always folded whole and headed by its first entry.
const windowEntries = `WITH ` + transferFold + `, w AS (SELECT * FROM journal_entry WHERE entry_date >= $1::date),
e0 AS (SELECT * FROM w UNION ALL
	SELECT o.* FROM journal_entry o WHERE o.entry_date < $1::date
	  AND (o.raw_event_id = ANY(ARRAY(SELECT raw_event_id FROM w WHERE raw_event_id IS NOT NULL))
	    OR o.id = ANY(ARRAY(SELECT reverses_id FROM w WHERE reverses_id IS NOT NULL))
	    OR o.id = ANY(ARRAY(SELECT tf.out_id FROM tf WHERE tf.entry_id IN (SELECT id FROM w))
	      || ARRAY(SELECT x.entry_id FROM tf x WHERE x.out_id IN (SELECT id FROM w)
	           OR x.out_id IN (SELECT y.out_id FROM tf y WHERE y.entry_id IN (SELECT id FROM w)))))),
e AS (
	SELECT e.id, e.entry_date, e.narration, e.raw_event_id, ` + groupOf + ` AS grp, ` + swPart + ` AS sw FROM e0 e),`

// rowsSQL computes every row with its shares; it runs as the member, so row-level security
// leaves only entries they may see. The e CTE comes first (windowEntries or entriesHead).
const rowsSQL = `
pp AS (SELECT e.grp, p.account_id, sum(p.amount_paise)::bigint AS amt FROM e JOIN posting p ON p.entry_id = e.id GROUP BY e.grp, p.account_id),
acc AS MATERIALIZED (SELECT a.id, a.name, a.kind FROM account a WHERE a.id = ANY(ARRAY(SELECT DISTINCT account_id FROM pp))),
p AS (
	SELECT pp.grp, acc.name, acc.kind, sum(pp.amt)::bigint AS amt
	FROM pp JOIN acc ON acc.id = pp.account_id
	GROUP BY pp.grp, acc.name, acc.kind HAVING sum(pp.amt) <> 0),
head AS (SELECT DISTINCT ON (grp) grp, id, entry_date, narration FROM e ORDER BY grp, sw, id),
agg AS (
	SELECT grp,
		COALESCE(sum(amt) FILTER (WHERE kind = 'expense'), 0)::bigint AS spend,
		COALESCE(-sum(amt) FILTER (WHERE kind = 'income'), 0)::bigint AS income,
		COALESCE(sum(amt) FILTER (WHERE amt > 0), 0)::bigint AS moved,
		COALESCE(-sum(amt) FILTER (WHERE kind IN ('asset','liability') AND name NOT LIKE 'Assets:Splitwise:%'
			AND name NOT LIKE 'Assets:Clearing:%' AND name NOT LIKE 'Assets:Loans:%' AND name NOT LIKE 'Liabilities:Loans:%'), 0)::bigint AS out,
		COALESCE(sum(amt) FILTER (WHERE name LIKE 'Assets:Splitwise:%'), 0)::bigint AS swamt,
		max(name) FILTER (WHERE name LIKE 'Assets:Splitwise:%') AS swacct,
		max(name) FILTER (WHERE name LIKE 'Assets:Loans:%' OR name LIKE 'Liabilities:Loans:%') AS loanacct,
		bool_or(name LIKE 'Liabilities:Card:%') AS cardbill,
		max(name) FILTER (WHERE kind IN ('asset','liability') AND amt < 0 AND name NOT LIKE 'Assets:Splitwise:%'
			AND name NOT LIKE 'Assets:Clearing:%') AS from_acct,
		max(name) FILTER (WHERE kind IN ('asset','liability') AND amt > 0 AND name NOT LIKE 'Assets:Splitwise:%'
			AND name NOT LIKE 'Assets:Clearing:%') AS to_acct,
		bool_or(name NOT LIKE 'Assets:Splitwise:%') AS real,
		bool_or(kind IN ('asset','liability','equity')) AS bal
	FROM p GROUP BY grp),
cat AS (SELECT DISTINCT ON (grp) grp, name FROM p WHERE kind IN ('expense','income') ORDER BY grp, abs(amt) DESC, name),
acct AS (SELECT DISTINCT ON (grp) grp, name FROM p WHERE kind IN ('asset','liability') AND name NOT LIKE 'Assets:Splitwise:%'
	AND name NOT LIKE 'Assets:Clearing:%' ORDER BY grp, abs(amt) DESC, name),
ctx AS (SELECT e.grp, array_agg(DISTINCT c.name ORDER BY c.name) AS names, bool_or(c.id = $3) AS hit
	FROM e JOIN txn_context t ON t.entry_id = e.id JOIN context c ON c.id = t.context_id GROUP BY e.grp),
prop AS (SELECT DISTINCT ON (e.grp) e.grp, tp.id FROM e JOIN txn_proposal tp ON tp.entry_id = e.id
	WHERE tp.status IN ('confirmed','edited','auto_posted') ORDER BY e.grp, tp.id),
com AS (SELECT e.grp, count(DISTINCT k.id)::int AS n FROM e JOIN txn_comment k ON k.deleted_at IS NULL AND (k.entry_id = e.id
	OR k.proposal_id IN (SELECT tp.id FROM txn_proposal tp WHERE tp.entry_id = e.id)) GROUP BY e.grp),
attr AS (SELECT DISTINCT ON (e.grp) e.grp, ta.spent_by_member_id AS by_id, ta.spent_for, ta.spent_for_member_id AS for_id
	FROM e JOIN txn_attribution ta ON ta.entry_id = e.id ORDER BY e.grp, e.id),
link AS (SELECT DISTINCT ON (e.grp) e.grp, sl.total_paise, sl.paid_share_paise, sl.people, sl.is_payment
	FROM e JOIN splitwise_link sl ON sl.raw_event_id = e.raw_event_id WHERE e.sw ORDER BY e.grp, sl.id DESC),
xp AS (SELECT DISTINCT ON (e.grp) e.grp, x.status, x.shares,
		COALESCE(NULLIF(cardinality(x.people), 0), (SELECT cardinality(sc.people_ids) FROM splitwise_contact sc
			WHERE sc.kind = 'group' AND sc.splitwise_id = x.group_id AND sc.member_id = x.member_id LIMIT 1), 0) AS others
	FROM e JOIN splitwise_expect x ON x.entry_id = e.id ORDER BY e.grp, x.id DESC),
base AS (
	SELECT h.grp, h.id, h.entry_date, h.narration, clean_name(h.narration) AS clean,
		COALESCE(cat.name, '') AS cat, COALESCE(acct.name, '') AS acct, ag.spend, ag.income, ag.moved, ag.out, ag.swamt,
		ag.swacct, ag.loanacct, ag.cardbill, ag.real, ag.from_acct, ag.to_acct,
		COALESCE(ctx.names, '{}') AS ctxs, COALESCE(ctx.hit, false) AS in_ctx, prop.id AS pid, COALESCE(com.n, 0) AS ncom,
		attr.by_id, attr.spent_for, attr.for_id,
		(SELECT m.display_name FROM member m WHERE m.id = attr.by_id) AS by_name,
		(SELECT m.display_name FROM member m WHERE m.id = attr.for_id) AS for_name, link.total_paise AS l_total, link.paid_share_paise AS l_paid, link.people AS l_people,
		xp.status AS x_status, xp.shares AS x_shares, xp.others AS x_others
	FROM head h JOIN agg ag ON ag.grp = h.grp
	LEFT JOIN cat ON cat.grp = h.grp LEFT JOIN acct ON acct.grp = h.grp LEFT JOIN ctx ON ctx.grp = h.grp
	LEFT JOIN prop ON prop.grp = h.grp LEFT JOIN com ON com.grp = h.grp LEFT JOIN attr ON attr.grp = h.grp
	LEFT JOIN link ON link.grp = h.grp LEFT JOIN xp ON xp.grp = h.grp
	WHERE ag.moved <> 0 AND ag.real AND (ag.bal OR ag.spend <> 0 OR ag.income <> 0)),
shaped AS (
	SELECT b.*,
		CASE WHEN b.spend <> 0 THEN 'spend' WHEN b.income <> 0 THEN 'income' ELSE 'transfer' END AS kind,
		(b.by_id IS NOT NULL AND b.by_id <> app_member()) AS by_other,
		(b.spent_for = 'member' AND b.for_id IS NOT NULL AND b.for_id <> app_member()) AS for_other,
		(b.x_status IN ('waiting','creating','created') AND b.swamt = 0) AS expected,
		(COALESCE(b.l_paid, 0) > 0 AND b.out <= 0 AND b.swamt > 0 AND b.spend <> 0) AS unpaired,
		CASE WHEN b.x_shares ? 'me' THEN (b.x_shares->>'me')::bigint
			WHEN b.x_shares IS NOT NULL AND b.x_shares <> '{}'::jsonb THEN NULL
			WHEN b.x_others > 0 THEN b.out / (b.x_others + 1) + b.out % (b.x_others + 1) END AS x_my
	FROM base b),
final AS (
	SELECT s.*,
		CASE WHEN s.kind <> 'spend' THEN 0 WHEN s.unpaired THEN s.l_paid WHEN s.by_other AND s.spent_for = 'member' AND s.for_id = app_member() THEN 0
			ELSE GREATEST(s.out, 0) END AS paid,
		CASE WHEN s.kind <> 'spend' THEN 0
			WHEN s.unpaired THEN GREATEST(s.l_paid - s.swamt, 0)
			WHEN s.by_other AND s.spent_for = 'member' AND s.for_id = app_member() THEN s.spend
			WHEN s.by_other OR s.for_other THEN 0
			WHEN s.expected AND s.x_my IS NOT NULL THEN LEAST(s.x_my, s.spend)
			ELSE s.spend END AS my
	FROM shaped s),
rows AS (
	SELECT f.*,
		CASE WHEN f.kind <> 'spend' THEN 0 WHEN f.swamt > 0 THEN f.swamt
			WHEN f.expected AND f.x_my IS NOT NULL THEN GREATEST(f.paid - f.my, 0)
			WHEN f.out <= 0 AND f.l_total IS NOT NULL THEN GREATEST(f.l_total - f.spend, 0) ELSE 0 END AS others,
		(f.kind = 'spend' AND (f.swamt > 0 OR (f.expected AND f.x_my IS NOT NULL) OR (f.out <= 0 AND f.l_total IS NOT NULL))) AS split
	FROM final f),
dayt AS (SELECT entry_date AS d, COALESCE(sum(my) FILTER (WHERE kind = 'spend'), 0)::bigint AS spent FROM rows GROUP BY entry_date)`

// pageSQL: one page of rows before the cursor ($4 date, $5 id), filtered in SQL.
// $2: words to look for (empty for all); $3: a context id (0 for all); $6: the words read as an
// amount in paise (0 when they aren't one), which finds a row by what was paid, the member's
// share, or what came in; $7: kind (spend | income | transfer | split, "" for all); $8: limit.
const pageSQL = `
SELECT grp, id, entry_date::text, narration, clean, cat, spend, income, moved, acct, ctxs, pid, ncom, swamt,
	paid, my, others, kind, by_other, for_other, by_id, for_id, by_name, for_name, spent_for, expected AND x_my IS NOT NULL,
	swacct, loanacct, cardbill, out, l_paid, l_people, unpaired, from_acct, to_acct, COALESCE(dayt.spent, 0)
FROM rows LEFT JOIN dayt ON dayt.d = rows.entry_date
WHERE ($3 = 0 OR in_ctx)
  AND (entry_date, id) < ($4::date, $5::bigint)
  AND ($7 = '' OR ($7 = 'split' AND split) OR ($7 <> 'split' AND kind = $7))
  AND ($2 = '' OR narration ILIKE '%' || $2 || '%' OR clean ILIKE '%' || $2 || '%' OR cat ILIKE '%' || $2 || '%'
       OR acct ILIKE '%' || $2 || '%' OR EXISTS (SELECT 1 FROM unnest(ctxs) n WHERE n ILIKE '%' || $2 || '%')
       OR ($6 <> 0 AND $6 IN (spend, income, moved, spend + swamt, paid, my)))
ORDER BY entry_date DESC, id DESC LIMIT $8`

// PageSize is the default number of rows on one page of History.
const PageSize = 100

// MaxRows caps one page of History.
const MaxRows = 400

// lookback is how far back one query reads entries before its cursor. A page that finds fewer rows
// than asked carries on from there (Page.Next), so nothing older is skipped.
const lookback = 30

// Query is one page of History.
type Query struct {
	// Before: rows strictly older than (date, id); zero Date means from today.
	BeforeDate time.Time
	BeforeID   int64
	// Floor: the oldest day to read (zero: BeforeDate − lookback days).
	Floor     time.Time
	Words     string
	ContextID int64
	Kind      string // spend | income | transfer | split, "" for all
	Limit     int
}

// Page is a page of History rows with what was spent on each of their days, and where the next
// page starts ("" when nothing is older).
type Page struct {
	Rows []Row            `json:"items"`
	Days map[string]int64 `json:"days"`
	Next string           `json:"next_cursor,omitempty"`
}

// Cursor is a page boundary: "2026-11-28.12345" (rows older than that day and entry id).
func Cursor(date string, id int64) string { return date + "." + strconv.FormatInt(id, 10) }

// ParseCursor reads a Cursor; ok is false when it isn't one.
func ParseCursor(s string) (time.Time, int64, bool) {
	d, i, found := strings.Cut(s, ".")
	t, err := time.Parse("2006-01-02", d)
	if err != nil || !found {
		return time.Time{}, 0, false
	}
	id, err := strconv.ParseInt(i, 10, 64)
	if err != nil || id < 0 {
		return time.Time{}, 0, false
	}
	return t, id, true
}

// History reads one page of the member's History, newest first. tx must run as the member.
func History(ctx context.Context, tx pgx.Tx, q Query) (Page, error) {
	if q.Limit <= 0 || q.Limit > MaxRows {
		q.Limit = PageSize
	}
	before, beforeID := q.BeforeDate, q.BeforeID
	if before.IsZero() {
		before, beforeID = time.Now().AddDate(0, 0, 2), 0
	}
	floor := q.Floor
	if floor.IsZero() {
		floor = before.AddDate(0, 0, -lookback)
	}
	words := strings.TrimSpace(q.Words)
	args := []any{floor.Format("2006-01-02"), words, q.ContextID, before.Format("2006-01-02"), beforeID, AmountPaise(words), q.Kind, q.Limit + 1}
	rows, err := tx.Query(ctx, windowEntries+rowsSQL+pageSQL, args...)
	if err != nil {
		return Page{}, err
	}
	list, err := scanRows(rows)
	if err != nil {
		return Page{}, err
	}
	out := Page{Days: map[string]int64{}}
	more := len(list) > q.Limit
	if more {
		list = list[:q.Limit]
	}
	out.Rows = list
	// Rows the window may have cut off: only rows on or after the floor are whole.
	kept := list[:0]
	for _, r := range list {
		if r.Date >= floor.Format("2006-01-02") {
			kept = append(kept, r)
		}
	}
	out.Rows = kept
	for _, r := range kept {
		out.Days[r.Date] = r.daySpent
	}
	switch {
	case more && len(kept) > 0:
		last := kept[len(kept)-1]
		out.Next = Cursor(last.Date, last.EntryID)
	case q.Floor.IsZero():
		// The window ran out: carry on from the newest day before it that has anything.
		var older *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(entry_date) FROM journal_entry WHERE entry_date < $1::date`, floor.Format("2006-01-02")).Scan(&older); err != nil {
			return Page{}, err
		}
		if older != nil {
			out.Next = Cursor(older.AddDate(0, 0, 1).Format("2006-01-02"), 0)
		}
	}
	return out, nil
}

// Timeline lists the member's transactions in [from, to), newest first (at most MaxRows). tx must
// run as the member.
func Timeline(ctx context.Context, tx pgx.Tx, from, to time.Time, words string, contextID int64) ([]Row, error) {
	p, err := History(ctx, tx, Query{BeforeDate: to, Floor: from, Words: words, ContextID: contextID, Limit: MaxRows})
	return p.Rows, err
}

// entriesHead replaces the window: every entry folded with one of the ids in $9.
const entriesHead = `WITH ` + transferFold + `, sel AS (SELECT ` + groupOf + ` AS grp FROM journal_entry e WHERE e.id = ANY($9::bigint[])),
e AS (
	SELECT e.id, e.entry_date, e.narration, e.raw_event_id, ` + groupOf + ` AS grp, ` + swPart + ` AS sw
	FROM journal_entry e WHERE ` + groupOf + ` IN (SELECT grp FROM sel) AND $1::text IS NOT NULL),`

// Entries are the History rows of the given entries (an answer's citations), in the order of ids;
// ones the member may not see are left out. tx must run as the member.
func Entries(ctx context.Context, tx pgx.Tx, ids []int64) ([]Row, error) {
	if len(ids) == 0 {
		return []Row{}, nil
	}
	rows, err := tx.Query(ctx, entriesHead+rowsSQL+pageSQL, "", "", int64(0), "9999-12-31", int64(0), int64(0), "", MaxRows, ids)
	if err != nil {
		return nil, err
	}
	list, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	// Order as cited; a cited non-first entry of a folded row finds its row by group.
	byGrp := map[string]Row{}
	for _, r := range list {
		byGrp[r.grp] = r
	}
	keys, err := entryKeys(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := []Row{}
	seen := map[string]bool{}
	for _, id := range ids {
		k := keys[id]
		if r, ok := byGrp[k]; ok && !seen[k] {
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
	rows, err := tx.Query(ctx, `WITH `+transferFold+` SELECT e.id, `+groupOf+` FROM journal_entry e WHERE e.id = ANY($1::bigint[])`, ids)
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
		var clean, cat, acct, kind string
		var spend, income, moved, out_ int64
		var byOther, forOther, expected, cardbill, unpaired bool
		var byID, forID, lPaid *int64
		var spentFor, swacct, loanacct, byName, forName, fromAcct, toAcct *string
		var people []byte
		if err := rows.Scan(&r.grp, &r.EntryID, &r.Date, &r.Narration, &clean, &cat, &spend, &income, &moved, &acct, &r.Contexts,
			&r.ProposalID, &r.Comments, &r.SplitwisePaise, &r.PaidByMePaise, &r.MySharePaise, &r.OthersSharePaise, &kind,
			&byOther, &forOther, &byID, &forID, &byName, &forName, &spentFor, &expected, &swacct, &loanacct, &cardbill, &out_, &lPaid, &people, &unpaired, &fromAcct, &toAcct, &r.daySpent); err != nil {
			return nil, err
		}
		r.Key = "e" + strconv.FormatInt(r.EntryID, 10)
		r.Name = TitleName(clean)
		r.Account = Short(acct)
		r.Kind = kind
		switch kind {
		case "spend":
			r.AmountPaise, r.Category, r.CategoryAccount = -spend, Short(cat), cat
		case "income":
			r.AmountPaise, r.Category = income, Short(cat)
		default:
			r.AmountPaise = moved
			// Both sides of a transfer between the household's accounts: "HDFC-1492 → HDFC-9253".
			if fromAcct != nil && toAcct != nil && *fromAcct != *toAcct && loanacct == nil {
				r.Account = Short(*fromAcct) + " → " + Short(*toAcct)
			}
			// Money put into an investment (Assets:Investing:*, a category the member chose): the
			// category is where it went, and analytics counts it as an obligation.
			if toAcct != nil && strings.HasPrefix(*toAcct, "Assets:Investing:") {
				r.Category, r.CategoryAccount = Short(*toAcct), *toAcct
			}
		}
		r.ShareStatus = "none"
		switch {
		case kind == "spend" && expected:
			r.ShareStatus = "expected"
		case kind == "spend" && r.OthersSharePaise > 0:
			r.ShareStatus = "final"
		}
		// Someone on Splitwise paid: the person who paid the most.
		if kind == "spend" && out_ <= 0 && people != nil && (lPaid == nil || *lPaid == 0) {
			if p := payerOf(people); p != nil {
				r.Payer = p
			}
		}
		switch {
		case unpaired:
			// Paid on Splitwise, no bank or card payment matched yet: what was paid, not a refund.
			r.Relation, r.AmountPaise = "unpaired", -r.PaidByMePaise
		case kind == "spend" && spend < 0:
			r.Relation = "refund"
		case byOther && spentFor != nil && *spentFor == "member" && forID != nil && byID != nil:
			r.Relation, r.Payer = "paid_for_you", &Payer{Kind: "member", MemberID: byID, Name: deref(byName)}
			r.Person = deref(byName)
		case byOther && byID != nil:
			r.Relation, r.Payer = "by_member", &Payer{Kind: "member", MemberID: byID, Name: deref(byName)}
			r.Person = deref(byName)
		case forOther && forID != nil:
			r.Relation, r.Person = "for_member", deref(forName)
		case kind == "transfer" && r.SplitwisePaise < 0 && swacct != nil:
			r.Relation, r.Person = "settle_up", splitwisePerson(*swacct)
		case kind == "transfer" && loanacct != nil:
			r.Relation, r.Person = "loan", lastPart(*loanacct)
		case kind == "transfer" && cardbill:
			r.Relation = "card_bill"
		}
		if r.Contexts == nil {
			r.Contexts = []string{}
		}
		r.Sources = []string{}
		out = append(out, r)
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// payerOf: the person on a Splitwise expense who paid the most.
func payerOf(people []byte) *Payer {
	var list []struct {
		Name string `json:"name"`
		Paid int64  `json:"paid_paise"`
	}
	if err := jsonUnmarshal(people, &list); err != nil {
		return nil
	}
	var best *Payer
	for _, p := range list {
		if p.Paid > 0 && (best == nil || p.Paid > best.PaidPaise) {
			best = &Payer{Kind: "person", Name: firstName(p.Name), PaidPaise: p.Paid}
		}
	}
	return best
}

func firstName(n string) string {
	f := strings.Fields(n)
	if len(f) == 0 {
		return n
	}
	return f[0]
}

// splitwisePerson: "Assets:Splitwise:Kairav:Rohan-Mehta-123" is "Rohan Mehta".
func splitwisePerson(acct string) string {
	p := lastPart(acct)
	if i := strings.LastIndex(p, "-"); i > 0 {
		if _, err := strconv.ParseInt(p[i+1:], 10, 64); err == nil {
			p = p[:i]
		}
	}
	return strings.ReplaceAll(p, "-", " ")
}

func lastPart(acct string) string {
	parts := strings.Split(acct, ":")
	return strings.ReplaceAll(parts[len(parts)-1], "-", " ")
}

// TitleName: a shouted payee ("SWIGGY LIMITED") reads "Swiggy Limited"; short words like "KFC"
// and names already in mixed case stay as they are.
func TitleName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s != strings.ToUpper(s) || !strings.ContainsFunc(s, unicode.IsLetter) {
		return s
	}
	words := strings.Fields(s)
	for i, w := range words {
		if len([]rune(w)) <= 3 {
			continue
		}
		rs := []rune(strings.ToLower(w))
		rs[0] = unicode.ToUpper(rs[0])
		words[i] = string(rs)
	}
	return strings.Join(words, " ")
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
