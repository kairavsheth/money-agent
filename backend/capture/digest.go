package capture

import (
	"context"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/money"
)

// digestAfter: a question unanswered this long moves to the evening digest (spec, Who gets nudged).
const digestAfter = 12 * time.Hour

// DigestItem is one unanswered transaction in a member's evening digest.
type DigestItem struct {
	ProposalID   int64     `json:"proposal_id"`
	OccurredAt   time.Time `json:"occurred_at"`
	AmountPaise  int64     `json:"amount_paise"`
	Direction    string    `json:"direction"`
	Counterparty *string   `json:"counterparty"`
}

// Digest rolls each member's unanswered nudges into one evening item (AGENTS.md: unanswered nudges
// go to the evening digest and are never re-sent). It returns how many members got a digest.
func Digest(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	// An earlier day's digest is replaced by today's, and one whose payments are all answered is done.
	if _, err := q.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
		WHERE i.household_id = $1 AND i.kind = 'digest' AND i.status = 'open'
		  AND (i.dedupe_key < 'digest:' || i.member_id || ':' || $2
		       OR NOT EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(i.payload->'items', '[]'::jsonb)) it
		                      JOIN txn_proposal p ON p.id = (it->>'proposal_id')::bigint AND p.status = 'pending'))`,
		hh, now.In(IST).Format("2006-01-02")); err != nil {
		return 0, err
	}
	rows, err := q.Query(ctx, `UPDATE nudge n SET status = 'digested'
		FROM txn_proposal p
		WHERE n.proposal_id = p.id AND n.household_id = $1 AND n.status = 'pending' AND n.kind = 'details'
		  AND p.status = 'pending' AND n.sent_at < $2
		RETURNING n.member_id, p.id, COALESCE(p.occurred_at, p.occurred_on::timestamptz), p.amount_paise, p.direction, p.counterparty`,
		hh, now.Add(-digestAfter))
	if err != nil {
		return 0, err
	}
	byMember := map[int64][]DigestItem{}
	var order []int64
	for rows.Next() {
		var m int64
		var it DigestItem
		if err := rows.Scan(&m, &it.ProposalID, &it.OccurredAt, &it.AmountPaise, &it.Direction, &it.Counterparty); err != nil {
			rows.Close()
			return 0, err
		}
		if _, ok := byMember[m]; !ok {
			order = append(order, m)
		}
		byMember[m] = append(byMember[m], it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	day := now.In(IST).Format("2006-01-02")
	for _, m := range order {
		items := byMember[m]
		var total int64
		for _, it := range items {
			if it.Direction == "debit" {
				total += it.AmountPaise
			}
		}
		member := m
		// Not "from today": a late alert or a mailbox read again brings older payments (home.digestCard
		// names each with its date).
		title := fmt.Sprintf("%d payment(s) still need a category (%s spent)", len(items), money.Format(total))
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "digest",
			DedupeKey: fmt.Sprintf("digest:%d:%s", m, day), Title: title, Payload: map[string]any{"items": items}}); err != nil {
			return 0, err
		}
	}
	return len(order), overdue(ctx, q, hh, now)
}

// overdueAfter: a details question the spender hasn't answered in this long goes to the account's
// manager as a reminder (spec, Who gets nudged).
const overdueAfter = 3 * 24 * time.Hour

func overdue(ctx context.Context, q db.Q, hh int64, now time.Time) error {
	rows, err := q.Query(ctx, `SELECT DISTINCT p.id, p.registry_id, n.member_id, p.amount_paise, p.counterparty
		FROM nudge n JOIN txn_proposal p ON p.id = n.proposal_id
		WHERE n.household_id = $1 AND n.kind = 'details' AND n.status IN ('pending','digested')
		  AND p.status = 'pending' AND p.registry_id IS NOT NULL AND n.sent_at < $2`, hh, now.Add(-overdueAfter))
	if err != nil {
		return err
	}
	type late struct {
		pid, reg, asked, amount int64
		cp                      *string
	}
	var all []late
	for rows.Next() {
		var l late
		if err := rows.Scan(&l.pid, &l.reg, &l.asked, &l.amount, &l.cp); err != nil {
			rows.Close()
			return err
		}
		all = append(all, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range all {
		acct, err := attrib.LoadAccount(ctx, q, l.reg)
		if err != nil {
			return err
		}
		what := money.Format(l.amount)
		if l.cp != nil && *l.cp != "" {
			what += " at " + *l.cp
		}
		for _, m := range acct.Managers {
			if m == l.asked {
				continue
			}
			member := m
			if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "details_overdue",
				DedupeKey: fmt.Sprintf("overdue:%d:%d", l.pid, m),
				Title:     "Still unanswered after 3 days: " + what,
				Payload:   map[string]any{"proposal_id": l.pid, "asked_member_id": l.asked}}); err != nil {
				return err
			}
		}
	}
	return nil
}
