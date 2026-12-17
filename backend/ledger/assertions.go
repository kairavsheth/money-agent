package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Gap is a balance assertion the ledger does not meet by a new amount: what went missing since the
// account's previous assertion (or before its first one).
type Gap struct {
	AssertionID int64
	AccountID   int64
	Account     string
	AsOf        time.Time
	Expected    int64 // from the statement or alert
	Ledger      int64 // what the ledger says at the end of AsOf
	Prior       int64 // the gap already open at the previous assertion
	Since       *time.Time
}

// Diff is what went missing between the previous assertion and this one.
func (g Gap) Diff() int64 { return g.Expected - g.Ledger - g.Prior }

// timingDays: a gap that closes again within this many days is a dating difference.
const timingDays = 7

// CheckAssertions compares every balance assertion with the ledger. One missing payment leaves every
// later daily balance off by the same amount, so a card opens only where the gap changes: one per
// stretch between two assertions in which money went missing, for the account's legal owner (or
// the admin). Cards for gaps that have closed are resolved. It runs as the system.
func CheckAssertions(ctx context.Context, q db.Q, householdID int64) ([]Gap, error) {
	rows, err := q.Query(ctx, `
		SELECT b.id, b.account_id, a.name, b.as_of, b.balance_paise,
		       COALESCE((SELECT SUM(p.amount_paise) FROM posting p JOIN journal_entry e ON e.id = p.entry_id
		                 WHERE p.account_id = b.account_id AND e.entry_date <= b.as_of), 0),
		       r.legal_owner_member_id
		FROM balance_assertion b
		JOIN account a ON a.id = b.account_id
		LEFT JOIN account_registry r ON r.account_id = a.id
		WHERE b.household_id = $1
		  -- Two statements that disagree about one day's balance (overlapping periods) prove nothing.
		  AND NOT EXISTS (SELECT 1 FROM balance_assertion o WHERE o.account_id = b.account_id AND o.as_of = b.as_of
		      AND o.balance_paise <> b.balance_paise)
		  -- A statement's opening balance dated inside an older statement's period: the older one's
		  -- own lines and balances decide that day (a line valued across the edge counts on both).
		  AND NOT EXISTS (SELECT 1 FROM statement_import si JOIN statement_import o ON o.registry_id = si.registry_id AND o.id <> si.id
		      WHERE si.raw_event_id = b.raw_event_id AND b.as_of = si.period_from - 1
		        AND b.as_of BETWEEN o.period_from AND o.period_to)
		ORDER BY a.name, b.as_of, b.id`, householdID)
	if err != nil {
		return nil, err
	}
	type row struct {
		g     Gap
		owner *int64
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.g.AssertionID, &x.g.AccountID, &x.g.Account, &x.g.AsOf, &x.g.Expected, &x.g.Ledger, &x.owner)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	var gaps []Gap
	var changes []row
	keys := []string{}
	var account int64 = -1
	var prior int64
	var prevDate *time.Time
	for _, x := range all {
		if x.g.AccountID != account {
			account, prior, prevDate = x.g.AccountID, 0, nil
		}
		x.g.Prior, x.g.Since = prior, prevDate
		asOf := x.g.AsOf
		prevDate = &asOf
		if x.g.Diff() == 0 {
			continue
		}
		prior = x.g.Expected - x.g.Ledger
		changes = append(changes, x)
	}
	// A payment the books date a few days off the statement (an alert matched to the neighbouring
	// line of the same amount, a value date across a statement's edge) opens a gap that the next
	// change closes again: no money is missing, so no card.
	timing := map[int]bool{}
	for i := 0; i+1 < len(changes); i++ {
		a, b := changes[i].g, changes[i+1].g
		if a.AccountID == b.AccountID && a.Diff() == -b.Diff() && b.AsOf.Sub(a.AsOf) <= timingDays*24*time.Hour {
			timing[i], timing[i+1] = true, true
			i++
		}
	}
	for i, x := range changes {
		if timing[i] {
			continue
		}
		gaps = append(gaps, x.g)
		key := fmt.Sprintf("gap:%d:%d:%d", x.g.AccountID, x.g.AssertionID, x.g.Diff())
		keys = append(keys, key)
		var title string
		if x.g.Since == nil {
			title = fmt.Sprintf("%s: ₹%s missing before %s (statement says %s, books say %s)", x.g.Account,
				money.Format(x.g.Diff()), x.g.AsOf.Format("2 Jan 2006"), money.Format(x.g.Expected), money.Format(x.g.Ledger))
		} else {
			title = fmt.Sprintf("%s: ₹%s missing between %s and %s (statement says %s on %s, books say %s)", x.g.Account,
				money.Format(x.g.Diff()), x.g.Since.Format("2 Jan"), x.g.AsOf.Format("2 Jan 2006"),
				money.Format(x.g.Expected), x.g.AsOf.Format("2 Jan"), money.Format(x.g.Ledger))
		}
		payload := map[string]any{"assertion_id": x.g.AssertionID, "account": x.g.Account,
			"as_of": x.g.AsOf.Format("2006-01-02"), "expected_paise": x.g.Expected, "ledger_paise": x.g.Ledger,
			"missing_paise": x.g.Diff()}
		if x.g.Since != nil {
			payload["since"] = x.g.Since.Format("2006-01-02")
		}
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: householdID, MemberID: x.owner, Kind: "missing_transaction",
			DedupeKey: key, Title: title, Payload: payload}); err != nil {
			return nil, err
		}
	}
	// Gaps that closed (the payment was found, or a statement corrected the books) step down, and so
	// do cards from the old one-card-per-day check.
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'missing_transaction' AND status = 'open' AND NOT (dedupe_key = ANY($2))`,
		householdID, keys); err != nil {
		return nil, err
	}
	return gaps, nil
}
