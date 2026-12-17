package oblig

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// MatchResult counts one matching pass.
type MatchResult struct {
	Checked      int `json:"checked"`
	Closed       int `json:"closed"`        // refunds, reimbursements, return windows and paid card bills
	Charged      int `json:"charged"`       // subscription charges matched (the obligation rolls on)
	PriceChanges int `json:"price_changes"` // of those, at a different price
	Ambiguous    int `json:"ambiguous"`     // a candidate cleared the threshold but wasn't clear: left open
}

// Match closes open and escalated obligations with the ledger entries that settle them: a refund or
// reimbursement by the matching credit, a subscription charge by each expected debit (the
// obligation then rolls to the next period), a card bill by payments into the card adding up to the
// total due (see matchCardBills). Settlements are left to the settle-up logic (settle.Suggest).
//
// An entry links only when the obligation's best candidate is clear (match.Pick) and the obligation is
// also the entry's clear best among all open obligations; anything ambiguous stays open for a person
// (POST /obligations/{id}/close). One entry closes at most one obligation. Idempotent.
func Match(ctx context.Context, q db.Q, hh int64, now time.Time) (MatchResult, error) {
	var res MatchResult
	obls, err := loadOpen(ctx, q, hh, Refund, Reimbursement, Subscription, ReturnWindow)
	if err != nil {
		return res, err
	}
	type pair struct {
		obl   int
		entry Entry
		score float64
	}
	byObl := make([][]pair, len(obls))
	byEntry := map[int64][]pair{}
	for i, o := range obls {
		if o.matcher.Mode == "sum" {
			continue
		}
		res.Checked++
		if o.kind == Refund && o.sourceRaw != nil {
			var body string
			if err := q.QueryRow(ctx, `SELECT COALESCE(body_redacted, '') FROM raw_event WHERE id = $1`, *o.sourceRaw).Scan(&body); err != nil && !isNoRows(err) {
				return res, err
			}
			obls[i].matcher.MessageWords = MessageWords(body)
			o = obls[i]
		}
		cands, err := candidates(ctx, q, hh, o, now)
		if err != nil {
			return res, fmt.Errorf("obligation %d: %w", o.id, err)
		}
		x := o.expect()
		for _, e := range cands {
			if s := o.matcher.Score(x, e); s > 0 {
				p := pair{obl: i, entry: e, score: s}
				byObl[i] = append(byObl[i], p)
				byEntry[e.ID] = append(byEntry[e.ID], p)
			}
		}
	}
	for i, o := range obls {
		ps := byObl[i]
		if len(ps) == 0 {
			continue
		}
		scores := make([]float64, len(ps))
		for k, p := range ps {
			scores[k] = p.score
		}
		k, ok := match.Pick(scores)
		if !ok {
			if k >= 0 && scores[k] >= match.AutoThreshold {
				res.Ambiguous++
			}
			continue
		}
		best := ps[k]
		// The entry must have this obligation as its own clear best.
		rivals := byEntry[best.entry.ID]
		rs := make([]float64, len(rivals))
		for j, r := range rivals {
			rs[j] = r.score
		}
		if j, ok := match.Pick(rs); !ok || rivals[j].obl != i {
			res.Ambiguous++
			continue
		}
		score := best.score
		// A settled card bill counted every credit into the card, a merchant's refund too: the refund
		// it names takes it back.
		if _, err := q.Exec(ctx, `DELETE FROM obligation_match m USING obligation mo WHERE m.entry_id = $1
			AND mo.id = m.obligation_id AND mo.kind = 'card_bill' AND mo.status NOT IN ('open','escalated')`, best.entry.ID); err != nil {
			return res, err
		}
		linked, err := recordMatch(ctx, q, o.id, best.entry.ID, &score, "auto")
		if err != nil {
			return res, err
		}
		if !linked {
			continue
		}
		if o.kind == Subscription {
			changed, err := charged(ctx, q, hh, o, best.entry)
			if err != nil {
				return res, err
			}
			res.Charged++
			if changed {
				res.PriceChanges++
			}
			continue
		}
		if err := closeOblig(ctx, q, o.id, now); err != nil {
			return res, err
		}
		res.Closed++
	}
	cb, err := matchCardBills(ctx, q, hh, now)
	res.Checked += cb.checked
	res.Closed += cb.closed
	return res, err
}

// candidates are the ledger entries that could settle the obligation (a settled card bill's credits
// included: see Match): postings on a registry account
// the obligation's member owns, manages or uses (any household account when it has no member), in the
// direction and dates it expects, never one already linked to an obligation, reversed, a reversal or
// a household transfer.
func candidates(ctx context.Context, q db.Q, hh int64, o row, now time.Time) ([]Entry, error) {
	x := o.expect()
	slack := o.matcher.WindowDays
	if slack <= 0 {
		slack = match.WindowDays
	}
	from := x.From.AddDate(0, 0, -slack)
	// A recurring charge looks back no further than lookback. A one-off (a refund, a reimbursement)
	// looks from its own date however old: history read late (a backfill, statements imported months
	// on) brings old credits.
	if min := today(now).Add(-lookback); from.Before(min) && o.matcher.Recurrence != "" {
		from = min
	}
	// A refund the name or reference says whose it is may come back to any household account: the
	// member who got the notice often paid with a card another member holds.
	member := o.member
	if o.kind == Refund && (len(o.matcher.CounterpartyWords) > 0 || o.matcher.Reference != "") {
		member = nil
	}
	to := today(now)
	if !x.By.IsZero() && !o.matcher.OpenEnded {
		if b := x.By.AddDate(0, 0, slack); b.Before(to) {
			to = b
		}
	}
	sign := 0
	switch o.matcher.Direction {
	case "credit":
		sign = 1
	case "debit":
		sign = -1
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, p.amount_paise, r.id,
		  e.narration || ' ' || COALESCE((SELECT string_agg(concat_ws(' ', tp.counterparty, tp.reference), ' ')
		    FROM txn_proposal tp WHERE tp.entry_id = e.id), ''),
		  COALESCE((SELECT tp.merchant_key FROM txn_proposal tp WHERE tp.entry_id = e.id AND tp.merchant_key IS NOT NULL
		    ORDER BY tp.id LIMIT 1), '')
		FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE e.household_id = $1 AND r.household_id = $1
		  AND ($2::bigint IS NULL OR r.legal_owner_member_id = $2 OR EXISTS (SELECT 1 FROM account_access a
		       WHERE a.registry_id = r.id AND a.member_id = $2 AND a.role IN ('manager','user')))
		  AND ($3::bigint IS NULL OR r.id = $3)
		  AND e.entry_date BETWEEN $4 AND $5
		  AND ($6 = 0 OR sign(p.amount_paise) = $6)
		  AND e.reverses_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM obligation_match m JOIN obligation mo ON mo.id = m.obligation_id
		    WHERE m.entry_id = e.id AND NOT (mo.kind = 'card_bill' AND mo.status NOT IN ('open','escalated')))
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE t.out_entry_id = e.id OR t.in_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = e.id)
		ORDER BY e.entry_date, e.id`, hh, member, o.matcher.RegistryID, from, to, sign)
	if err != nil {
		return nil, err
	}
	var out []Entry
	var e Entry
	_, err = pgx.ForEachRow(rows, []any{&e.ID, &e.Date, &e.Paise, &e.RegistryID, &e.Text, &e.MerchantKey}, func() error {
		e.Text = strings.TrimSpace(e.Text)
		out = append(out, e)
		return nil
	})
	return out, err
}

// charged rolls a subscription to its next period after a matched charge, and reports a price
// change (more than 2% off the expected amount) to the member, keeping the new price.
func charged(ctx context.Context, q db.Q, hh int64, o row, e Entry) (bool, error) {
	got := abs(e.Paise)
	if got == 0 && o.expected != nil {
		got = *o.expected // matched by hand to an entry not on a registry account
	}
	// Charged a few days early or late: keep the schedule, not the drift.
	next := nextPeriod(e.Date, o.matcher.Recurrence)
	if o.dueBy != nil {
		next = nextPeriod(*o.dueBy, o.matcher.Recurrence)
	}
	changed := o.expected != nil && abs(got-*o.expected)*100 > 2*(*o.expected)
	if _, err := q.Exec(ctx, `UPDATE obligation SET due_by = $2, due_from = NULL, expected_paise = $3, status = 'open'
		WHERE id = $1`, o.id, next, got); err != nil {
		return false, err
	}
	// The charge came: a "no charge seen" question about this subscription is answered.
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = $2 AND status = 'open' AND payload->>'alert' = 'missed'
		  AND (payload->>'obligation_id')::bigint = $3`, hh, KindSubscriptionAlert, o.id); err != nil {
		return false, err
	}
	if err := afterCharge(ctx, q, hh, o, e, got, changed); err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: o.member, Kind: KindSubscriptionAlert,
		DedupeKey: fmt.Sprintf("sub_price:%d:%d", o.id, e.ID),
		Title: fmt.Sprintf("%s now costs %s (was %s)", nameOr(o.counterparty, o.title), splitwise.Rupees(got),
			splitwise.Rupees(*o.expected)),
		Payload: map[string]any{"obligation_id": o.id, "alert": "price_change", "entry_id": e.ID,
			"old_paise": *o.expected, "new_paise": got, "charged_on": e.Date.Format("2006-01-02")}})
	return true, err
}

func nameOr(name, fallback string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return fallback
}
