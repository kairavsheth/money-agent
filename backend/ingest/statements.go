package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Row is one statement line in ledger terms: Paise is the change to the account
// (money out is negative, for bank and card alike).
type Row struct {
	Line        int
	Date        time.Time
	Description string
	Ref         string
	Paise       int64
	Balance     *int64 // statement's running balance as printed (positive = in credit / amount owed on a card)
}

type colIdx struct{ date, desc, ref, debit, credit, amount, dir, balance int }

func find(header []string, names []string) int {
	for i, h := range header {
		h = strings.ToLower(strings.TrimSpace(h))
		for _, n := range names {
			if h == strings.ToLower(n) {
				return i
			}
		}
	}
	return -1
}

// ParseCSV reads a statement into rows in date order. Lines before the header and after the last dated
// line are skipped. Inside the table, a line with an amount but an unreadable date or amount is an error.
func ParseCSV(p *Profile, data []byte) ([]Row, error) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	r.TrimLeadingSpace = true
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("csv: %w", err)
	}
	h := -1
	for i, rec := range recs {
		joined := strings.ToLower(strings.Join(rec, "|"))
		all := true
		for _, w := range p.HeaderContains {
			all = all && strings.Contains(joined, strings.ToLower(w))
		}
		if all && find(rec, p.Columns.Date) >= 0 {
			h = i
			break
		}
	}
	if h < 0 {
		return nil, fmt.Errorf("no header row found for profile %s", p.Name)
	}
	hdr := recs[h]
	c := colIdx{find(hdr, p.Columns.Date), find(hdr, p.Columns.Description), find(hdr, p.Columns.Ref),
		find(hdr, p.Columns.Debit), find(hdr, p.Columns.Credit), find(hdr, p.Columns.Amount),
		find(hdr, p.Columns.Direction), find(hdr, p.Columns.Balance)}
	if c.amount < 0 && (c.debit < 0 || c.credit < 0) {
		return nil, fmt.Errorf("profile %s: header needs debit and credit columns, or an amount column", p.Name)
	}
	get := func(rec []string, i int) string {
		if i < 0 || i >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[i])
	}
	// Lines after the last one with a valid date are the footer (totals, disclaimers).
	last := h
	for i := h + 1; i < len(recs); i++ {
		if _, err := p.parseDate(get(recs[i], c.date)); err == nil {
			last = i
		}
	}
	var rows []Row
	for i := h + 1; i <= last; i++ {
		rec := recs[i]
		line := i + 1
		ds := get(rec, c.date)
		d, derr := p.parseDate(ds)
		var amt int64
		var amtErr error
		hasAmount := false
		if c.amount >= 0 {
			s := get(rec, c.amount)
			if s != "" {
				hasAmount = true
				amt, amtErr = money.ParsePaise(s)
				if amtErr == nil && c.dir >= 0 {
					dir := strings.ToLower(get(rec, c.dir))
					if amt < 0 {
						amtErr = fmt.Errorf("negative amount with a direction column")
					} else if slices.Contains(p.DirectionValues.Debit, dir) {
						amt = -amt
					} else if !slices.Contains(p.DirectionValues.Credit, dir) {
						amtErr = fmt.Errorf("unknown direction %q", dir)
					}
				}
			}
		} else {
			dr, cr := get(rec, c.debit), get(rec, c.credit)
			if dr != "" || cr != "" {
				hasAmount = true
				var dv, cv int64
				if dr != "" {
					dv, amtErr = money.ParsePaise(dr)
				}
				if amtErr == nil && cr != "" {
					cv, amtErr = money.ParsePaise(cr)
				}
				amt = cv - dv
			}
		}
		if derr != nil {
			if hasAmount && ds != "" {
				return nil, fmt.Errorf("line %d: %w", line, derr)
			}
			continue // blank or separator line
		}
		if amtErr != nil {
			return nil, fmt.Errorf("line %d: %w", line, amtErr)
		}
		if !hasAmount || amt == 0 {
			continue
		}
		row := Row{Line: line, Date: d, Description: get(rec, c.desc), Ref: get(rec, c.ref), Paise: amt}
		if bs := get(rec, c.balance); bs != "" {
			b, err := money.ParsePaise(bs)
			if err != nil {
				return nil, fmt.Errorf("line %d balance: %w", line, err)
			}
			row.Balance = &b
		}
		rows = append(rows, row)
	}
	// Some banks list newest first. Running balances stay attached to their rows.
	if len(rows) > 1 && rows[0].Date.After(rows[len(rows)-1].Date) {
		slices.Reverse(rows)
	}
	return rows, nil
}

type ImportRequest struct {
	HouseholdID int64
	MemberID    int64
	RegistryID  int64
	Profile     string
	FileName    string
	Data        []byte
	// ClosingBalance is the statement's closing balance as printed, for statements without a
	// running balance column (most card statements). Optional.
	ClosingBalance *int64
}

type ImportResult struct {
	ImportID     int64      `json:"import_id"`
	Account      string     `json:"account"`
	RowsTotal    int        `json:"rows_total"`
	RowsNew      int        `json:"rows_new"`
	PeriodFrom   *time.Time `json:"period_from,omitempty"`
	PeriodTo     *time.Time `json:"period_to,omitempty"`
	Assertions   int        `json:"assertions"`
	OpeningPaise *int64     `json:"opening_paise,omitempty"`
	AlreadyDone  bool       `json:"already_imported"`
}

var (
	ErrNotVisible = errors.New("account not found")
	// ErrBadStatement wraps problems with the uploaded file or profile, so callers can answer 400.
	ErrBadStatement = errors.New("bad statement")
)

// ImportStatement posts each new statement line against Expenses:Uncategorized or Income:Uncategorized
// (categorising is P2) and records the statement's balances as assertions. q must be a member
// transaction so row-level security decides which accounts may be imported into.
//
// Idempotent: each line becomes a raw_event keyed on account, date, amount, reference, running balance
// and its occurrence among identical lines, so overlapping statements never double-post.
func ImportStatement(ctx context.Context, q db.Q, req ImportRequest) (ImportResult, error) {
	var res ImportResult
	p, err := LoadProfile(req.Profile)
	if err != nil {
		return res, fmt.Errorf("%w: %v", ErrBadStatement, err)
	}
	var accID int64
	var kind string
	err = q.QueryRow(ctx, `SELECT r.account_id, r.kind, a.name FROM account_registry r JOIN account a ON a.id = r.account_id
		WHERE r.id = $1 AND r.household_id = $2`, req.RegistryID, req.HouseholdID).Scan(&accID, &kind, &res.Account)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNotVisible
	}
	if err != nil {
		return res, err
	}
	// A card or loan statement prints what is owed as a positive balance; the ledger holds it negative.
	balSign := int64(1)
	if kind == "card" || kind == "loan" {
		balSign = -1
	}
	sum := sha256.Sum256(req.Data)
	fileSHA := hex.EncodeToString(sum[:])
	var prev int64
	err = q.QueryRow(ctx, `SELECT i.id FROM statement_import i JOIN raw_event e ON e.id = i.raw_event_id
		WHERE e.household_id = $1 AND e.source = 'csv' AND e.source_ref = $2 AND i.registry_id = $3`,
		req.HouseholdID, "file:"+fileSHA, req.RegistryID).Scan(&prev)
	if err == nil {
		res.ImportID, res.AlreadyDone = prev, true
		return res, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return res, err
	}

	rows, err := ParseCSV(p, req.Data)
	if err != nil {
		return res, fmt.Errorf("%w: %v", ErrBadStatement, err)
	}
	res.RowsTotal = len(rows)
	now := time.Now()
	fileEvent, err := insertEvent(ctx, q, req, "file:"+fileSHA, fileSHA,
		fmt.Sprintf("statement file %s (%s, %d lines)", Redact(req.FileName), p.Name, len(rows)), now)
	if err != nil {
		return res, err
	}
	if fileEvent == 0 {
		// Same bytes already uploaded for another account in the registry.
		return res, fmt.Errorf("%w: this file was already imported for another account", ErrBadStatement)
	}

	expAcc, err := ledger.SystemAccount(ctx, q, req.HouseholdID, ledger.KeyUncategorizedExpense)
	if err != nil {
		return res, err
	}
	incAcc, err := ledger.SystemAccount(ctx, q, req.HouseholdID, ledger.KeyUncategorizedIncome)
	if err != nil {
		return res, err
	}

	// Opening balance: only for an account with no history yet, from the first running balance.
	var hasHistory bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posting WHERE account_id = $1)`, accID).Scan(&hasHistory); err != nil {
		return res, err
	}
	if !hasHistory && len(rows) > 0 && rows[0].Balance != nil {
		opening := balSign*(*rows[0].Balance) - rows[0].Paise
		day := rows[0].Date.AddDate(0, 0, -1)
		res.OpeningPaise = &opening
		if opening != 0 {
			eq, err := ledger.SystemAccount(ctx, q, req.HouseholdID, ledger.KeyOpeningBalances)
			if err != nil {
				return res, err
			}
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: day,
				Narration: "Opening balance from statement", RawEventID: &fileEvent, CreatedBy: "system",
				Postings: []ledger.Posting{{AccountID: accID, Paise: opening}, {AccountID: eq, Paise: -opening}}}); err != nil {
				return res, err
			}
		}
		if err := assertBalance(ctx, q, req.HouseholdID, accID, day, opening, fileEvent); err != nil {
			return res, err
		}
		res.Assertions++
	} else if !hasHistory && len(rows) > 0 && req.ClosingBalance != nil {
		// No running balance (a card statement): opening = closing - everything on the statement.
		opening := balSign * (*req.ClosingBalance)
		for _, r := range rows {
			opening -= r.Paise
		}
		res.OpeningPaise = &opening
		if opening != 0 {
			eq, err := ledger.SystemAccount(ctx, q, req.HouseholdID, ledger.KeyOpeningBalances)
			if err != nil {
				return res, err
			}
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: rows[0].Date.AddDate(0, 0, -1),
				Narration: "Opening balance from statement", RawEventID: &fileEvent, CreatedBy: "system",
				Postings: []ledger.Posting{{AccountID: accID, Paise: opening}, {AccountID: eq, Paise: -opening}}}); err != nil {
				return res, err
			}
		}
	}

	seen := map[string]int{}
	for i, r := range rows {
		bal := ""
		if r.Balance != nil {
			bal = money.Format(*r.Balance)
		}
		base := fmt.Sprintf("stmt:%d:%s:%d:%s:%s", req.RegistryID, r.Date.Format("2006-01-02"), r.Paise, r.Ref, bal)
		n := seen[base]
		seen[base]++
		key := fmt.Sprintf("%s:%d", base, n)
		evID, err := insertEvent(ctx, q, req, key, "", Redact(r.Description), now)
		if err != nil {
			return res, err
		}
		if res.PeriodFrom == nil {
			res.PeriodFrom = &rows[0].Date
		}
		res.PeriodTo = &rows[i].Date
		if evID == 0 {
			continue // already posted from an earlier statement
		}
		counter := expAcc
		if r.Paise > 0 {
			counter = incAcc
		}
		narr := Redact(r.Description)
		if narr == "" {
			narr = "Statement line"
		}
		if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: r.Date, Narration: narr,
			RawEventID: &evID, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: accID, Paise: r.Paise}, {AccountID: counter, Paise: -r.Paise}}}); err != nil {
			return res, fmt.Errorf("line %d: %w", r.Line, err)
		}
		res.RowsNew++
	}
	// End-of-day balances: the last running balance printed for each date.
	for i, r := range rows {
		if r.Balance == nil || (i+1 < len(rows) && rows[i+1].Date.Equal(r.Date)) {
			continue
		}
		if err := assertBalance(ctx, q, req.HouseholdID, accID, r.Date, balSign*(*r.Balance), fileEvent); err != nil {
			return res, err
		}
		res.Assertions++
	}
	if req.ClosingBalance != nil && len(rows) > 0 {
		if err := assertBalance(ctx, q, req.HouseholdID, accID, rows[len(rows)-1].Date, balSign*(*req.ClosingBalance), fileEvent); err != nil {
			return res, err
		}
		res.Assertions++
	}
	id, err := db.NextID(ctx, q, "statement_import")
	if err != nil {
		return res, err
	}
	_, err = q.Exec(ctx, `INSERT INTO statement_import (id, household_id, registry_id, raw_event_id, profile, period_from, period_to,
		rows_total, rows_new, imported_by_member_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		id, req.HouseholdID, req.RegistryID, fileEvent, p.Name, res.PeriodFrom, res.PeriodTo, res.RowsTotal, res.RowsNew, req.MemberID)
	res.ImportID = id
	return res, err
}

// insertEvent stores a raw event once; it returns 0 when the event already exists.
func insertEvent(ctx context.Context, q db.Q, req ImportRequest, sourceRef, contentSHA, redacted string, at time.Time) (int64, error) {
	if contentSHA == "" {
		s := sha256.Sum256([]byte(sourceRef + "\x00" + redacted))
		contentSHA = hex.EncodeToString(s[:])
	}
	id, err := db.NextID(ctx, q, "raw_event")
	if err != nil {
		return 0, err
	}
	tag, err := q.Exec(ctx, `INSERT INTO raw_event (id, household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, $3, 'csv', $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING`,
		id, req.HouseholdID, req.MemberID, sourceRef, at, "statement:"+req.Profile, redacted, contentSHA)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, nil
	}
	return id, nil
}

func assertBalance(ctx context.Context, q db.Q, hh, accID int64, asOf time.Time, paise, rawEvent int64) error {
	_, err := q.Exec(ctx, `INSERT INTO balance_assertion (household_id, account_id, as_of, balance_paise, source, raw_event_id)
		VALUES ($1, $2, $3, $4, 'statement', $5) ON CONFLICT DO NOTHING`, hh, accID, asOf, paise, rawEvent)
	return err
}
