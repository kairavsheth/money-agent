package contexts

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// MaxQuestion is how many entries one "was this part of <context>?" item lists.
const MaxQuestion = 10

// Candidate is a debit inside a context's window and the signals it carries.
type Candidate struct {
	EntryID     int64
	Date        time.Time
	Narration   string
	Counterpart string // the captured payment's counterparty
	MerchantKey string // the captured payment's merchant key (capture.MerchantKey)
	PlaceCity   string // where the phone was, if it said
	GroupID     *int64 // the Splitwise group of the item matched to it
	CategoryID  *int64 // its category: the proposal's, else the entry's expense account
	AmountPaise int64
	AskMember   int64 // the context member whose debit it is
}

// Rules are what a context gives tagging to go on.
type Rules struct {
	Group        *int64   // linked Splitwise group
	Terms        []string // vendor or payee words: the member's match_terms and words learned from their tags
	MerchantKeys []string // merchant keys of payees the member tagged to the context by hand
	Categories   []int64  // linked categories
	Places       []string // city names; none for a context at home (a wedding, a renovation)
}

// Verdict of the tagging rules for one debit.
const (
	VerdictTag  = "tag"
	VerdictAsk  = "ask"
	VerdictSkip = "skip"
)

// Decide applies the tagging rules, in order, to a debit already inside the context's window:
//  1. the Splitwise item paid by it is in the context's group: tag
//  2. its narration or payee names one of the context's terms, or its payee is one the member tagged
//     to the context by hand: tag
//  3. its category is one the context links: ask
//  4. only when the context has places: the phone was in one of them: tag; somewhere else: skip; the
//     narration or payee names one of them (merchant city): tag. Without places, location says nothing.
//  5. otherwise: ask when the context has places (an away spend is likely part of a trip); skip
//     without places (at home, the date alone says nothing).
func Decide(c Candidate, r Rules) (string, string) {
	if r.Group != nil && c.GroupID != nil && *c.GroupID == *r.Group {
		return VerdictTag, "splitwise"
	}
	text := c.Narration + " " + c.Counterpart
	for _, t := range r.Terms {
		if NamesTerm(text, t) {
			return VerdictTag, "term"
		}
	}
	if c.MerchantKey != "" {
		for _, k := range r.MerchantKeys {
			if k == c.MerchantKey {
				return VerdictTag, "payee"
			}
		}
	}
	if c.CategoryID != nil {
		for _, id := range r.Categories {
			if id == *c.CategoryID {
				return VerdictAsk, "category"
			}
		}
	}
	places := 0
	for _, p := range r.Places {
		if strings.TrimSpace(p) != "" {
			places++
		}
	}
	if places == 0 {
		return VerdictSkip, "no_signal"
	}
	if c.PlaceCity != "" {
		for _, p := range r.Places {
			if strings.EqualFold(strings.TrimSpace(c.PlaceCity), strings.TrimSpace(p)) {
				return VerdictTag, "place"
			}
		}
		return VerdictSkip, "elsewhere"
	}
	for _, p := range r.Places {
		if NamesTerm(text, p) {
			return VerdictTag, "merchant_city"
		}
	}
	return VerdictAsk, "date"
}

// NamesTerm reports whether text holds term as whole words, ignoring case: "tiles" is in "UPI SHARMA
// TILES" but not in "STILES".
func NamesTerm(text, term string) bool {
	term = strings.ToLower(strings.TrimSpace(term))
	if term == "" {
		return false
	}
	text = strings.ToLower(text)
	for from := 0; from <= len(text)-len(term); {
		i := strings.Index(text[from:], term)
		if i < 0 {
			return false
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[i+len(term):])
		if (i == 0 || !wordRune(before)) && (i+len(term) == len(text) || !wordRune(after)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(text[i:])
		from = i + size
	}
	return false
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

type ctxRow struct {
	id         int64
	name       string
	start      *time.Time
	end        *time.Time
	group      *int64
	members    []int64
	places     []string
	budget     *int64
	terms      []string
	categories []int64
	statusOpen bool
}

func loadCtx(ctx context.Context, q db.Q, hh, id int64) (ctxRow, error) {
	var c ctxRow
	var status string
	err := q.QueryRow(ctx, `SELECT c.id, c.name, c.starts_on, c.ends_on, c.splitwise_group_id, c.budget_paise, c.status,
		COALESCE((SELECT array_agg(m.member_id ORDER BY m.member_id) FROM context_member m WHERE m.context_id = c.id AND m.member_id IS NOT NULL), '{}'),
		COALESCE((SELECT array_agg(coalesce(p.city, p.label)) FROM context_place cp JOIN place p ON p.id = cp.place_id
		          WHERE cp.context_id = c.id AND coalesce(p.city, p.label) IS NOT NULL), '{}'),
		c.match_terms, c.category_account_ids
		FROM context c WHERE c.id = $1 AND c.household_id = $2`, id, hh).
		Scan(&c.id, &c.name, &c.start, &c.end, &c.group, &c.budget, &status, &c.members, &c.places, &c.terms, &c.categories)
	c.statusOpen = status == "active"
	return c, err
}

// payeeNoise is words of a payee name that say nothing about which payee it is, on top of the payment
// words match.Tokens drops.
var payeeNoise = map[string]bool{
	"bank": true, "india": true, "indian": true, "limited": true, "private": true, "payments": true, "payment": true,
	"online": true, "services": true, "service": true, "merchant": true, "store": true, "stores": true, "shop": true,
	"enterprises": true, "enterprise": true, "traders": true, "trading": true, "company": true, "order": true,
	"wallet": true, "paytm": true, "gpay": true, "googlepay": true, "google": true, "phonepe": true, "bharatpe": true,
	"razorpay": true, "billdesk": true, "cashfree": true, "ccavenue": true, "payu": true, "transfer": true,
	"mobile": true, "bill": true, "account": true, "card": true, "refund": true, "cash": true, "deposit": true,
	"withdrawal": true, "charges": true, "charge": true, "money": true, "sent": true, "received": true,
}

// PayeeWords are the words of a payee name worth learning: four letters or more, not payment noise.
func PayeeWords(counterparty string) []string {
	var out []string
	for w := range match.Tokens(counterparty) {
		if len(w) >= 4 && !payeeNoise[w] && strings.Trim(w, "0123456789") == w {
			out = append(out, w)
		}
	}
	sort.Strings(out)
	return out
}

// Learned are the payees learned from entries a member tagged to a context by hand.
type Learned struct {
	Words        []string // counterparty words (PayeeWords)
	MerchantKeys []string
}

// Learn reads what a context's hand tags (txn_context set_by 'user') teach: the merchant keys and
// counterparty words of their captured payments. Under a member's row-level security it reads only
// what the member may see.
func Learn(ctx context.Context, q db.Q, id int64) (Learned, error) {
	var l Learned
	rows, err := q.Query(ctx, `SELECT DISTINCT COALESCE(tp.merchant_key, ''), COALESCE(tp.counterparty, '')
		FROM txn_context tc JOIN txn_proposal tp ON tp.entry_id = tc.entry_id
		WHERE tc.context_id = $1 AND tc.set_by = 'user'`, id)
	if err != nil {
		return l, err
	}
	defer rows.Close()
	words, keys := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var key, cp string
		if err := rows.Scan(&key, &cp); err != nil {
			return l, err
		}
		if key != "" {
			keys[key] = true
		}
		for _, w := range PayeeWords(cp) {
			words[w] = true
		}
	}
	if err := rows.Err(); err != nil {
		return l, err
	}
	for w := range words {
		l.Words = append(l.Words, w)
	}
	for k := range keys {
		l.MerchantKeys = append(l.MerchantKeys, k)
	}
	sort.Strings(l.Words)
	sort.Strings(l.MerchantKeys)
	return l, nil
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

// TagContext tags the debits in an active context's window that its signals place in it (Decide),
// and keeps one batched question per member for the ones it should ask about. A tag already there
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
	learned, err := Learn(ctx, q, id)
	if err != nil {
		return t, err
	}
	rules := Rules{Group: c.group, Terms: append(append([]string{}, c.terms...), learned.Words...),
		MerchantKeys: learned.MerchantKeys, Categories: c.categories, Places: c.places}
	end := today
	if c.end != nil {
		end = *c.end
	} else if lim := c.start.AddDate(0, 0, OpenWindowDays); lim.Before(end) {
		end = lim
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, e.narration, -p.amount_paise,
		COALESCE(prop.counterparty, ''), COALESCE(prop.merchant_key, ''), COALESCE(prop.city, ''), sw.group_id,
		COALESCE((SELECT tp.category_account_id FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.category_account_id IS NOT NULL
		          ORDER BY tp.id DESC LIMIT 1),
		         (SELECT cp.account_id FROM entry_lines(e.id) cp JOIN account a ON a.id = cp.account_id
		          WHERE cp.amount_paise > 0 AND a.kind = 'expense'
		            AND NOT EXISTS (SELECT 1 FROM account_registry r WHERE r.account_id = a.id) ORDER BY cp.amount_paise DESC LIMIT 1)),
		COALESCE(CASE WHEN ta.spent_by_member_id = ANY($5) THEN ta.spent_by_member_id END,
		         CASE WHEN ar.legal_owner_member_id = ANY($5) THEN ar.legal_owner_member_id END,
		         (SELECT min(aa.member_id) FROM account_access aa WHERE aa.registry_id = ar.id AND aa.member_id = ANY($5)))
		FROM journal_entry e
		JOIN posting p ON p.entry_id = e.id AND p.amount_paise < 0
		JOIN account_registry ar ON ar.account_id = p.account_id AND ar.household_id = e.household_id
		LEFT JOIN txn_attribution ta ON ta.entry_id = e.id
		LEFT JOIN LATERAL (SELECT tp.counterparty, tp.merchant_key, pl.city FROM txn_proposal tp LEFT JOIN place pl ON pl.id = tp.place_id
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
		err := r.Scan(&x.EntryID, &x.Date, &x.Narration, &x.AmountPaise, &x.Counterpart, &x.MerchantKey, &x.PlaceCity,
			&x.GroupID, &x.CategoryID, &ask)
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
		v, _ := Decide(x, rules)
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
