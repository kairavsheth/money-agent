package settle

import (
	"context"
	"fmt"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/upi"
)

// SuggestMin is the smallest balance worth a settle-up suggestion.
const SuggestMin int64 = 100_00

// Suggest keeps one open settle_up inbox item per balance of at least SuggestMin: it goes to the
// debtor (the admin for the pool), names the amount and, when the creditor has a UPI ID on an
// account they own (a family account's for the pool), carries a upi://pay link. An item whose balance
// has gone (or fallen below the minimum) is resolved. It returns the number of open suggestions.
func Suggest(ctx context.Context, q db.Q, hh int64) (int, error) {
	rep, err := Compute(ctx, q, hh)
	if err != nil {
		return 0, err
	}
	names := map[int64]string{Pool: "the family pool"}
	rows, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1`, hh)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id int64
		var n string
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return 0, err
		}
		names[id] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var keep []string
	for _, b := range rep.Balances {
		if b.AmountPaise < SuggestMin {
			continue
		}
		vpa, err := creditorVPA(ctx, q, hh, b.Creditor)
		if err != nil {
			return 0, err
		}
		key := fmt.Sprintf("settle:%d:%d", b.Debtor, b.Creditor)
		keep = append(keep, key)
		amount := splitwise.Rupees(b.AmountPaise)
		title := fmt.Sprintf("Pay %s %s to settle up", names[b.Creditor], amount)
		if b.Debtor == Pool {
			title = fmt.Sprintf("The family pool owes %s %s", names[b.Creditor], amount)
		}
		payload := map[string]any{
			"debtor_member_id": b.Debtor, "creditor_member_id": b.Creditor, "amount_paise": b.AmountPaise,
			"creditor_name": names[b.Creditor], "vpa": vpa, "upi_link": "",
		}
		if vpa != "" {
			payload["upi_link"] = upi.Link(vpa, names[b.Creditor], b.AmountPaise, "Settle up")
		}
		var to *int64
		if b.Debtor != Pool {
			d := b.Debtor
			to = &d
		}
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: to, Kind: "settle_up",
			DedupeKey: key, Title: title, Payload: payload}); err != nil {
			return 0, err
		}
		// Refresh an existing item: the amount moves; a resolved one reopens, a dismissed one stays.
		if _, err := q.Exec(ctx, `UPDATE inbox_item SET title = $3, payload = $4,
			status = CASE WHEN status = 'resolved' THEN 'open' ELSE status END,
			resolved_at = CASE WHEN status = 'resolved' THEN NULL ELSE resolved_at END
			WHERE household_id = $1 AND dedupe_key = $2`, hh, key, title, payload); err != nil {
			return 0, err
		}
	}
	if keep == nil {
		keep = []string{}
	}
	_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'settle_up' AND status = 'open' AND NOT (dedupe_key = ANY($2))`, hh, keep)
	return len(keep), err
}

// creditorVPA picks the UPI ID to pay a creditor: an account they legally own (a family account for
// the pool), bank before UPI before others, personal and savings before the rest.
func creditorVPA(ctx context.Context, q db.Q, hh, creditor int64) (string, error) {
	rows, err := q.Query(ctx, `SELECT vpa FROM account_registry
		WHERE household_id = $1 AND vpa IS NOT NULL AND vpa <> ''
		  AND CASE WHEN $2 = 0 THEN is_family_account ELSE legal_owner_member_id = $2 AND NOT is_family_account END
		ORDER BY CASE kind WHEN 'bank' THEN 0 WHEN 'upi' THEN 1 ELSE 2 END,
		         CASE WHEN purpose IN ('personal','savings','family') THEN 0 ELSE 1 END, id`, hh, creditor)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return "", err
		}
		if upi.ValidVPA(v) {
			return v, nil
		}
	}
	return "", rows.Err()
}

// MemberVPA is the UPI ID to pay a member: one on an account they own (bank first), "" when none.
func MemberVPA(ctx context.Context, q db.Q, hh, member int64) (string, error) {
	if member == 0 {
		return "", nil
	}
	return creditorVPA(ctx, q, hh, member)
}
