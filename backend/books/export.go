// Package books exports the ledger to Beancount every night and cross-checks it: bean-check is a
// second, independent implementation, so any disagreement with Postgres points to a bug.
// The export is one-way; nothing is ever read back from the file.
package books

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Export renders everything q can see for the household as a Beancount file. The same data always
// gives the same bytes. Run it as the system for the household book, or as a member (RLS) for that
// member's view. It also returns Postgres's own balance for every account in the file.
func Export(ctx context.Context, q db.Q, householdID int64, title string) ([]byte, map[string]int64, error) {
	type posting struct {
		account string
		paise   int64
	}
	type entry struct {
		id        int64
		date      time.Time
		narration string
		postings  []posting
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, e.narration, a.name, p.amount_paise
		FROM journal_entry e JOIN posting p ON p.entry_id = e.id JOIN account a ON a.id = p.account_id
		WHERE e.household_id = $1 ORDER BY e.entry_date, e.id, p.id`, householdID)
	if err != nil {
		return nil, nil, err
	}
	var entries []*entry
	firstUse := map[string]time.Time{}
	pgBal := map[string]int64{}
	use := func(acc string, d time.Time) {
		if f, ok := firstUse[acc]; !ok || d.Before(f) {
			firstUse[acc] = d
		}
	}
	for rows.Next() {
		var id int64
		var d time.Time
		var narr, acc string
		var amt int64
		if err := rows.Scan(&id, &d, &narr, &acc, &amt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if len(entries) == 0 || entries[len(entries)-1].id != id {
			entries = append(entries, &entry{id: id, date: d, narration: narr})
		}
		e := entries[len(entries)-1]
		e.postings = append(e.postings, posting{acc, amt})
		use(acc, d)
		pgBal[acc] += amt
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	type assertion struct {
		account string
		date    time.Time // Beancount checks the balance at the START of this date
		paise   int64
	}
	var asserts []assertion
	rows, err = q.Query(ctx, `SELECT a.name, b.as_of, b.balance_paise FROM balance_assertion b
		JOIN account a ON a.id = b.account_id WHERE b.household_id = $1 AND NOT EXISTS (SELECT 1 FROM balance_assertion o WHERE o.account_id = b.account_id AND o.as_of = b.as_of
		  AND o.balance_paise <> b.balance_paise)
		  AND NOT EXISTS (SELECT 1 FROM statement_import si JOIN statement_import o ON o.registry_id = si.registry_id AND o.id <> si.id
		      WHERE si.raw_event_id = b.raw_event_id AND b.as_of = si.period_from - 1
		        AND b.as_of BETWEEN o.period_from AND o.period_to)
		ORDER BY a.name, b.as_of, b.balance_paise`, householdID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var x assertion
		var asOf time.Time
		if err := rows.Scan(&x.account, &asOf, &x.paise); err != nil {
			rows.Close()
			return nil, nil, err
		}
		x.date = asOf.AddDate(0, 0, 1)
		use(x.account, asOf)
		if _, ok := pgBal[x.account]; !ok {
			pgBal[x.account] = 0
		}
		asserts = append(asserts, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "; Generated from Postgres by money-agent. One-way export: never edit this file.\n")
	fmt.Fprintf(&b, "option \"title\" %s\n", quote(title))
	fmt.Fprintf(&b, "option \"operating_currency\" \"INR\"\n\n")
	accts := make([]string, 0, len(firstUse))
	for a := range firstUse {
		accts = append(accts, a)
	}
	sort.Slice(accts, func(i, j int) bool {
		if !firstUse[accts[i]].Equal(firstUse[accts[j]]) {
			return firstUse[accts[i]].Before(firstUse[accts[j]])
		}
		return accts[i] < accts[j]
	})
	for _, a := range accts {
		fmt.Fprintf(&b, "%s open %s INR\n", firstUse[a].Format("2006-01-02"), a)
	}
	// Entries and assertions interleaved by date; on one date, assertions (start of day) come first.
	ai := 0
	sort.SliceStable(asserts, func(i, j int) bool { return asserts[i].date.Before(asserts[j].date) })
	flushAsserts := func(until time.Time, inclusive bool) {
		for ai < len(asserts) && (asserts[ai].date.Before(until) || (inclusive && asserts[ai].date.Equal(until))) {
			x := asserts[ai]
			fmt.Fprintf(&b, "\n%s balance %s %s INR\n", x.date.Format("2006-01-02"), x.account, money.Format(x.paise))
			ai++
		}
	}
	for _, e := range entries {
		flushAsserts(e.date, true)
		fmt.Fprintf(&b, "\n%s * %s\n  pg_entry: \"%d\"\n", e.date.Format("2006-01-02"), quote(e.narration), e.id)
		for _, p := range e.postings {
			fmt.Fprintf(&b, "  %s  %s INR\n", p.account, money.Format(p.paise))
		}
	}
	flushAsserts(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), true)
	return b.Bytes(), pgBal, nil
}

func quote(s string) string {
	s = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", " ", "\r", " ").Replace(s)
	return "\"" + s + "\""
}
