package contexts

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// MaxQuestion is how many entries one "was this part of the trip?" item lists.
const MaxQuestion = 10

// Signals a candidate debit carries.
type Candidate struct {
	EntryID     int64
	Date        time.Time
	Narration   string
	Counterpart string // the captured payment's counterparty
	PlaceCity   string // where the phone was, if it said
	GroupID     *int64 // the Splitwise group of the item matched to it
	AmountPaise int64
	AskMember   int64 // the context member whose debit it is
}

// Verdict of the tagging rules for one debit.
const (
	VerdictTag  = "tag"
	VerdictAsk  = "ask"
	VerdictSkip = "skip"
)

// Decide applies the tagging rules to a debit already inside the context's window:
//   - the Splitwise item paid by it is in the context's group: tag
//   - the phone was in one of the context's places: tag; somewhere else: leave it
//   - the narration or payee names one of the places (merchant city): tag
//   - otherwise only the date fits: ask
func Decide(c Candidate, places []string, group *int64) (string, string) {
	if group != nil && c.GroupID != nil && *c.GroupID == *group {
		return VerdictTag, "splitwise"
	}
	if c.PlaceCity != "" {
		for _, p := range places {
			if strings.EqualFold(strings.TrimSpace(c.PlaceCity), strings.TrimSpace(p)) {
				return VerdictTag, "place"
			}
		}
		return VerdictSkip, "elsewhere"
	}
	text := c.Narration + " " + c.Counterpart
	for _, p := range places {
		if p = strings.TrimSpace(p); p != "" && regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(p)+`\b`).MatchString(text) {
			return VerdictTag, "merchant_city"
		}
	}
	return VerdictAsk, ""
}

type ctxRow struct {
	id         int64
	name       string
	start      *time.Time
	end        *time.Time
	group      *int64
	members    []int64
	places     []string
	budget     *int64
	statusOpen bool
}

func loadCtx(ctx context.Context, q db.Q, hh, id int64) (ctxRow, error) {
	var c ctxRow
	var status string
	err := q.QueryRow(ctx, `SELECT c.id, c.name, c.starts_on, c.ends_on, c.splitwise_group_id, c.budget_paise, c.status,
		COALESCE((SELECT array_agg(m.member_id ORDER BY m.member_id) FROM context_member m WHERE m.context_id = c.id AND m.member_id IS NOT NULL), '{}'),
		COALESCE((SELECT array_agg(coalesce(p.city, p.label)) FROM context_place cp JOIN place p ON p.id = cp.place_id
		          WHERE cp.context_id = c.id AND coalesce(p.city, p.label) IS NOT NULL), '{}')
		FROM context c WHERE c.id = $1 AND c.household_id = $2`, id, hh).
		Scan(&c.id, &c.name, &c.start, &c.end, &c.group, &c.budget, &status, &c.members, &c.places)
	c.statusOpen = status == "active"
	return c, err
}

// Tagged counts what tagging did.
type Tagged struct {
	Tagged int `json:"tagged"`
	Asked  int `json:"asked"` // entries listed in open questions
}

// TagActive tags every active context of the household.
func TagActive(ctx context.Context, q db.Q, hh int64, today time.Time) (Tagged, error) {
	var total Tagged
	rows, err := q.Query(ctx, `SELECT id FROM context WHERE household_id = $1 AND status = 'active' ORDER BY id`, hh)
	if err != nil {
		return total, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return total, err
	}
	for _, id := range ids {
		t, err := TagContext(ctx, q, hh, id, today)
		if err != nil {
			return total, fmt.Errorf("context %d: %w", id, err)
		}
		total.Tagged += t.Tagged
		total.Asked += t.Asked
	}
	return total, nil
}

// TagContext tags the debits in an active context's window that a location signal places in it,
// and keeps one batched question per member for the ones only the date fits. A tag already there
// (the member's, or another context's) and a member's "not part of this" are never touched.
func TagContext(ctx context.Context, q db.Q, hh, id int64, today time.Time) (Tagged, error) {
	var t Tagged
	c, err := loadCtx(ctx, q, hh, id)
	if err != nil {
		return t, err
	}
	if !c.statusOpen || c.start == nil || len(c.members) == 0 {
		return t, nil
	}
	end := today
	if c.end != nil {
		end = *c.end
	} else if lim := c.start.AddDate(0, 0, OpenWindowDays); lim.Before(end) {
		end = lim
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, e.narration, -p.amount_paise,
		COALESCE(prop.counterparty, ''), COALESCE(prop.city, ''), sw.group_id,
		COALESCE(CASE WHEN ta.spent_by_member_id = ANY($5) THEN ta.spent_by_member_id END,
		         CASE WHEN ar.legal_owner_member_id = ANY($5) THEN ar.legal_owner_member_id END,
		         (SELECT min(aa.member_id) FROM account_access aa WHERE aa.registry_id = ar.id AND aa.member_id = ANY($5)))
		FROM journal_entry e
		JOIN posting p ON p.entry_id = e.id AND p.amount_paise < 0
		JOIN account_registry ar ON ar.account_id = p.account_id AND ar.household_id = e.household_id
		LEFT JOIN txn_attribution ta ON ta.entry_id = e.id
		LEFT JOIN LATERAL (SELECT tp.counterparty, pl.city FROM txn_proposal tp LEFT JOIN place pl ON pl.id = tp.place_id
		                   WHERE tp.entry_id = e.id ORDER BY (pl.city IS NULL), tp.id LIMIT 1) prop ON true
		LEFT JOIN LATERAL (SELECT sl.group_id FROM splitwise_match sm JOIN splitwise_link sl ON sl.id = sm.link_id
		                   WHERE sm.bank_entry_id = e.id ORDER BY sl.id LIMIT 1) sw ON true
		WHERE e.household_id = $1 AND e.entry_date BETWEEN $2 AND $3 AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry r WHERE r.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_context tc WHERE tc.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_context_excluded x WHERE x.entry_id = e.id AND x.context_id = $4)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer h WHERE h.out_entry_id = e.id OR h.in_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		  AND (ar.legal_owner_member_id = ANY($5) OR ta.spent_by_member_id = ANY($5)
		       OR EXISTS (SELECT 1 FROM account_access aa WHERE aa.registry_id = ar.id AND aa.member_id = ANY($5) AND aa.role IN ('user','manager')))
		ORDER BY e.entry_date, e.id`, hh, c.start.Format("2006-01-02"), end.Format("2006-01-02"), id, c.members)
	if err != nil {
		return t, err
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Candidate, error) {
		var x Candidate
		var ask *int64
		err := r.Scan(&x.EntryID, &x.Date, &x.Narration, &x.AmountPaise, &x.Counterpart, &x.PlaceCity, &x.GroupID, &ask)
		if ask != nil {
			x.AskMember = *ask
		}
		return x, err
	})
	if err != nil {
		return t, err
	}
	ask := map[int64][]Candidate{}
	seen := map[int64]bool{}
	for _, x := range cands {
		if seen[x.EntryID] {
			continue // an entry with two debit postings on registry accounts
		}
		seen[x.EntryID] = true
		v, _ := Decide(x, c.places, c.group)
		switch v {
		case VerdictTag:
			tag, err := q.Exec(ctx, `INSERT INTO txn_context (entry_id, context_id, set_by) VALUES ($1, $2, 'agent')
				ON CONFLICT (entry_id) DO NOTHING`, x.EntryID, id)
			if err != nil {
				return t, err
			}
			t.Tagged += int(tag.RowsAffected())
		case VerdictAsk:
			if x.AskMember != 0 {
				ask[x.AskMember] = append(ask[x.AskMember], x)
			}
		}
	}
	for _, m := range c.members {
		n, err := refreshQuestion(ctx, q, hh, c, m, ask[m])
		if err != nil {
			return t, err
		}
		t.Asked += n
	}
	return t, nil
}

type qEntry struct {
	EntryID     int64  `json:"entry_id"`
	Date        string `json:"date"`
	AmountPaise int64  `json:"amount_paise"`
	Narration   string `json:"narration"`
}

// refreshQuestion keeps at most one open question per (context, member): entries already asked
// that are still unanswered stay; new ones are added up to MaxQuestion; an entry asked once (even
// in a dismissed item) is not asked again. When nothing is left to ask, the item resolves.
func refreshQuestion(ctx context.Context, q db.Q, hh int64, c ctxRow, member int64, unknown []Candidate) (int, error) {
	rows, err := q.Query(ctx, `SELECT id, status, payload FROM inbox_item WHERE household_id = $1 AND kind = $2
		AND member_id = $3 AND payload->>'context_id' = $4 ORDER BY id`, hh, KindQuestion, member, fmt.Sprint(c.id))
	if err != nil {
		return 0, err
	}
	type item struct {
		id      int64
		status  string
		payload []byte
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var it item
		err := r.Scan(&it.id, &it.status, &it.payload)
		return it, err
	})
	if err != nil {
		return 0, err
	}
	asked := map[int64]bool{}
	var open *item
	var openEntries []qEntry
	for i := range items {
		var p struct {
			Entries []qEntry `json:"entries"`
		}
		json.Unmarshal(items[i].payload, &p)
		for _, e := range p.Entries {
			asked[e.EntryID] = true
		}
		if items[i].status == "open" {
			open, openEntries = &items[i], p.Entries
		}
	}
	still := map[int64]Candidate{}
	for _, u := range unknown {
		still[u.EntryID] = u
	}
	var list []qEntry
	for _, e := range openEntries {
		if _, ok := still[e.EntryID]; ok {
			list = append(list, e)
		}
	}
	var fresh []Candidate
	for _, u := range unknown {
		if !asked[u.EntryID] {
			fresh = append(fresh, u)
		}
	}
	sort.Slice(fresh, func(i, j int) bool { return fresh[i].EntryID < fresh[j].EntryID })
	for _, u := range fresh {
		if len(list) >= MaxQuestion {
			break
		}
		list = append(list, qEntry{u.EntryID, u.Date.Format("2006-01-02"), u.AmountPaise, u.Narration})
	}
	if len(list) == 0 {
		if open != nil {
			_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE id = $1`, open.id)
			return 0, err
		}
		return 0, nil
	}
	title := fmt.Sprintf("Were these %d payments part of %s?", len(list), c.name)
	if len(list) == 1 {
		title = fmt.Sprintf("Was this %s payment part of %s?", splitwise.Rupees(list[0].AmountPaise), c.name)
	}
	ids := make([]int64, len(list))
	for i, e := range list {
		ids[i] = e.EntryID
	}
	payload := map[string]any{"context_id": c.id, "context_name": c.name, "entries": list, "entry_ids": ids}
	if open != nil {
		b, _ := json.Marshal(payload)
		_, err := q.Exec(ctx, `UPDATE inbox_item SET title = $2, payload = $3 WHERE id = $1`, open.id, title, b)
		return len(list), err
	}
	m := member
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: KindQuestion,
		DedupeKey: fmt.Sprintf("context_question:%d:%d:%d", c.id, member, list[0].EntryID), Title: title, Payload: payload})
	return len(list), err
}

// Budget thresholds, in percent of the budget.
var Thresholds = []int64{80, 100}

// CheckBudgets opens an inbox item for each member of an active context with a budget when the
// spending they can see crosses 80% and again at 100% (once per threshold; the 100% item resolves
// the 80% one).
func CheckBudgets(ctx context.Context, q db.Q, hh int64, today time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT id FROM context WHERE household_id = $1 AND status = 'active' AND budget_paise > 0 ORDER BY id`, hh)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	opened := 0
	for _, id := range ids {
		c, err := loadCtx(ctx, q, hh, id)
		if err != nil {
			return opened, err
		}
		for _, m := range c.members {
			if err := asMember(ctx, q, hh, m); err != nil {
				return opened, err
			}
			var spent int64
			if err := q.QueryRow(ctx, spentSQL, id).Scan(&spent); err != nil {
				return opened, err
			}
			pct := spent * 100 / *c.budget
			var daysLeft *int
			if c.end != nil {
				d := int(c.end.Sub(today).Hours() / 24)
				daysLeft = &d
			}
			for i := len(Thresholds) - 1; i >= 0; i-- {
				th := Thresholds[i]
				if pct < th {
					continue
				}
				mm := m
				isNew, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &mm, Kind: KindBudget,
					DedupeKey: fmt.Sprintf("context_budget:%d:%d:%d", id, m, th),
					Title:     fmt.Sprintf("%s: %s (budget %s)", c.name, Summary(spent, c.budget, daysLeft), splitwise.Rupees(*c.budget)),
					Payload: map[string]any{"context_id": id, "threshold_pct": th, "pct_spent": pct, "spent_paise": spent,
						"budget_paise": *c.budget, "days_left": daysLeft}})
				if err != nil {
					return opened, err
				}
				if isNew {
					opened++
				}
				// Lower thresholds are superseded: never opened later, closed if open.
				for _, lower := range Thresholds[:i] {
					if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &mm, Kind: KindBudget,
						DedupeKey: fmt.Sprintf("context_budget:%d:%d:%d", id, m, lower), Title: "superseded",
						Payload: map[string]any{"context_id": id, "threshold_pct": lower}}); err != nil {
						return opened, err
					}
					if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
						WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh,
						fmt.Sprintf("context_budget:%d:%d:%d", id, m, lower)); err != nil {
						return opened, err
					}
				}
				break
			}
		}
	}
	_, err = q.Exec(ctx, `SELECT set_config('app.household_id', '', true), set_config('app.member_id', '', true)`)
	return opened, err
}

// RunResult is one tick of the contexts job (after bookings are read).
type RunResult struct {
	Proposed Proposed `json:"proposed"`
	Tagged   Tagged   `json:"tagged"`
	Budget   int      `json:"budget_alerts"`
}

// Run proposes, tags and checks budgets for one household. q must be the owner role.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (RunResult, error) {
	var r RunResult
	var err error
	today := Today(now)
	if r.Proposed, err = Propose(ctx, q, hh, today); err != nil {
		return r, err
	}
	if r.Tagged, err = TagActive(ctx, q, hh, today); err != nil {
		return r, err
	}
	r.Budget, err = CheckBudgets(ctx, q, hh, today)
	return r, err
}
