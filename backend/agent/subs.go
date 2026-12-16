package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Subscription creep (package C2), without a model: a trial about to turn paid, a service the
// member may no longer use, the same service paid twice, and a subscription whose charges the member
// keeps splitting become cards. Taps are handled here; words go to the model, which has
// list_subscriptions and update_subscription. Trial and price notices are found in oblig (from mail).

// Review limits.
const (
	unusedAskEvery = 180 // days between "still using it?" for one subscription
	trialSoonDays  = 2   // remind this many days before a trial ends
	yearlyAskDays  = 14  // ask about a yearly one only this close to its renewal
)

// SubReview counts one review pass.
type SubReview struct {
	Cards int `json:"cards"`
}

type subRow struct {
	id, member           int64
	title, name          string
	expected             *int64
	dueBy, trialEnds     *time.Time
	matcher              oblig.Matcher
	verdict              *string
	verdictAt, askedAt   *time.Time
	split                bool
	charges, yearCharges int
	yearPaise            int64
	lastEntry            *int64
	lastSplitWith        []string
	lastGroupID          *int64
	lastGroupName        *string
}

func loadSubs(ctx context.Context, q db.Q, hh int64, since time.Time) ([]subRow, error) {
	rows, err := q.Query(ctx, `SELECT o.id, o.member_id, o.title, COALESCE(o.counterparty, ''), o.expected_paise, o.due_by,
		  i.trial_ends_on, o.matcher, i.verdict, i.verdict_at, i.asked_at,
		  (COALESCE(cardinality(i.split_with), 0) > 0 OR i.split_group_id IS NOT NULL),
		  (SELECT count(*) FROM obligation_match m WHERE m.obligation_id = o.id AND m.entry_id IS NOT NULL),
		  (SELECT count(*) FROM obligation_match m JOIN journal_entry e ON e.id = m.entry_id
		    WHERE m.obligation_id = o.id AND e.entry_date >= $2),
		  (SELECT COALESCE(sum(-p.amount_paise), 0) FROM obligation_match m JOIN journal_entry e ON e.id = m.entry_id
		    JOIN posting p ON p.entry_id = e.id JOIN account_registry r ON r.account_id = p.account_id
		    WHERE m.obligation_id = o.id AND p.amount_paise < 0 AND e.entry_date >= $2),
		  (SELECT m.entry_id FROM obligation_match m WHERE m.obligation_id = o.id AND m.entry_id IS NOT NULL
		    ORDER BY m.id DESC LIMIT 1)
		FROM obligation o LEFT JOIN subscription_info i ON i.obligation_id = o.id
		WHERE o.household_id = $1 AND o.kind = 'subscription' AND o.status IN ('open', 'escalated') AND o.member_id IS NOT NULL
		ORDER BY o.id`, hh, since)
	if err != nil {
		return nil, err
	}
	var out []subRow
	var r subRow
	var m []byte
	_, err = pgx.ForEachRow(rows, []any{&r.id, &r.member, &r.title, &r.name, &r.expected, &r.dueBy, &r.trialEnds, &m,
		&r.verdict, &r.verdictAt, &r.askedAt, &r.split, &r.charges, &r.yearCharges, &r.yearPaise, &r.lastEntry}, func() error {
		x := r
		x.matcher = oblig.Matcher{}
		_ = json.Unmarshal(m, &x.matcher)
		if x.name == "" {
			x.name = strings.TrimPrefix(x.title, "Subscription: ")
		}
		out = append(out, x)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].lastEntry == nil || out[i].split {
			continue
		}
		err := q.QueryRow(ctx, `SELECT split_with, split_group_id, split_group_name FROM txn_proposal
			WHERE household_id = $1 AND entry_id = $2 AND (COALESCE(cardinality(split_with), 0) > 0 OR split_group_id IS NOT NULL)
			ORDER BY id LIMIT 1`, hh, *out[i].lastEntry).Scan(&out[i].lastSplitWith, &out[i].lastGroupID, &out[i].lastGroupName)
		if err != nil && err != pgx.ErrNoRows {
			return nil, err
		}
	}
	return out, nil
}

func per(rec string) string {
	if rec == "yearly" {
		return "a year"
	}
	return "a month"
}

// ReviewSubscriptions posts subscription cards for the household. /tick runs it after the
// obligations pass; each card's key keeps it from being posted twice.
func ReviewSubscriptions(ctx context.Context, sys *pgxpool.Pool, hh int64, now time.Time) (SubReview, error) {
	var res SubReview
	n := now.In(IST)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	subs, err := loadSubs(ctx, sys, hh, today.AddDate(-1, 0, 0))
	if err != nil {
		return res, err
	}
	post := func(member int64, key, title, body string, opts []string, flag map[string]any) error {
		var seen bool
		if err := sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2)`,
			hh, fmt.Sprintf("agent:%d:%s", member, key)).Scan(&seen); err != nil || seen {
			return err
		}
		res.Cards++
		return oblig.SubCard(ctx, sys, hh, member, key, title, body, opts, flag)
	}
	askedUnused := map[int64]bool{}
	for i, s := range subs {
		if oblig.IsInvestment(s.name) {
			continue // a SIP is saving, not a subscription to drop
		}
		decided := s.verdict != nil
		// A trial about to turn paid that the member hasn't decided on.
		if s.trialEnds != nil && !decided {
			left := int(s.trialEnds.Sub(today).Hours() / 24)
			if left >= 0 && left <= trialSoonDays {
				when := "tomorrow"
				switch left {
				case 0:
					when = "today"
				case 2:
					when = "in 2 days"
				}
				charge := "it starts charging"
				if s.expected != nil {
					charge = "it charges " + Rupees(*s.expected) + " " + per(s.matcher.Recurrence)
				}
				if err := post(s.member, fmt.Sprintf("trial_soon:%d", s.id), fmt.Sprintf("%s trial ends %s", s.name, when),
					fmt.Sprintf("After %s %s. Cancel before then if you don't want it.", s.trialEnds.Format("2 Jan"), charge),
					[]string{oblig.SubKeep, oblig.SubCancel}, map[string]any{"kind": oblig.KindSubTrial, "obligation_id": s.id}); err != nil {
					return res, err
				}
			}
		}
		// Charges the member split last time: split every one that way?
		if !s.split && (len(s.lastSplitWith) > 0 || s.lastGroupID != nil) {
			with := strings.Join(s.lastSplitWith, ", ")
			if with == "" && s.lastGroupName != nil {
				with = "the " + *s.lastGroupName + " group"
			}
			if with != "" {
				if err := post(s.member, fmt.Sprintf("share:%d", s.id), fmt.Sprintf("Split %s every time?", s.name),
					fmt.Sprintf("You split the last %s charge with %s. I can mark every charge to be split that way, so you aren't asked each time.", s.name, with),
					[]string{oblig.SubSplitYes, oblig.SubSplitNo}, map[string]any{"kind": oblig.KindSubShare, "obligation_id": s.id,
						"entry_ids": []int64{*s.lastEntry}}); err != nil {
					return res, err
				}
			}
		}
		// The same service paid twice (two accounts, or two members).
		for _, o := range subs[:i] {
			if !sameService(o, s) {
				continue
			}
			body := fmt.Sprintf("%s is charged on two subscriptions", s.name)
			if s.expected != nil && o.expected != nil {
				body = fmt.Sprintf("%s is charged twice: %s and %s %s", s.name, Rupees(*o.expected), Rupees(*s.expected), per(s.matcher.Recurrence))
			}
			if o.member != s.member {
				body += " (one is another member's)"
			}
			if err := post(s.member, fmt.Sprintf("sub_dup:%d:%d", o.id, s.id), fmt.Sprintf("Paying for %s twice?", s.name),
				body+". If one isn't needed, cancel it and I'll stop expecting it.", []string{oblig.SubCancel, "Both needed"},
				map[string]any{"kind": oblig.KindSubDuplicate, "obligation_id": s.id}); err != nil {
				return res, err
			}
		}
		// Still using it? Once in a while, one card a day per member at most.
		if askedUnused[s.member] || s.trialEnds != nil {
			continue
		}
		if s.verdict != nil && *s.verdict == "cancel" {
			continue
		}
		since := func(t *time.Time) bool { return t == nil || now.Sub(*t) > unusedAskEvery*24*time.Hour }
		if !since(s.askedAt) || !since(s.verdictAt) {
			continue
		}
		yearly := s.matcher.Recurrence == "yearly"
		if yearly {
			if s.charges < 1 || s.dueBy == nil || s.dueBy.Sub(today) > yearlyAskDays*24*time.Hour || s.dueBy.Before(today) {
				continue
			}
		} else if s.charges < 3 {
			continue
		}
		var recent bool
		if err := sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_item WHERE household_id = $1 AND member_id = $2
			AND payload->'flag'->>'kind' = $3 AND created_at > $4)`, hh, s.member, oblig.KindSubUnused, now.Add(-24*time.Hour)).Scan(&recent); err != nil {
			return res, err
		}
		if recent {
			askedUnused[s.member] = true
			continue
		}
		cost := "It renews"
		if s.expected != nil {
			cost = fmt.Sprintf("It costs %s %s", Rupees(*s.expected), per(s.matcher.Recurrence))
		}
		if s.yearPaise > 0 && !yearly {
			cost += fmt.Sprintf(": %s over the last year (%d charges)", Rupees(s.yearPaise), s.yearCharges)
		}
		if yearly && s.dueBy != nil {
			cost += " on " + s.dueBy.Format("2 Jan")
		}
		if err := post(s.member, fmt.Sprintf("unused:%d:%s", s.id, today.Format("2006-01")), fmt.Sprintf("Still using %s?", s.name),
			cost+". If you don't use it any more, cancel it and I'll stop expecting it.", []string{oblig.SubUsing, oblig.SubCancel},
			map[string]any{"kind": oblig.KindSubUnused, "obligation_id": s.id}); err != nil {
			return res, err
		}
		if _, err := sys.Exec(ctx, `INSERT INTO subscription_info (obligation_id, household_id, asked_at) VALUES ($1, $2, now())
			ON CONFLICT (obligation_id) DO UPDATE SET asked_at = now()`, s.id, hh); err != nil {
			return res, err
		}
		askedUnused[s.member] = true
	}
	return res, nil
}

// sameService: two subscriptions to one service (same merchant key, or the same name), on
// different obligations.
func sameService(a, b subRow) bool {
	if a.matcher.MerchantKey != "" && a.matcher.MerchantKey == b.matcher.MerchantKey {
		return true
	}
	wa, wb := strings.Join(a.matcher.CounterpartyWords, " "), strings.Join(b.matcher.CounterpartyWords, " ")
	return wa != "" && wb != "" && match.TextScore(wa, wb) >= 0.8 && match.TextScore(wb, wa) >= 0.8
}

// answerSub handles a tap on a subscription card. ok is false when the option isn't the card's.
func (a *Agent) answerSub(ctx context.Context, hh, member, itemID int64, card flagCard, option string) (Answer, bool, error) {
	f := *card.Flag
	s := a.session(hh, member, 0)
	var done string
	err := db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
		name, err := subName(ctx, tx, hh, f.ObligationID)
		if err != nil {
			return err
		}
		set := func(u oblig.SubUpdate, summary string) error {
			_, err := s.setSubscription(ctx, tx, f.ObligationID, u, summary)
			return err
		}
		verdict := func(v string) *string { return &v }
		switch option {
		case oblig.SubKeep, oblig.SubUsing, "Both needed":
			done = "Noted, keeping " + name + "."
			return set(oblig.SubUpdate{Verdict: verdict("using")}, "Keeping "+name)
		case oblig.SubCancel:
			how, err := cancelHow(ctx, tx, hh, f.ObligationID)
			if err != nil {
				return err
			}
			done = fmt.Sprintf("OK. Cancel %s in its app or website%s. I'll stop expecting it once no charge comes, and tell you if it charges again.", name, how)
			w, err := postCancelDraft(ctx, tx, hh, member, f.ObligationID)
			if err != nil {
				return err
			}
			done += w
			return set(oblig.SubUpdate{Verdict: verdict("cancel")}, "Cancelling "+name)
		case oblig.SubSplitYes:
			if len(f.EntryIDs) == 0 {
				return fmt.Errorf("%w: no charge to copy the split from", ErrInvalid)
			}
			var with []string
			var gid *int64
			var gname *string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(split_with, '{}'), split_group_id, split_group_name FROM txn_proposal
				WHERE household_id = $1 AND entry_id = $2 AND (COALESCE(cardinality(split_with), 0) > 0 OR split_group_id IS NOT NULL)
				ORDER BY id LIMIT 1`, hh, f.EntryIDs[0]).Scan(&with, &gid, &gname); err != nil {
				return err
			}
			who := strings.Join(with, ", ")
			if who == "" && gname != nil {
				who = "the " + *gname + " group"
			}
			done = fmt.Sprintf("Every %s charge will be marked to split with %s from now on.", name, who)
			return set(oblig.SubUpdate{SplitWith: &with, SplitGroupID: gid, SplitGroupName: gname}, "Splitting "+name+" with "+who)
		case oblig.SubSplitNo:
			done = "OK, I won't split it."
			return nil
		case oblig.SubNotCancel:
			how, err := cancelHow(ctx, tx, hh, f.ObligationID)
			if err != nil {
				return err
			}
			done = fmt.Sprintf("Cancel %s now in its app or website%s. I'll keep watching.", name, how)
			w, err := postCancelDraft(ctx, tx, hh, member, f.ObligationID)
			done += w
			return err
		case oblig.SubRefundDue:
			_, due, err := s.expectRefund(ctx, tx, f.Merchant, f.ExpectPaise, "charged after cancelling", "flag:"+card.Key, f.EntryIDs)
			if err != nil {
				return err
			}
			done = fmt.Sprintf("I'll watch for %s back from %s by %s.", Rupees(f.ExpectPaise), display(f.Merchant), due.Format("2 Jan"))
			w, err := postChargeDraft(ctx, tx, hh, member, f.Merchant, "charged after cancelling", f.ExpectPaise, f.EntryIDs, "flag:"+card.Key)
			done += w
			return err
		}
		return errNotOption
	})
	if err == errNotOption {
		return Answer{}, false, nil
	}
	if err != nil {
		return Answer{}, true, err
	}
	return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
}

var errNotOption = fmt.Errorf("not an option")

func subName(ctx context.Context, q db.Q, hh, id int64) (string, error) {
	var title, cp string
	err := q.QueryRow(ctx, `SELECT title, COALESCE(counterparty, '') FROM obligation WHERE household_id = $1 AND id = $2`, hh, id).Scan(&title, &cp)
	if err == pgx.ErrNoRows {
		return "", ErrNotFound
	}
	if cp == "" {
		cp = strings.TrimPrefix(title, "Subscription: ")
	}
	return cp, err
}

// cancelHow says where to stop the autopay behind a subscription, when one is on record.
func cancelHow(ctx context.Context, q db.Q, hh, id int64) (string, error) {
	var kind string
	err := q.QueryRow(ctx, `SELECT kind FROM mandate WHERE household_id = $1 AND obligation_id = $2 AND status = 'active'
		ORDER BY last_seen_on DESC LIMIT 1`, hh, id).Scan(&kind)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	switch kind {
	case "upi_autopay":
		return ", and revoke its AutoPay in your UPI app (Manage AutoPay)", err
	case "emandate":
		return ", and cancel its e-mandate in your bank's app", err
	case "standing_instruction", "card":
		return ", and remove the saved card's standing instruction in your bank's app", err
	}
	return ", and stop its autopay", err
}

// setSubscription records a decision about a subscription (logged; undo puts the old one back).
func (s *session) setSubscription(ctx context.Context, q db.Q, id int64, u oblig.SubUpdate, summary string) (int64, error) {
	before, err := oblig.SetSubscription(ctx, q, s.hh, id, u)
	if err != nil {
		return 0, err
	}
	return s.logAction(ctx, q, "update_subscription", map[string]any{"obligation_id": id, "update": u}, summary,
		map[string]any{"restore_subscription": map[string]any{"obligation_id": id, "before": before}})
}

var subTools = []router.Tool{
	{Name: "list_subscriptions", Description: "Every subscription the member pays (found from repeated charges, " +
		"mandates, trial and price emails) and every autopay mandate (UPI AutoPay, e-mandate/NACH, standing " +
		"instruction) on their accounts. Subscriptions: amount and how often, next charge, charges and spend over the " +
		"last year, a free trial's end, an announced new price, who it is split with, and whether the member said they " +
		"use it or will cancel. Mandates: payee, kind, account, amount or limit, status (active, paused, revoked), " +
		"last charge.", Schema: noArgs()},
}

var updateSubTool = router.Tool{Name: "update_subscription", Description: "Record what the member said about a " +
	"subscription from list_subscriptions: that they use it (verdict using), will cancel it (verdict cancel: it stops " +
	"being expected once no charge comes, and a later charge is flagged), or who every charge is split with " +
	"(split_with names; an empty list stops splitting). Only after the member said so. Can be undone.",
	Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["obligation_id"], "properties": {
  "obligation_id": {"type": "integer"},
  "verdict": {"type": "string", "enum": ["using", "cancel"]},
  "split_with": {"type": "array", "maxItems": 10, "items": {"type": "string", "minLength": 1, "maxLength": 60}}}}`)}

func (s *session) updateSubscriptionCall(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		ObligationID int64     `json:"obligation_id"`
		Verdict      *string   `json:"verdict"`
		SplitWith    *[]string `json:"split_with"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	// Only a subscription the member can see.
	var ok bool
	if err := s.asMember(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obligation WHERE id = $1 AND kind = 'subscription')`, in.ObligationID).Scan(&ok)
	}); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: no subscription %d the member can see", ErrInvalid, in.ObligationID)
	}
	if in.Verdict == nil && in.SplitWith == nil {
		return nil, fmt.Errorf("%w: give verdict or split_with", ErrInvalid)
	}
	u := oblig.SubUpdate{Verdict: in.Verdict, SplitWith: in.SplitWith}
	var id int64
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) (err error) {
		name, err := subName(ctx, tx, s.hh, in.ObligationID)
		if err != nil {
			return err
		}
		id, err = s.setSubscription(ctx, tx, in.ObligationID, u, "Updated "+name)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"done": "updated", "action_id": id}, nil
}

// subscriptions is list_subscriptions, under the member's row-level security.
func (s *session) subscriptions(ctx context.Context) (any, error) {
	var out struct {
		Subscriptions []map[string]any `json:"subscriptions"`
		Mandates      []map[string]any `json:"mandates"`
	}
	out.Subscriptions, out.Mandates = []map[string]any{}, []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		list, err := ListSubscriptions(ctx, tx, s.today())
		if err != nil {
			return err
		}
		for _, x := range list.Subscriptions {
			m := map[string]any{"obligation_id": x.ID, "name": x.Name, "every": x.Recurrence, "amount": rupeesPtr(x.AmountPaise),
				"next_charge": x.NextCharge, "charges_last_year": x.YearCharges, "spent_last_year": Rupees(x.YearPaise)}
			if x.NextCharge != "" {
				if d, ok := s.daysLeft(x.NextCharge); ok {
					m["days_left"] = d
				}
			}
			if x.TrialEndsOn != "" {
				m["free_trial_ends"] = x.TrialEndsOn
			}
			if x.NewPricePaise != nil {
				m["new_price"], m["new_price_from"] = Rupees(*x.NewPricePaise), x.NewPriceFrom
			}
			if len(x.SplitWith) > 0 || x.SplitGroup != "" {
				m["split_with"], m["split_group"] = x.SplitWith, x.SplitGroup
			}
			if x.Verdict != "" {
				m["member_said"] = x.Verdict
			}
			if x.Mandate != "" {
				m["autopay"] = x.Mandate
			}
			out.Subscriptions = append(out.Subscriptions, m)
		}
		for _, x := range list.Mandates {
			out.Mandates = append(out.Mandates, map[string]any{"payee": x.Payee, "kind": x.Kind, "account": x.Account,
				"amount_or_limit": rupeesPtr(x.AmountPaise), "every": x.Recurrence, "status": x.Status,
				"last_charged_on": x.LastChargedOn, "charges_seen": x.Charges, "subscription_id": x.SubscriptionID})
		}
		return nil
	})
	return out, err
}

// SubList is the subscriptions and mandates a member can see (GET /subscriptions, list_subscriptions).
type SubList struct {
	Subscriptions []SubItem     `json:"subscriptions"`
	Mandates      []MandateItem `json:"mandates"`
	// Monthly total of the active subscriptions (yearly ones as a twelfth), in paise.
	MonthlyPaise int64 `json:"monthly_paise"`
}

type SubItem struct {
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	Recurrence    string   `json:"recurrence"`
	AmountPaise   *int64   `json:"amount_paise"`
	NextCharge    string   `json:"next_charge,omitempty"`
	YearCharges   int      `json:"year_charges"`
	YearPaise     int64    `json:"year_paise"`
	TrialEndsOn   string   `json:"trial_ends_on,omitempty"`
	NewPricePaise *int64   `json:"new_price_paise,omitempty"`
	NewPriceFrom  string   `json:"new_price_from,omitempty"`
	SplitWith     []string `json:"split_with"`
	SplitGroup    string   `json:"split_group,omitempty"`
	Verdict       string   `json:"verdict,omitempty"`
	Mandate       string   `json:"mandate,omitempty"` // the autopay kind behind it, when known
	MemberName    string   `json:"member"`
}

type MandateItem struct {
	ID             int64  `json:"id"`
	Payee          string `json:"payee"`
	Kind           string `json:"kind"`
	Account        string `json:"account,omitempty"`
	AmountPaise    *int64 `json:"amount_paise"`
	Recurrence     string `json:"recurrence,omitempty"`
	Status         string `json:"status"`
	LastChargedOn  string `json:"last_charged_on,omitempty"`
	Charges        int    `json:"charges"`
	SubscriptionID *int64 `json:"subscription_id,omitempty"`
}

// ListSubscriptions reads what the member can see (call it inside db.AsMember).
func ListSubscriptions(ctx context.Context, tx pgx.Tx, today time.Time) (SubList, error) {
	out := SubList{Subscriptions: []SubItem{}, Mandates: []MandateItem{}}
	since := today.AddDate(-1, 0, 0)
	rows, err := tx.Query(ctx, `SELECT o.id, COALESCE(NULLIF(o.counterparty, ''), regexp_replace(o.title, '^Subscription: ', '')),
		  COALESCE(o.matcher->>'recurrence', 'monthly'), o.expected_paise, COALESCE(to_char(o.due_by, 'YYYY-MM-DD'), ''),
		  (SELECT count(*) FROM obligation_match m JOIN journal_entry e ON e.id = m.entry_id
		    WHERE m.obligation_id = o.id AND e.entry_date >= $1),
		  (SELECT COALESCE(sum(-p.amount_paise), 0) FROM obligation_match m JOIN journal_entry e ON e.id = m.entry_id
		    JOIN posting p ON p.entry_id = e.id JOIN account_registry r ON r.account_id = p.account_id
		    WHERE m.obligation_id = o.id AND p.amount_paise < 0 AND e.entry_date >= $1),
		  COALESCE(to_char(i.trial_ends_on, 'YYYY-MM-DD'), ''), i.new_price_paise, COALESCE(to_char(i.new_price_from, 'YYYY-MM-DD'), ''),
		  COALESCE(i.split_with, '{}'), COALESCE(i.split_group_name, ''), COALESCE(i.verdict, ''),
		  COALESCE((SELECT md.kind FROM mandate md WHERE md.obligation_id = o.id AND md.status = 'active' LIMIT 1), ''),
		  COALESCE((SELECT display_name FROM member WHERE id = o.member_id), '')
		FROM obligation o LEFT JOIN subscription_info i ON i.obligation_id = o.id
		WHERE o.kind = 'subscription' AND o.status IN ('open', 'escalated')
		ORDER BY o.due_by NULLS LAST, o.id`, since)
	if err != nil {
		return out, err
	}
	var x SubItem
	if _, err := pgx.ForEachRow(rows, []any{&x.ID, &x.Name, &x.Recurrence, &x.AmountPaise, &x.NextCharge, &x.YearCharges,
		&x.YearPaise, &x.TrialEndsOn, &x.NewPricePaise, &x.NewPriceFrom, &x.SplitWith, &x.SplitGroup, &x.Verdict, &x.Mandate,
		&x.MemberName}, func() error {
		y := x
		out.Subscriptions = append(out.Subscriptions, y)
		if y.AmountPaise != nil && y.Verdict != "cancel" {
			if y.Recurrence == "yearly" {
				out.MonthlyPaise += *y.AmountPaise / 12
			} else {
				out.MonthlyPaise += *y.AmountPaise
			}
		}
		return nil
	}); err != nil {
		return out, err
	}
	rows, err = tx.Query(ctx, `SELECT md.id, md.payee, md.kind, COALESCE(NULLIF(concat_ws(' ', r.institution, r.last4), ''), ''),
		  md.amount_paise, COALESCE(md.recurrence, ''), md.status, COALESCE(to_char(md.last_charged_on, 'YYYY-MM-DD'), ''),
		  md.charges, md.obligation_id
		FROM mandate md LEFT JOIN account_registry r ON r.id = md.registry_id
		ORDER BY md.status = 'active' DESC, md.last_seen_on DESC, md.id`)
	if err != nil {
		return out, err
	}
	var m MandateItem
	_, err = pgx.ForEachRow(rows, []any{&m.ID, &m.Payee, &m.Kind, &m.Account, &m.AmountPaise, &m.Recurrence, &m.Status,
		&m.LastChargedOn, &m.Charges, &m.SubscriptionID}, func() error {
		out.Mandates = append(out.Mandates, m)
		return nil
	})
	return out, err
}
