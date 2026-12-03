package capture

import (
	"context"
	"fmt"
	"time"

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
		title := fmt.Sprintf("%d transaction(s) from today need a category (%s spent)", len(items), money.Format(total))
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "digest",
			DedupeKey: fmt.Sprintf("digest:%d:%s", m, day), Title: title, Payload: map[string]any{"items": items}}); err != nil {
			return 0, err
		}
	}
	return len(order), nil
}
