package invest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Settlement checks pair each contract note's net obligation with the bank entry that paid it or
// received it. A broker settles one client's notes of a day together, so a day's notes are first
// matched as one amount, then one by one. The amount must agree to the paisa and the dates within
// SettleWindowDays; when several entries qualify, the one naming the broker wins, and a tie is
// left for a person. A note still unmatched SettleGraceDays after its trade date, or a bank entry
// that names a broker and matches no note by then, opens an inbox item.
const (
	SettleWindowDays = 2
	SettleGraceDays  = 3
	// settleLookback bounds the notes and bank entries a run looks at.
	settleLookback = 400 * 24 * time.Hour
	// brokerLookback bounds how far back unmatched broker entries are reported.
	brokerLookback = 60 * 24 * time.Hour
)

type SettleResult struct {
	Matched          int `json:"matched_notes"`
	NotesOpened      int `json:"unmatched_note_items"`
	BrokerTxnsOpened int `json:"unmatched_broker_entry_items"`
	Resolved         int `json:"items_resolved"`
}

type settleNote struct {
	id, owner, registry int64
	broker, contractNo  string
	institution         string
	date                time.Time
	net                 int64
}

type bankEntry struct {
	id    int64
	date  time.Time
	paise int64
	text  string
	owner int64
}

func istDay(t time.Time) time.Time {
	y, m, d := t.In(time.FixedZone("IST", 5*3600+1800)).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// ReconcileSettlements matches a household's contract notes to bank entries and reports what is left
// over. Idempotent. q must be the system pool.
func ReconcileSettlements(ctx context.Context, q db.Q, hh int64, now time.Time) (*SettleResult, error) {
	res := &SettleResult{}
	today := istDay(now)
	rows, err := q.Query(ctx, `SELECT c.id, c.owner_member_id, c.registry_id, c.broker, c.contract_no, r.institution, c.trade_date, c.net_paise
		FROM contract_note c JOIN account_registry r ON r.id = c.registry_id
		WHERE c.household_id = $1 AND c.trade_date >= $2
		  AND NOT EXISTS (SELECT 1 FROM settlement_match m WHERE m.contract_note_id = c.id)
		ORDER BY c.trade_date, c.id`, hh, today.Add(-settleLookback))
	if err != nil {
		return nil, err
	}
	var notes []settleNote
	var n settleNote
	if _, err := pgx.ForEachRow(rows, []any{&n.id, &n.owner, &n.registry, &n.broker, &n.contractNo, &n.institution, &n.date, &n.net},
		func() error { notes = append(notes, n); return nil }); err != nil {
		return nil, err
	}
	entries, err := bankEntries(ctx, q, hh, today.Add(-settleLookback-SettleWindowDays*24*time.Hour), today)
	if err != nil {
		return nil, err
	}
	used := map[int64]bool{} // entries already settling a group this run (another group's notes can't reuse them)

	// A day's notes in one account, as one amount.
	type groupKey struct {
		owner, registry int64
		date            time.Time
	}
	groups := map[groupKey][]settleNote{}
	var keys []groupKey
	for _, n := range notes {
		k := groupKey{n.owner, n.registry, n.date}
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], n)
	}
	var left []settleNote
	for _, k := range keys {
		g := groups[k]
		var sum int64
		for _, n := range g {
			sum += n.net
		}
		if e := pick(entries, used, g[0], sum); e != nil && sum != 0 {
			if err := settle(ctx, q, hh, g, e.id); err != nil {
				return nil, err
			}
			used[e.id] = true
			res.Matched += len(g)
			continue
		}
		if len(g) == 1 {
			left = append(left, g[0])
			continue
		}
		for _, n := range g {
			if e := pick(entries, used, n, n.net); e != nil && n.net != 0 {
				if err := settle(ctx, q, hh, []settleNote{n}, e.id); err != nil {
					return nil, err
				}
				used[e.id] = true
				res.Matched++
				continue
			}
			left = append(left, n)
		}
	}

	// Notes past their grace with no bank entry.
	for _, n := range left {
		if n.net == 0 || today.Sub(n.date) <= SettleGraceDays*24*time.Hour {
			continue
		}
		owner := n.owner
		dir := "paid to"
		if n.net > 0 {
			dir = "received from"
		}
		opened, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &owner, Kind: "settlement_unmatched",
			DedupeKey: fmt.Sprintf("settle_note:%d", n.id),
			Title: fmt.Sprintf("No bank entry for ₹%s %s %s for contract note %s of %s", money.Format(abs64(n.net)), dir,
				n.institution, n.contractNo, n.date.Format("2 Jan 2006")),
			Payload: map[string]any{"contract_note_id": n.id, "registry_id": n.registry, "broker": n.broker,
				"trade_date": n.date.Format("2006-01-02"), "net_paise": n.net}})
		if err != nil {
			return nil, err
		}
		if opened {
			res.NotesOpened++
		}
	}

	// Bank entries naming a broker that no note explains.
	brokers, err := brokerWords(ctx, q, hh)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if used[e.id] || e.matched() || today.Sub(e.date) <= SettleGraceDays*24*time.Hour || today.Sub(e.date) > brokerLookback {
			continue
		}
		name := namesBroker(e.text, brokers)
		if name == "" {
			continue
		}
		owner := e.owner
		dir := "to"
		if e.paise > 0 {
			dir = "from"
		}
		opened, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &owner, Kind: "broker_txn_unmatched",
			DedupeKey: fmt.Sprintf("broker_txn:%d", e.id),
			Title: fmt.Sprintf("₹%s %s %s on %s has no contract note", money.Format(abs64(e.paise)), dir, name,
				e.date.Format("2 Jan 2006")),
			Payload: map[string]any{"entry_id": e.id, "date": e.date.Format("2006-01-02"), "paise": e.paise, "broker": name}})
		if err != nil {
			return nil, err
		}
		if opened {
			res.BrokerTxnsOpened++
		}
	}

	// Items whose note or entry is now matched.
	tag, err := q.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
		WHERE i.household_id = $1 AND i.status = 'open' AND (
		  (i.kind = 'settlement_unmatched' AND EXISTS (SELECT 1 FROM settlement_match m
		     WHERE m.contract_note_id = (i.payload->>'contract_note_id')::bigint))
		  OR (i.kind = 'broker_txn_unmatched' AND EXISTS (SELECT 1 FROM settlement_match m
		     WHERE m.entry_id = (i.payload->>'entry_id')::bigint)))`, hh)
	if err != nil {
		return nil, err
	}
	res.Resolved = int(tag.RowsAffected())
	return res, nil
}

func (e bankEntry) matched() bool { return e.owner < 0 }

// bankEntries are postings on the household's bank accounts in the dates, with who holds each
// account (its legal owner) and the text to look for a broker's name in. An entry that already
// settles a note is returned with owner -1.
func bankEntries(ctx context.Context, q db.Q, hh int64, from, to time.Time) ([]bankEntry, error) {
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, p.amount_paise,
		  e.narration || ' ' || COALESCE((SELECT string_agg(concat_ws(' ', tp.counterparty, tp.reference), ' ')
		    FROM txn_proposal tp WHERE tp.entry_id = e.id), ''),
		  CASE WHEN EXISTS (SELECT 1 FROM settlement_match m WHERE m.entry_id = e.id) THEN -1 ELSE r.legal_owner_member_id END
		FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE e.household_id = $1 AND r.household_id = $1 AND r.kind = 'bank'
		  AND e.entry_date BETWEEN $2 AND $3
		  AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
		ORDER BY e.entry_date, e.id`, hh, from, to)
	if err != nil {
		return nil, err
	}
	var out []bankEntry
	var e bankEntry
	_, err = pgx.ForEachRow(rows, []any{&e.id, &e.date, &e.paise, &e.text, &e.owner}, func() error {
		e.text = strings.TrimSpace(e.text)
		out = append(out, e)
		return nil
	})
	return out, err
}

// pick is the bank entry that settles amount (+ received, - paid) for a note's owner within the
// window: exact amount, then the one naming the broker; nil when none or no clear one.
func pick(entries []bankEntry, used map[int64]bool, n settleNote, amount int64) *bankEntry {
	var cands []*bankEntry
	for i := range entries {
		e := &entries[i]
		if used[e.id] || e.matched() || e.owner != n.owner || e.paise != amount {
			continue
		}
		if d := match.DayDistance(n.date, e.date); d > SettleWindowDays {
			continue
		}
		cands = append(cands, e)
	}
	if len(cands) <= 1 {
		if len(cands) == 1 {
			return cands[0]
		}
		return nil
	}
	want := n.institution + " " + n.broker
	sort.SliceStable(cands, func(i, j int) bool {
		return match.TextScore(want, cands[i].text) > match.TextScore(want, cands[j].text)
	})
	a, b := match.TextScore(want, cands[0].text), match.TextScore(want, cands[1].text)
	if a > b {
		return cands[0]
	}
	// Same text score: the nearer date decides, if it is nearer.
	da, db := match.DayDistance(n.date, cands[0].date), match.DayDistance(n.date, cands[1].date)
	if a == b && da != db {
		if da < db {
			return cands[0]
		}
		return cands[1]
	}
	return nil
}

func settle(ctx context.Context, q db.Q, hh int64, notes []settleNote, entryID int64) error {
	for _, n := range notes {
		if _, err := q.Exec(ctx, `INSERT INTO settlement_match (contract_note_id, household_id, entry_id, matched_by)
			VALUES ($1, $2, $3, 'auto') ON CONFLICT DO NOTHING`, n.id, hh, entryID); err != nil {
			return err
		}
	}
	return nil
}

// genericBrokerWords don't identify a broker on their own.
var genericBrokerWords = map[string]bool{"broking": true, "brokers": true, "broker": true, "securities": true, "capital": true,
	"stock": true, "stocks": true, "share": true, "shares": true, "ltd": true, "limited": true, "pvt": true, "private": true,
	"india": true, "financial": true, "services": true, "demat": true, "invest": true, "investments": true, "and": true,
	"the": true, "of": true, "co": true, "company": true, "bank": true}

// brokerWords are, per broker (the institution of a demat account), the words that name it.
func brokerWords(ctx context.Context, q db.Q, hh int64) (map[string][]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT institution FROM account_registry WHERE household_id = $1 AND kind = 'demat'`, hh)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, name := range names {
		var ws []string
		for w := range match.Tokens(name) {
			if !genericBrokerWords[w] && len(w) >= 3 {
				ws = append(ws, w)
			}
		}
		if len(ws) > 0 {
			sort.Strings(ws)
			out[name] = ws
		}
	}
	return out, nil
}

// namesBroker returns the broker whose every distinctive word appears in text.
func namesBroker(text string, brokers map[string][]string) string {
	got := match.Tokens(text)
	var names []string
	for name := range brokers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		all := true
		for _, w := range brokers[name] {
			if !got[w] {
				all = false
				break
			}
		}
		if all {
			return name
		}
	}
	return ""
}
