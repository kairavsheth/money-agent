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

// Gap is a balance assertion the ledger does not meet.
type Gap struct {
	AssertionID int64
	AccountID   int64
	Account     string
	AsOf        time.Time
	Expected    int64 // from the statement or alert
	Ledger      int64 // what the ledger says at the end of AsOf
}

func (g Gap) Diff() int64 { return g.Expected - g.Ledger }

// CheckAssertions compares every balance assertion with the ledger and opens one
// "missing transaction" item per gap, for the account's legal owner (or the admin).
// It runs as the system: assertions on every account are checked.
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
	for _, x := range all {
		if x.g.Diff() == 0 {
			continue
		}
		gaps = append(gaps, x.g)
		_, err := inbox.Open(ctx, q, inbox.Item{
			HouseholdID: householdID,
			MemberID:    x.owner,
			Kind:        "missing_transaction",
			DedupeKey:   fmt.Sprintf("assert:%d:%d", x.g.AssertionID, x.g.Ledger),
			Title: fmt.Sprintf("%s: statement says %s on %s, ledger says %s (₹%s missing)",
				x.g.Account, money.Format(x.g.Expected), x.g.AsOf.Format("2 Jan 2006"),
				money.Format(x.g.Ledger), money.Format(x.g.Diff())),
			Payload: map[string]any{"assertion_id": x.g.AssertionID, "account": x.g.Account,
				"as_of": x.g.AsOf.Format("2006-01-02"), "expected_paise": x.g.Expected, "ledger_paise": x.g.Ledger},
		})
		if err != nil {
			return nil, err
		}
	}
	return gaps, nil
}
