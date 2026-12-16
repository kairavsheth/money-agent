package oblig

import (
	"context"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/drafts"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

const (
	// missedAfterDays: a subscription charge not seen this many days after its date is missed.
	missedAfterDays = 5
	// reimbursementGrace: a reimbursement with no due date is chased from a week after it was opened.
	reimbursementGrace = 7
	// card bill nudges, in days before the due date.
	cardFirstNudge, cardLastNudge = 5, 1
)

// EscalateResult counts one escalation pass.
type EscalateResult struct {
	Escalated int `json:"escalated"` // obligations moved to escalated
	Items     int `json:"items"`     // inbox items opened
	Missed    int `json:"missed"`    // subscription charges missed
}

// Escalate runs every obligation's escalation plan (spec, Context model). Each inbox item has a
// dedupe key naming the obligation and the stage, so re-runs open nothing twice:
//   - refund past due_by: escalated, refund_overdue with a drafted follow-up email and dispute steps
//   - reimbursement past due_by (else a week after it was opened): escalated, then a
//     reimbursement_followup with a draft every ISO week while it stays open
//   - card bill: card_bill_due 5 days and 1 day before the due date (until paid), and escalated with an
//     "overdue" item once the date passes unpaid
//   - subscription: a charge not seen 5 days after its date opens a subscription_alert ("missed") and
//     the obligation rolls to the next period
func Escalate(ctx context.Context, q db.Q, hh int64, now time.Time) (EscalateResult, error) {
	var res EscalateResult
	t := today(now)
	obls, err := loadOpen(ctx, q, hh, Refund, Reimbursement, CardBill, Subscription)
	if err != nil {
		return res, err
	}
	item := func(it inbox.Item) error {
		it.HouseholdID = hh
		isNew, err := inbox.Open(ctx, q, it)
		if isNew {
			res.Items++
		}
		return err
	}
	up := func(id int64) error {
		did, err := escalate(ctx, q, id)
		if did {
			res.Escalated++
		}
		return err
	}
	for _, o := range obls {
		switch o.kind {
		case Refund:
			if o.dueBy == nil || !t.After(*o.dueBy) {
				continue
			}
			if err := up(o.id); err != nil {
				return res, err
			}
			f, err := o.facts(ctx, q)
			if err != nil {
				return res, err
			}
			addr, err := drafts.ForName(ctx, q, hh, o.member, drafts.Words(o.counterparty))
			if err != nil {
				return res, err
			}
			if err := item(inbox.Item{MemberID: o.member, Kind: KindRefundOverdue,
				DedupeKey: fmt.Sprintf("refund_overdue:%d", o.id),
				Title:     fmt.Sprintf("Refund overdue: %s from %s", amountText(o.expected), nameOr(o.counterparty, "the merchant")),
				Payload: map[string]any{"obligation_id": o.id, "counterparty": o.counterparty, "expected_paise": o.expected,
					"due_by": o.dueBy.Format("2006-01-02"), "reference": o.matcher.Reference, "follow_up": Draft(f),
					"to": addr.To, "send_from": addr.From}}); err != nil {
				return res, err
			}

		case Reimbursement:
			due := o.expect().From.AddDate(0, 0, reimbursementGrace)
			if o.dueBy != nil {
				due = *o.dueBy
			}
			if !t.After(due) {
				continue
			}
			if err := up(o.id); err != nil {
				return res, err
			}
			f, err := o.facts(ctx, q)
			if err != nil {
				return res, err
			}
			addr, err := drafts.ForName(ctx, q, hh, o.member, drafts.Words(o.counterparty))
			if err != nil {
				return res, err
			}
			y, w := t.ISOWeek()
			if err := item(inbox.Item{MemberID: o.member, Kind: KindReimbursement,
				DedupeKey: fmt.Sprintf("reimbursement_followup:%d:%d-W%02d", o.id, y, w),
				Title:     fmt.Sprintf("Follow up: reimbursement of %s from %s", amountText(o.expected), nameOr(o.counterparty, "them")),
				Payload: map[string]any{"obligation_id": o.id, "counterparty": o.counterparty, "expected_paise": o.expected,
					"due_by": due.Format("2006-01-02"), "follow_up": Draft(f), "to": addr.To, "send_from": addr.From}}); err != nil {
				return res, err
			}

		case CardBill:
			if o.dueBy == nil {
				continue
			}
			days := int(o.dueBy.Sub(t).Hours() / 24)
			stage := ""
			switch {
			case days < 0:
				stage = "overdue"
			case days <= cardLastNudge:
				stage = fmt.Sprintf("%dd", cardLastNudge)
			case days <= cardFirstNudge:
				stage = fmt.Sprintf("%dd", cardFirstNudge)
			default:
				continue
			}
			var paid int64
			if o.matcher.RegistryID != nil {
				if paid, err = paidOn(ctx, q, o.id, *o.matcher.RegistryID); err != nil {
					return res, err
				}
			}
			title := fmt.Sprintf("%s due %s: %s", o.counterparty, o.dueBy.Format("2 Jan"), amountText(o.expected))
			if stage == "overdue" {
				if err := up(o.id); err != nil {
					return res, err
				}
				title = fmt.Sprintf("Overdue: %s was due %s (%s)", o.counterparty, o.dueBy.Format("2 Jan"), amountText(o.expected))
			}
			if paid > 0 {
				title += fmt.Sprintf(", %s paid so far", splitwise.Rupees(paid))
			}
			payload := map[string]any{"obligation_id": o.id, "stage": stage, "due_by": o.dueBy.Format("2006-01-02"),
				"total_due_paise": o.expected, "minimum_due_paise": o.matcher.MinimumPaise, "paid_paise": paid,
				"registry_id": o.matcher.RegistryID}
			if w, interest := MinimumWarning(o.expected, o.matcher.MinimumPaise, paid); w != "" {
				payload["warning"], payload["interest_month_paise"] = w, interest
			}
			if err := item(inbox.Item{MemberID: o.member, Kind: KindCardBillDue,
				DedupeKey: fmt.Sprintf("card_bill_due:%d:%s", o.id, stage), Title: title, Payload: payload}); err != nil {
				return res, err
			}
			if err := note(ctx, q, o.id, "nudged_"+stage, t.Format("2006-01-02")); err != nil {
				return res, err
			}

		case Subscription:
			if o.dueBy == nil {
				continue
			}
			due := *o.dueBy
			if t.After(due.AddDate(0, 0, missedAfterDays)) {
				// The member said they'd cancel it (or the trial they meant to drop) and no charge
				// came: it is cancelled, not missed.
				info, err := loadSubInfo(ctx, q, o.id)
				if err != nil {
					return res, err
				}
				if info.Verdict != nil && *info.Verdict == "cancel" {
					if err := Cancel(ctx, q, hh, o.id); err != nil {
						return res, err
					}
					continue
				}
			}
			// Periods that came due before the subscription was known (a backfill finds a mandate SMS
			// from April in December) roll on quietly: the history read then is all there is, and a
			// charge the matcher couldn't place is not a missed one (prod 2026-12-16: 49 "No Youtube
			// charge seen" cards while ₹299 went out every month). Only the newest missed period is
			// asked about; an older question it replaces comes down.
			known := today(o.created)
			for i := 0; i < 24 && t.After(due.AddDate(0, 0, missedAfterDays)); i++ {
				if due.Before(known) {
					due = nextPeriod(due, o.matcher.Recurrence)
					continue
				}
				if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
					WHERE household_id = $1 AND kind = $2 AND status = 'open' AND payload->>'alert' = 'missed'
					  AND (payload->>'obligation_id')::bigint = $3`, hh, KindSubscriptionAlert, o.id); err != nil {
					return res, err
				}
				if err := item(inbox.Item{MemberID: o.member, Kind: KindSubscriptionAlert,
					DedupeKey: fmt.Sprintf("sub_missed:%d:%s", o.id, due.Format("2006-01-02")),
					Title:     fmt.Sprintf("No %s charge seen for %s (expected %s)", nameOr(o.counterparty, o.title), amountText(o.expected), due.Format("2 Jan")),
					Payload: map[string]any{"obligation_id": o.id, "alert": "missed", "expected_on": due.Format("2006-01-02"),
						"expected_paise": o.expected}}); err != nil {
					return res, err
				}
				res.Missed++
				due = nextPeriod(due, o.matcher.Recurrence)
			}
			if !due.Equal(*o.dueBy) {
				if _, err := q.Exec(ctx, `UPDATE obligation SET due_by = $2 WHERE id = $1`, o.id, due); err != nil {
					return res, err
				}
			}
		}
	}
	return res, nil
}

// facts are what a drafted follow-up names: when the money left (the message that opened it, else
// when the obligation was opened).
func (o row) facts(ctx context.Context, q db.Q) (Facts, error) {
	f := Facts{Kind: o.kind, Counterparty: o.counterparty, AmountPaise: o.expected, DueBy: o.dueBy,
		Reference: o.matcher.Reference, Title: o.title, PaidOn: o.created.In(IST)}
	if o.sourceRaw != nil {
		var at time.Time
		err := q.QueryRow(ctx, `SELECT received_at FROM raw_event WHERE id = $1`, *o.sourceRaw).Scan(&at)
		if err != nil && !isNoRows(err) {
			return f, err
		}
		if err == nil {
			f.PaidOn = at.In(IST)
		}
	}
	return f, nil
}

// CardInterestPerMille is the monthly finance charge an Indian card typically levies on a balance
// carried over (3.5% a month, about 42% a year). Only for the warning's rough figure, never the books.
const CardInterestPerMille = 35

// MinimumWarning is the warning shown before a card bill is paid: when the minimum due is less than
// what is left, paying only the minimum leaves the rest to interest (about 3.5% a month) and new spends
// lose their interest-free days. It returns the text and the month's interest estimate in paise; ""
// when there is nothing to warn about.
func MinimumWarning(total, minimum *int64, paid int64) (string, int64) {
	if total == nil || minimum == nil || *minimum >= *total || paid >= *total {
		return "", 0
	}
	left := *total - paid
	interest := left * CardInterestPerMille / 1000
	minLeft := *minimum - paid
	pay := "Pay the full " + splitwise.Rupees(left)
	if minLeft > 0 {
		pay += ", not just the minimum " + splitwise.Rupees(minLeft)
	}
	return fmt.Sprintf("%s. Paying only the minimum costs about %s a month in interest (cards charge about 3.5%% a month) "+
		"and new spends lose their interest-free days until it is cleared.", pay, splitwise.Rupees(interest)), interest
}

func amountText(p *int64) string {
	if p == nil {
		return "an unknown amount"
	}
	return splitwise.Rupees(*p)
}
