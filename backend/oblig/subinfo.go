package oblig

import (
	"context"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// SubInfo is a subscription's subscription_info row.
type SubInfo struct {
	TrialEndsOn    *time.Time `json:"trial_ends_on,omitempty"`
	NewPricePaise  *int64     `json:"new_price_paise,omitempty"`
	NewPriceFrom   *time.Time `json:"new_price_from,omitempty"`
	SplitWith      []string   `json:"split_with,omitempty"`
	SplitGroupID   *int64     `json:"split_group_id,omitempty"`
	SplitGroupName *string    `json:"split_group_name,omitempty"`
	Verdict        *string    `json:"verdict,omitempty"`
	VerdictAt      *time.Time `json:"verdict_at,omitempty"`
}

func loadSubInfo(ctx context.Context, q db.Q, id int64) (SubInfo, error) {
	var s SubInfo
	err := q.QueryRow(ctx, `SELECT trial_ends_on, new_price_paise, new_price_from, split_with, split_group_id,
		split_group_name, verdict, verdict_at FROM subscription_info WHERE obligation_id = $1`, id).Scan(&s.TrialEndsOn,
		&s.NewPricePaise, &s.NewPriceFrom, &s.SplitWith, &s.SplitGroupID, &s.SplitGroupName, &s.Verdict, &s.VerdictAt)
	if isNoRows(err) {
		err = nil
	}
	return s, err
}

// afterCharge does what a matched subscription charge means beyond rolling the date:
//   - a shared subscription's charge is split the way the member set (each proposal for the entry
//     gets split_with / split_group, unless one is already set): no "Split with who?" question;
//   - a charge after the member said they'd cancel becomes a card;
//   - a trial that charged has converted (the trial date is cleared);
//   - a rise over the expected price becomes a card, unless the service announced that price.
func afterCharge(ctx context.Context, q db.Q, hh int64, o row, e Entry, got int64, changed bool) error {
	info, err := loadSubInfo(ctx, q, o.id)
	if err != nil {
		return err
	}
	if len(info.SplitWith) > 0 || info.SplitGroupID != nil {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET split_with = COALESCE($2, split_with),
			  split_group_id = COALESCE($3, split_group_id), split_group_name = COALESCE($4, split_group_name)
			WHERE household_id = $1 AND entry_id = $5 AND COALESCE(cardinality(split_with), 0) = 0 AND split_group_id IS NULL`,
			hh, info.SplitWith, info.SplitGroupID, info.SplitGroupName, e.ID); err != nil {
			return err
		}
	}
	member := int64(0)
	if o.member != nil {
		member = *o.member
	}
	name := nameOr(o.counterparty, o.title)
	if info.Verdict != nil && *info.Verdict == "cancel" && info.VerdictAt != nil && member != 0 &&
		!e.Date.Before(today(*info.VerdictAt)) {
		if err := SubCard(ctx, q, hh, member, fmt.Sprintf("after_cancel:%d:%d", o.id, e.ID),
			fmt.Sprintf("%s charged %s after you said you'd cancel", name, splitwise.Rupees(got)),
			fmt.Sprintf("It charged on %s. If you haven't cancelled yet, do it now (and revoke the autopay in your UPI or bank app). "+
				"If you had, ask them for the money back and I'll watch for it.", e.Date.Format("2 Jan")),
			[]string{SubNotCancel, SubRefundDue}, map[string]any{"kind": KindSubAfterCancel, "obligation_id": o.id,
				"entry_ids": []int64{e.ID}, "expect_paise": got, "merchant": name}); err != nil {
			return err
		}
	}
	if info.TrialEndsOn != nil && !e.Date.Before(info.TrialEndsOn.AddDate(0, 0, -3)) {
		if _, err := q.Exec(ctx, `UPDATE subscription_info SET trial_ends_on = NULL, updated_at = now() WHERE obligation_id = $1`, o.id); err != nil {
			return err
		}
	}
	if changed && member != 0 && o.expected != nil && got > *o.expected &&
		(info.NewPricePaise == nil || *info.NewPricePaise != got) {
		return priceCard(ctx, q, hh, member, o, *o.expected, got, e.Date, true)
	}
	return nil
}

// SetSubscription records what the member decided about a subscription: who it is shared with (each
// charge is split that way) and whether they still use it. nil leaves a field as it is; an empty
// split (no names, no group) stops splitting. It returns the row as it was, for undo.
type SubUpdate struct {
	SplitWith      *[]string
	SplitGroupID   *int64
	SplitGroupName *string
	Verdict        *string // using | cancel | "" (clear)
}

func SetSubscription(ctx context.Context, q db.Q, hh, id int64, u SubUpdate) (SubInfo, error) {
	var kind string
	if err := q.QueryRow(ctx, `SELECT kind FROM obligation WHERE household_id = $1 AND id = $2`, hh, id).Scan(&kind); err != nil {
		if isNoRows(err) {
			return SubInfo{}, ErrNotFound
		}
		return SubInfo{}, err
	}
	if kind != Subscription {
		return SubInfo{}, ErrInvalid
	}
	before, err := loadSubInfo(ctx, q, id)
	if err != nil {
		return before, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO subscription_info (obligation_id, household_id) VALUES ($1, $2)
		ON CONFLICT DO NOTHING`, id, hh); err != nil {
		return before, err
	}
	if u.SplitWith != nil || u.SplitGroupID != nil || u.SplitGroupName != nil {
		var names []string
		if u.SplitWith != nil && len(*u.SplitWith) > 0 {
			names = *u.SplitWith
		}
		if _, err := q.Exec(ctx, `UPDATE subscription_info SET split_with = $2, split_group_id = $3, split_group_name = $4,
			updated_at = now() WHERE obligation_id = $1`, id, names, u.SplitGroupID, u.SplitGroupName); err != nil {
			return before, err
		}
	}
	if u.Verdict != nil {
		switch *u.Verdict {
		case "using", "cancel":
			if _, err := q.Exec(ctx, `UPDATE subscription_info SET verdict = $2, verdict_at = now(), asked_at = now(),
				updated_at = now() WHERE obligation_id = $1`, id, *u.Verdict); err != nil {
				return before, err
			}
		case "":
			if _, err := q.Exec(ctx, `UPDATE subscription_info SET verdict = NULL, verdict_at = NULL, updated_at = now()
				WHERE obligation_id = $1`, id); err != nil {
				return before, err
			}
		default:
			return before, ErrInvalid
		}
	}
	return before, nil
}

// RestoreSubscription puts back the split and verdict a SetSubscription changed (its undo).
func RestoreSubscription(ctx context.Context, q db.Q, hh, id int64, before SubInfo) error {
	_, err := q.Exec(ctx, `UPDATE subscription_info SET split_with = $3, split_group_id = $4, split_group_name = $5,
		verdict = $6, verdict_at = $7, updated_at = now() WHERE obligation_id = $1 AND household_id = $2`,
		id, hh, before.SplitWith, before.SplitGroupID, before.SplitGroupName, before.Verdict, before.VerdictAt)
	return err
}
