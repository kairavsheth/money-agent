package invest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// FundsView is a broker funds account line by line (Kairav 2026-12-17: "where can I inspect all
// this math?"): every line with the running balance after it, and each balance the broker
// reported next to what the books held on that date. It runs as the member, so RLS decides
// whether the account is theirs to see.
type FundsView struct {
	RegistryID   int64         `json:"registry_id"`
	Title        string        `json:"title"`
	BalancePaise int64         `json:"balance_paise"`
	Reports      []FundsReport `json:"reports"`
	// Lines run newest first; BalancePaise on each is the account's balance after that line.
	Lines []FundsLine `json:"lines"`
}

// FundsReport is one balance the broker reported (a funds statement) against the books that day.
type FundsReport struct {
	Date        string `json:"date"`
	BrokerPaise int64  `json:"broker_paise"`
	BooksPaise  int64  `json:"books_paise"`
	// GapPaise is broker minus books: positive when the broker holds more than the books say.
	GapPaise int64 `json:"gap_paise"`
}

type FundsLine struct {
	EntryID      int64  `json:"entry_id"`
	Date         string `json:"date"`
	Text         string `json:"text"`
	AmountPaise  int64  `json:"amount_paise"`
	BalancePaise int64  `json:"balance_paise"`
}

var ErrNoFunds = errors.New("no such funds account")

// ViewFunds builds the view of one funds account (its account_registry id).
func ViewFunds(ctx context.Context, q db.Q, reg int64) (*FundsView, error) {
	var acc int64
	var inst, code string
	err := q.QueryRow(ctx, `SELECT r.account_id, r.institution, COALESCE(f.client_code, '')
		FROM account_registry r JOIN broker_funds f ON f.registry_id = r.id WHERE r.id = $1`, reg).Scan(&acc, &inst, &code)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoFunds
	}
	if err != nil {
		return nil, err
	}
	v := &FundsView{RegistryID: reg, Title: inst + " funds", Reports: []FundsReport{}, Lines: []FundsLine{}}
	if code != "" {
		v.Title = fmt.Sprintf("%s (%s) funds", inst, code)
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, e.narration, sum(p.amount_paise)::bigint
		FROM posting p JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.account_id = $1 GROUP BY e.id, e.entry_date, e.narration ORDER BY e.entry_date, e.id`, acc)
	if err != nil {
		return nil, err
	}
	type line struct {
		id   int64
		day  time.Time
		text string
		amt  int64
	}
	var ls []line
	var l line
	if _, err := pgx.ForEachRow(rows, []any{&l.id, &l.day, &l.text, &l.amt}, func() error {
		if l.amt != 0 {
			ls = append(ls, l)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var bal int64
	for _, l := range ls {
		bal += l.amt
		v.Lines = append(v.Lines, FundsLine{EntryID: l.id, Date: l.day.Format("2006-01-02"), Text: l.text, AmountPaise: l.amt, BalancePaise: bal})
	}
	v.BalancePaise = bal
	for i, j := 0, len(v.Lines)-1; i < j; i, j = i+1, j-1 {
		v.Lines[i], v.Lines[j] = v.Lines[j], v.Lines[i]
	}
	// Each reported date once (a week's report can come twice), newest first.
	srows, err := q.Query(ctx, `SELECT DISTINCT ON (as_of) as_of, closing_paise FROM funds_statement
		WHERE funds_registry_id = $1 ORDER BY as_of DESC, id DESC`, reg)
	if err != nil {
		return nil, err
	}
	var day time.Time
	var closing int64
	var reps []FundsReport
	if _, err := pgx.ForEachRow(srows, []any{&day, &closing}, func() error {
		reps = append(reps, FundsReport{Date: day.Format("2006-01-02"), BrokerPaise: closing})
		return nil
	}); err != nil {
		return nil, err
	}
	for i := range reps {
		// Lines run newest first: the books that day are the balance after the newest line on or before it.
		for _, ln := range v.Lines {
			if ln.Date <= reps[i].Date {
				reps[i].BooksPaise = ln.BalancePaise
				break
			}
		}
		reps[i].GapPaise = reps[i].BrokerPaise - reps[i].BooksPaise
	}
	if reps != nil {
		v.Reports = reps
	}
	return v, nil
}
