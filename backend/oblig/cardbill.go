package oblig

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// CardBills opens a card_bill obligation for every imported card statement that states what is due
// (statement_import.due_date / total_due_paise, read by the statement parser), for the card's manager.
// A newer statement's bill supersedes an older one still open for the same card: the older is
// cancelled, since the new total includes anything left unpaid. It returns how many were opened.
// Idempotent: the dedupe key is the card and its due date (else the import).
func CardBills(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	type stmt struct {
		importID, regID int64
		periodTo, due   *time.Time
		minimum, total  *int64
		institution     string
		last4           *string
		rawEvent        int64
	}
	// Imported statements, and the statements the bank's SMS and emails state (card_statement, read by
	// cardstmt.Keep) for a card on file with a due date and an amount.
	rows, err := q.Query(ctx, `SELECT i.id, i.registry_id, i.period_to, i.due_date, i.minimum_due_paise, i.total_due_paise,
		  r.institution, r.last4, i.raw_event_id
		FROM statement_import i JOIN account_registry r ON r.id = i.registry_id
		WHERE i.household_id = $1 AND r.kind = 'card' AND i.imported_at >= $2
		  AND (i.due_date IS NOT NULL OR i.total_due_paise > 0)
		UNION ALL
		SELECT -c.id, c.registry_id, c.statement_date, c.due_date, c.minimum_due_paise,
		  c.total_due_paise, r.institution, r.last4, c.raw_event_id
		FROM card_statement c JOIN account_registry r ON r.id = c.registry_id
		WHERE c.household_id = $1 AND r.kind = 'card' AND c.created_at >= $2 AND c.due_date IS NOT NULL
		ORDER BY 3 NULLS FIRST, 1`, hh, now.Add(-lookback))
	if err != nil {
		return 0, err
	}
	var ss []stmt
	var s stmt
	if _, err := pgx.ForEachRow(rows, []any{&s.importID, &s.regID, &s.periodTo, &s.due, &s.minimum, &s.total,
		&s.institution, &s.last4, &s.rawEvent}, func() error {
		ss = append(ss, s)
		return nil
	}); err != nil {
		return 0, err
	}
	opened := 0
	for _, s := range ss {
		if s.total != nil && *s.total == 0 {
			continue // nothing to pay
		}
		mgr, err := managerOf(ctx, q, s.regID)
		if err != nil {
			return opened, err
		}
		card := s.institution + " card"
		if s.last4 != nil {
			card += " ending " + *s.last4
		}
		key := fmt.Sprintf("card_bill:%d:stmt:%d", s.regID, s.importID)
		title := "Pay " + card
		if s.due != nil {
			key = fmt.Sprintf("card_bill:%d:%s", s.regID, s.due.Format("2006-01-02"))
			title += " by " + s.due.Format("2 Jan")
		}
		if s.total != nil {
			title += ": " + splitwise.Rupees(*s.total)
		}
		var from *time.Time
		if s.periodTo != nil {
			d := s.periodTo.AddDate(0, 0, 1)
			from = &d
		}
		reg := s.regID
		raw := s.rawEvent
		id, isNew, err := Open(ctx, q, Obligation{HouseholdID: hh, MemberID: &mgr, Kind: CardBill, Title: title,
			ExpectedPaise: s.total, DueFrom: from, DueBy: s.due, Counterparty: card,
			Matcher:  Matcher{Direction: "credit", RegistryID: &reg, Mode: "sum", MinimumPaise: s.minimum}.Map(),
			OpenedBy: "system", SourceRawEvent: &raw, DedupeKey: key})
		if err != nil {
			return opened, err
		}
		if !isNew {
			// The same bill told again (the SMS, then the emailed statement): keep what the first
			// one lacked, such as the minimum due.
			if s.minimum != nil {
				if _, err := q.Exec(ctx, `UPDATE obligation SET matcher = matcher || jsonb_build_object('minimum_paise', $2::bigint)
					WHERE id = $1 AND status IN ('open','escalated') AND COALESCE(matcher->>'minimum_paise', '') = ''`,
					id, *s.minimum); err != nil {
					return opened, err
				}
			}
			continue
		}
		opened++
		// A statement imported out of order, older than a bill already known for the card, is history.
		tag, err := q.Exec(ctx, `UPDATE obligation SET status = 'cancelled', closed_at = $3,
			escalation = escalation || '{"superseded": "a later statement"}'::jsonb
			WHERE id = $2 AND $4::date IS NOT NULL AND EXISTS (SELECT 1 FROM obligation o WHERE o.household_id = $1
			  AND o.kind = 'card_bill' AND o.id <> $2 AND (o.matcher->>'registry_id')::bigint = $5 AND o.due_by > $4)`,
			hh, id, now, s.due, s.regID)
		if err != nil {
			return opened, err
		}
		if tag.RowsAffected() == 1 {
			continue
		}
		// The older bills for this card still open are folded into this one: its total includes them.
		if _, err := q.Exec(ctx, `UPDATE obligation SET status = 'cancelled', closed_at = $3,
			escalation = escalation || jsonb_build_object('superseded_by', $2::bigint)
			WHERE household_id = $1 AND kind = 'card_bill' AND id <> $2 AND status IN ('open','escalated')
			  AND (matcher->>'registry_id')::bigint = $4 AND (due_by IS NULL OR $5::date IS NULL OR due_by < $5)`,
			hh, id, now, s.regID, s.due); err != nil {
			return opened, err
		}
	}
	return opened, nil
}

type cardResult struct{ checked, closed int }

// matchCardBills adds up the payments into each open card bill's card since the statement (credit
// postings on the card account, a household transfer into it included) and closes the bill once they
// reach the total due. A payment at least the minimum but short of the total warns "paid only the
// minimum". A bill without a stated total closes on its first payment.
func matchCardBills(ctx context.Context, q db.Q, hh int64, now time.Time) (cardResult, error) {
	var res cardResult
	bills, err := loadOpen(ctx, q, hh, CardBill)
	if err != nil {
		return res, err
	}
	// Newest bill first: a payment made after a card's newer statement pays that statement.
	for i, j := 0, len(bills)-1; i < j; i, j = i+1, j-1 {
		bills[i], bills[j] = bills[j], bills[i]
	}
	for _, b := range bills {
		if b.matcher.RegistryID == nil {
			continue
		}
		res.checked++
		from := billFrom(b)
		// A payment on or after this bill's statement that an older bill of the same card took (its
		// statements read out of order, as a backfill does) pays this one: the older total is already
		// part of this one's.
		if _, err := q.Exec(ctx, `UPDATE obligation_match m SET obligation_id = $1
			FROM obligation o, journal_entry e
			WHERE o.id = m.obligation_id AND o.household_id = $2 AND o.kind = 'card_bill' AND o.id <> $1
			  AND (o.matcher->>'registry_id')::bigint = $3 AND o.due_by < $4
			  AND e.id = m.entry_id AND e.entry_date >= $5`, b.id, hh, *b.matcher.RegistryID, b.dueBy, from); err != nil {
			return res, err
		}
		rows, err := q.Query(ctx, `SELECT e.id FROM posting p
			JOIN account_registry r ON r.account_id = p.account_id
			JOIN journal_entry e ON e.id = p.entry_id
			WHERE e.household_id = $1 AND r.id = $2 AND p.amount_paise > 0
			  AND e.entry_date BETWEEN $3 AND $4
			  AND e.reverses_id IS NULL
			  AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
			  AND NOT EXISTS (SELECT 1 FROM obligation_match m WHERE m.entry_id = e.id)
			ORDER BY e.entry_date, e.id`, hh, *b.matcher.RegistryID, from, today(now))
		if err != nil {
			return res, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return res, err
		}
		for _, id := range ids {
			one := 1.0
			if _, err := recordMatch(ctx, q, b.id, id, &one, "auto"); err != nil {
				return res, err
			}
		}
		paid, err := paidOn(ctx, q, b.id, *b.matcher.RegistryID)
		if err != nil {
			return res, err
		}
		if paid > 0 && (b.expected == nil || paid >= *b.expected) {
			if err := closeOblig(ctx, q, b.id, now); err != nil {
				return res, err
			}
			res.closed++
			continue
		}
		if min := b.matcher.MinimumPaise; min != nil && paid > 0 && paid >= *min && b.expected != nil && paid < *b.expected {
			if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: b.member, Kind: KindCardBillDue,
				DedupeKey: fmt.Sprintf("card_bill_min:%d", b.id),
				Title: fmt.Sprintf("Paid only the minimum on %s: %s of %s; interest runs on the rest", b.counterparty,
					splitwise.Rupees(paid), splitwise.Rupees(*b.expected)),
				Payload: map[string]any{"obligation_id": b.id, "stage": "minimum_only", "paid_paise": paid,
					"total_due_paise": *b.expected, "minimum_due_paise": *min,
					"left_paise": *b.expected - paid, "interest_month_paise": (*b.expected - paid) * CardInterestPerMille / 1000,
					"warning": fmt.Sprintf("Pay the remaining %s before the next statement: interest of about %s a month runs on it until then.",
						splitwise.Rupees(*b.expected-paid), splitwise.Rupees((*b.expected-paid)*CardInterestPerMille/1000))}}); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// statementLead is how long before its due date a card statement comes at the latest (HDFC and most
// Indian cards give 18 to 20 days).
const statementLead = 18

// billFrom is the first day a payment counts towards the bill: the day after its statement. A bill
// known only from a due reminder has the reminder's date there (it came after the statement, maybe
// after the payment too), so a bill counts payments from statementLead days before its due date at
// the latest.
func billFrom(b row) time.Time {
	from := b.expect().From
	if b.dueBy != nil {
		if lead := b.dueBy.AddDate(0, 0, -statementLead); lead.Before(from) {
			from = lead
		}
	}
	return from
}

// paidOn is what has been paid into the card against this bill so far.
func paidOn(ctx context.Context, q db.Q, oblID, regID int64) (int64, error) {
	var paid int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0)::bigint FROM obligation_match m
		JOIN posting p ON p.entry_id = m.entry_id
		JOIN account_registry r ON r.account_id = p.account_id AND r.id = $2
		WHERE m.obligation_id = $1 AND p.amount_paise > 0`, oblID, regID).Scan(&paid)
	return paid, err
}
