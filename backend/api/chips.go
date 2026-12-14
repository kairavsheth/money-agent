package api

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contacts"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/home"
)

// historyPerPayee: the household's last 20 filed answers for each payment's payee (same merchant
// key and direction), newest first, which rank the card's chips. Read for the household, on the
// system pool: only the answers' shape (category, who for, split, plan) reaches the card.
func historyPerPayee(ctx context.Context, q db.Q, hh, me int64, ids []int64, now time.Time) (map[int64][]home.Past, error) {
	out := map[int64][]home.Past{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT t.id, cat.name, h.spent_for, h.spent_for_member_id, COALESCE(h.spent_by_member_id, h.member_id),
			h.split_group_id, h.split_group_name, COALESCE(h.split_with, '{}'), h.context_id,
			EXTRACT(EPOCH FROM ($3::timestamptz - COALESCE(h.decided_at, h.created_at))) / 86400
		FROM txn_proposal t
		JOIN LATERAL (SELECT h.* FROM txn_proposal h
			WHERE h.household_id = t.household_id AND h.merchant_key = t.merchant_key AND h.direction = t.direction AND h.id <> t.id
			  AND h.status IN ('confirmed','edited') AND h.category_account_id IS NOT NULL
			ORDER BY COALESCE(h.decided_at, h.created_at) DESC LIMIT 20) h ON true
		JOIN account cat ON cat.id = h.category_account_id AND cat.closed_on IS NULL -- a hidden category is never offered
		WHERE t.household_id = $1 AND t.id = ANY($2) AND t.merchant_key IS NOT NULL AND t.merchant_key <> ''
		ORDER BY t.id, COALESCE(h.decided_at, h.created_at) DESC`, hh, ids, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id                  int64
			cat                 string
			spentFor, groupName *string
			forMember, spender  *int64
			group, ctxID        *int64
			people              []string
			age                 float64
		)
		if err := rows.Scan(&id, &cat, &spentFor, &forMember, &spender, &group, &groupName, &people, &ctxID, &age); err != nil {
			return nil, err
		}
		p := home.Past{Category: cat, For: forKey(spentFor, forMember, spender, me), AgeDays: age}
		if p.For == "shared" {
			p.Split, p.SplitName = splitKey(group, groupName, people)
		}
		if ctxID != nil {
			p.ContextID = *ctxID
		}
		out[id] = append(out[id], p)
	}
	return out, rows.Err()
}

// forPrior: how the household answered "who was it for?" for each category over the last 180 days.
func forPrior(ctx context.Context, q db.Q, hh, me int64, now time.Time) (map[string][]home.ForCount, error) {
	rows, err := q.Query(ctx, `SELECT cat.name, h.spent_for, h.spent_for_member_id, COALESCE(h.spent_by_member_id, h.member_id), count(*)::int
		FROM txn_proposal h JOIN account cat ON cat.id = h.category_account_id AND cat.closed_on IS NULL -- a hidden category is never offered
		WHERE h.household_id = $1 AND h.status IN ('confirmed','edited') AND h.direction = 'debit' AND h.spent_for IS NOT NULL
		  AND COALESCE(h.decided_at, h.created_at) > $2::timestamptz - interval '180 days'
		GROUP BY 1, 2, 3, 4`, hh, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sums := map[string]map[string]int{}
	for rows.Next() {
		var (
			cat, spentFor      string
			forMember, spender *int64
			n                  int
		)
		if err := rows.Scan(&cat, &spentFor, &forMember, &spender, &n); err != nil {
			return nil, err
		}
		k := forKey(&spentFor, forMember, spender, me)
		if sums[cat] == nil {
			sums[cat] = map[string]int{}
		}
		sums[cat][k] += n
	}
	out := map[string][]home.ForCount{}
	for cat, m := range sums {
		for k, n := range m {
			out[cat] = append(out[cat], home.ForCount{For: k, N: n})
		}
		sort.Slice(out[cat], func(i, j int) bool {
			a, b := out[cat][i], out[cat][j]
			return a.N > b.N || a.N == b.N && a.For < b.For
		})
	}
	return out, rows.Err()
}

// splitPrior: who the member split each category with over the last 180 days (their own payments,
// any payee), newest first: "Dining is split in Flat, Cabs with Rohan".
func splitPrior(ctx context.Context, q db.Q, hh, me int64, now time.Time) (map[string][]home.Past, error) {
	rows, err := q.Query(ctx, `SELECT cat.name, h.split_group_id, h.split_group_name, COALESCE(h.split_with, '{}'),
			EXTRACT(EPOCH FROM ($3::timestamptz - COALESCE(h.decided_at, h.created_at))) / 86400
		FROM txn_proposal h JOIN account cat ON cat.id = h.category_account_id AND cat.closed_on IS NULL -- a hidden category is never offered
		WHERE h.household_id = $1 AND h.member_id = $2 AND h.status IN ('confirmed','edited') AND h.spent_for = 'shared'
		  AND (h.split_group_id IS NOT NULL OR cardinality(h.split_with) > 0)
		  AND COALESCE(h.decided_at, h.created_at) > $3::timestamptz - interval '180 days'
		ORDER BY COALESCE(h.decided_at, h.created_at) DESC LIMIT 300`, hh, me, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]home.Past{}
	for rows.Next() {
		var (
			cat       string
			group     *int64
			groupName *string
			people    []string
			age       float64
		)
		if err := rows.Scan(&cat, &group, &groupName, &people, &age); err != nil {
			return nil, err
		}
		p := home.Past{Category: cat, For: "shared", AgeDays: age}
		p.Split, p.SplitName = splitKey(group, groupName, people)
		out[cat] = append(out[cat], p)
	}
	return out, rows.Err()
}

// nameable: everyone the member can name on a split: household members, Splitwise friends and the
// contacts imported from their phone (with nicknames).
func nameable(ctx context.Context, q db.Q, c capture.Caller, env home.Env) ([]contacts.Person, error) {
	var out []contacts.Person
	for _, m := range env.Members {
		if m.ID != c.MemberID {
			out = append(out, contacts.Person{Name: m.Name, Member: true})
		}
	}
	for _, k := range env.Splitwise {
		if k.Kind == "friend" {
			out = append(out, contacts.Person{Name: k.Name})
		}
	}
	list, err := contacts.List(ctx, q, c.HouseholdID, c.MemberID)
	if err != nil {
		return nil, err
	}
	for _, k := range list {
		out = append(out, contacts.Person{Name: k.Name, Nicknames: k.Nicknames})
	}
	return out, nil
}

// forKey turns a filed "spent for" into the card's key, relative to the member looking: spent on
// the spender themselves (or on this member) is "me".
func forKey(spentFor *string, forMember, spender *int64, me int64) string {
	if spentFor == nil {
		return ""
	}
	switch *spentFor {
	case "family", "shared":
		return *spentFor
	case "member":
		if forMember == nil || (spender != nil && *forMember == *spender) || *forMember == me {
			return "me"
		}
		return fmt.Sprintf("member:%d", *forMember)
	}
	return ""
}

// splitKey: a split as the card's split slot value ("group:12", or "person:A|person:B") and its name.
func splitKey(group *int64, groupName *string, people []string) (string, string) {
	if group != nil && *group != 0 {
		name := ""
		if groupName != nil {
			name = *groupName
		}
		return fmt.Sprintf("group:%d", *group), name
	}
	if len(people) == 0 {
		return "", ""
	}
	ps := append([]string{}, people...)
	sort.Strings(ps)
	keys := make([]string, len(ps))
	for i, p := range ps {
		keys[i] = "person:" + p
	}
	return strings.Join(keys, "|"), strings.Join(ps, ", ")
}

func plansFrom(running []contexts.Context) []home.Plan {
	var out []home.Plan
	for _, x := range running {
		p := home.Plan{ID: x.ID, Name: x.Name}
		if x.StartsOn != nil {
			p.Starts = (*x.StartsOn)[:min(10, len(*x.StartsOn))]
		}
		if x.EndsOn != nil {
			p.Ends = (*x.EndsOn)[:min(10, len(*x.EndsOn))]
		}
		out = append(out, p)
	}
	return out
}

// replyStep: a reply in words on a card the member may already have tapped on. The words fill any
// slots they name, on top of the taps; if the card still has a question, it comes back as Next
// (with every answer so far), the same question a tap would lead to. Otherwise it is filed.
func (s *Server) replyStep(ctx context.Context, tx pgx.Tx, c capture.Caller, p capture.Proposal, f dictation.Fill, fills home.Fills, out Reply) (int, any, error) {
	env, err := s.cardEnv(ctx, tx, c, p.ID)
	if err != nil {
		return 0, nil, err
	}
	t := home.TxnFor(p, env)
	merged := home.Fills{}
	for k, v := range fills {
		if v != "" {
			merged[k] = v
		}
	}
	if f.Category != "" {
		merged[home.SlotCategory] = f.Category
	}
	if p.Direction == "debit" {
		if f.For != "" {
			merged[home.SlotFor] = f.For
		}
		if len(f.SplitWith) > 0 {
			everyone, err := nameable(ctx, tx, c, env)
			if err != nil {
				return 0, nil, err
			}
			var keys []string
			var which *home.Step
			for _, n := range f.SplitWith {
				n = strings.TrimSpace(n)
				// A Splitwise group's name picks the group.
				group := ""
				for _, k := range env.Splitwise {
					if k.Kind == "group" && strings.EqualFold(n, k.Name) {
						group = fmt.Sprintf("group:%d", k.ID)
					}
				}
				if group != "" {
					keys = append(keys, group)
					continue
				}
				// A person by name or nickname; several people fit a partial name: ask which.
				switch hits := contacts.Match(n, everyone); {
				case len(hits) == 1:
					keys = append(keys, "person:"+hits[0])
				case len(hits) > 1 && which == nil:
					which = &home.Step{Slot: home.SlotSplit, Question: "Which " + titleWord(n) + "?", When: home.Fills{home.SlotFor: "shared"}}
					for i, h := range hits {
						if i == 6 {
							break
						}
						which.Chips = append(which.Chips, home.Chip{Label: h, Fills: home.Fills{home.SlotSplit: "person:" + h}})
					}
				default:
					keys = append(keys, "person:"+titleWord(n))
				}
			}
			merged[home.SlotFor] = "shared"
			if which != nil {
				// Each choice carries everyone else already named, so one tap settles the split.
				for i := range which.Chips {
					which.Chips[i].Fills[home.SlotSplit] = strings.Join(append(append([]string{}, keys...), which.Chips[i].Fills[home.SlotSplit]), "|")
				}
				delete(merged, home.SlotSplit)
				out.Fills, out.Next, out.Question = merged, which, which.Question
				return 200, out, nil
			}
			merged[home.SlotSplit] = strings.Join(keys, "|")
		}
		if f.ContextID != 0 {
			merged[home.SlotContext] = strconv.FormatInt(f.ContextID, 10)
		}
	}
	if t.Ask != nil {
		next, step := t.Ask.Next(merged)
		if step != nil {
			out.Fills, out.Next, out.Question = next, step, step.Question
			return 200, out, nil
		}
		merged = next
	}
	if merged[home.SlotCategory] == "" && p.Category == nil && p.Suggested == nil {
		out.Fills, out.Question = merged, "What was it? Say what you bought or pick a category."
		return 200, out, nil
	}
	a := answerFromFills(p, merged)
	a.Note = f.Note
	if _, err := capture.Apply(ctx, tx, c, a, s.now()); err != nil {
		return 0, nil, err
	}
	out.Filed, out.Fills = true, merged
	out.Done = "Filed as " + home.FillsLabel(merged, env, env.History[p.ID])
	return 200, out, nil
}

// answerFromFills is the answer a card's fills file.
func answerFromFills(p capture.Proposal, f home.Fills) capture.Answer {
	a := capture.Answer{ProposalID: p.ID}
	current := ""
	switch {
	case p.Category != nil:
		current = *p.Category
	case p.Suggested != nil:
		current = *p.Suggested
	}
	cat := f[home.SlotCategory]
	switch {
	case cat != "" && cat != current:
		a.Action, a.Category = "change", cat
	default:
		a.Action = "confirm"
		if p.Category != nil && p.Status != "auto_posted" && p.Status != "pending" {
			a.Action, a.Category = "change", current
		}
	}
	if p.Direction != "debit" {
		return a
	}
	switch v := f[home.SlotFor]; {
	case v == "me":
		a.SpentFor = "member"
	case v == "family", v == "shared":
		a.SpentFor = v
	case strings.HasPrefix(v, "member:"):
		if id, err := strconv.ParseInt(strings.TrimPrefix(v, "member:"), 10, 64); err == nil {
			a.SpentFor, a.SpentForMember = "member", &id
		}
	}
	if a.SpentFor == "shared" {
		for _, k := range strings.Split(f[home.SlotSplit], "|") {
			switch {
			case strings.HasPrefix(k, "group:"):
				if id, err := strconv.ParseInt(strings.TrimPrefix(k, "group:"), 10, 64); err == nil {
					a.SplitGroupID = &id
				}
			case strings.HasPrefix(k, "person:"):
				a.SplitWith = append(a.SplitWith, strings.TrimPrefix(k, "person:"))
			}
		}
	}
	// "shares": an uneven split, "me:12000|Rohan:30000" (paise).
	if a.SpentFor == "shared" && f["shares"] != "" {
		a.SplitShares = map[string]int64{}
		for _, part := range strings.Split(f["shares"], "|") {
			i := strings.LastIndex(part, ":")
			if i <= 0 {
				continue
			}
			if v, err := strconv.ParseInt(part[i+1:], 10, 64); err == nil {
				a.SplitShares[part[:i]] = v
			}
		}
	}
	switch v := f[home.SlotContext]; v {
	case "":
	case "none":
		if p.ContextID != nil {
			zero := int64(0)
			a.ContextID = &zero
		}
	default:
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			a.ContextID = &id
		}
	}
	return a
}

// titleWord: "rohan" → "Rohan" (names the words gave in lowercase).
func titleWord(s string) string {
	ws := strings.Fields(s)
	for i, w := range ws {
		ws[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(ws, " ")
}
