package ais

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/invtrack"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/tax"
)

var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid answer")
)

// checked: categories compared with the books. The rest (salary, rent, purchases) are listed.
var checked = map[string]bool{Dividend: true, InterestSavings: true, InterestDeposit: true, InterestOther: true, SecuritiesSale: true}

var categoryNames = map[string]string{Dividend: "dividends", InterestSavings: "savings interest", InterestDeposit: "deposit interest",
	InterestOther: "interest", SecuritiesSale: "sales of shares and fund units", SecuritiesBuy: "purchases of shares",
	FundPurchase: "mutual fund purchases", Salary: "salary", Rent: "rent", Other: "other items"}

// CategoryName is how a card names a category.
func CategoryName(c string) string { return categoryNames[c] }

type ImportResult struct {
	ImportID    int64  `json:"import_id"`
	FY          string `json:"fy"`
	Lines       int    `json:"lines"`
	AlreadyDone bool   `json:"already_imported,omitempty"`
	Checks      Totals `json:"checks"`
}

// Import stores an AIS for its member (once per file) and checks it against the books. q: the
// owner role.
func Import(ctx context.Context, q db.Q, hh, member int64, data []byte, raw *int64, st *Statement, now time.Time) (*ImportResult, error) {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	res := &ImportResult{FY: st.FY}
	err := q.QueryRow(ctx, `INSERT INTO ais_import (household_id, member_id, fy, sha256, raw_event_id, lines, warnings)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (household_id, member_id, sha256) DO NOTHING RETURNING id`,
		hh, member, st.FY, sha, raw, len(st.Lines), nonNil(st.Warnings)).Scan(&res.ImportID)
	if errors.Is(err, pgx.ErrNoRows) {
		res.AlreadyDone = true
		if err := q.QueryRow(ctx, `SELECT id FROM ais_import WHERE household_id = $1 AND member_id = $2 AND sha256 = $3`, hh, member, sha).
			Scan(&res.ImportID); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		// A newer AIS for the year replaces the lines of the older one (the AIS is updated through the year).
		if _, err := q.Exec(ctx, `DELETE FROM ais_line WHERE household_id = $1 AND member_id = $2 AND fy = $3`, hh, member, st.FY); err != nil {
			return nil, err
		}
		for _, l := range st.Lines {
			if _, err := q.Exec(ctx, `INSERT INTO ais_line (import_id, household_id, member_id, fy, code, category, description, source_name,
				source_id, amount_paise, tds_paise) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				res.ImportID, hh, member, st.FY, l.Code, l.Category, l.Description, l.Source, l.SourceID, l.AmountPaise, l.TDSPaise); err != nil {
				return nil, err
			}
			res.Lines++
		}
	}
	t, err := Reconcile(ctx, q, hh, member, st.FY, now)
	res.Checks = t
	return res, err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Totals counts a reconciliation.
type Totals struct {
	Matched    int `json:"matched"`
	Mismatched int `json:"mismatched"`
	Decided    int `json:"decided"`
	Cards      int `json:"cards"`
}

type aisAmount struct {
	category, key, name string
	paise, tds          int64
}

// within: a difference this small is rounding, not a mismatch (₹10 or 1%).
func within(a, b int64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	m := a
	if b > m {
		m = b
	}
	return d <= 1000 || d*100 <= m
}

// Reconcile compares the member's AIS lines for a year with the books and opens a card for each
// difference the member hasn't answered. Idempotent.
func Reconcile(ctx context.Context, q db.Q, hh, member int64, fy string, now time.Time) (Totals, error) {
	var t Totals
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return t, err
	}
	rows, err := q.Query(ctx, `SELECT category, code, source_name, amount_paise, tds_paise FROM ais_line
		WHERE household_id = $1 AND member_id = $2 AND fy = $3 ORDER BY id`, hh, member, fy)
	if err != nil {
		return t, err
	}
	// One figure per reporter and category: the AIS lists the same dividend under SFT and TDS codes;
	// the larger figure stands (the department marks the smaller as a duplicate).
	byKey := map[string]*aisAmount{}
	var order []string
	var cat, code, src string
	var amt, tds int64
	if _, err := pgx.ForEachRow(rows, []any{&cat, &code, &src, &amt, &tds}, func() error {
		if !checked[cat] {
			return nil
		}
		k := invtrack.Key(src)
		if cat == SecuritiesSale {
			k, src = "", "" // brokers report sales; the books know disposals: compare the year's total
		}
		id := cat + "|" + k
		a, ok := byKey[id]
		if !ok {
			a = &aisAmount{category: cat, key: k, name: src}
			byKey[id] = a
			order = append(order, id)
			if cat == SecuritiesSale {
				a.paise = 0
			}
		}
		if cat == SecuritiesSale {
			a.paise += amt
		} else if amt > a.paise {
			a.paise = amt
		}
		if tds > a.tds {
			a.tds = tds
		}
		return nil
	}); err != nil {
		return t, err
	}
	var name string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&name); err != nil {
		return t, err
	}
	for _, id := range order {
		a := byKey[id]
		ours, err := oursFor(ctx, q, hh, member, *a, from, to)
		if err != nil {
			return t, err
		}
		status := "match"
		if !within(a.paise, ours) {
			status = "mismatch"
		}
		var checkID int64
		var prev string
		var prevAIS, prevOurs int64
		err = q.QueryRow(ctx, `SELECT id, status, ais_paise, ours_paise FROM ais_check WHERE household_id = $1 AND member_id = $2 AND fy = $3
			AND category = $4 AND source_key = $5`, hh, member, fy, a.category, a.key).Scan(&checkID, &prev, &prevAIS, &prevOurs)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if err := q.QueryRow(ctx, `INSERT INTO ais_check (household_id, member_id, fy, category, source_key, source_name, ais_paise, ours_paise, status)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id`, hh, member, fy, a.category, a.key, a.name, a.paise, ours, status).Scan(&checkID); err != nil {
				return t, err
			}
		case err != nil:
			return t, err
		default:
			// An answered mismatch stays answered while neither figure moves.
			if (prev == "ais_right" || prev == "ours_right") && prevAIS == a.paise && prevOurs == ours {
				status = prev
			}
			if _, err := q.Exec(ctx, `UPDATE ais_check SET ais_paise = $2, ours_paise = $3, status = $4, source_name = $5, checked_at = now(),
				decided_at = CASE WHEN $4 IN ('ais_right','ours_right') THEN decided_at END WHERE id = $1`,
				checkID, a.paise, ours, status, a.name); err != nil {
				return t, err
			}
		}
		key := fmt.Sprintf("ais_mismatch:%d", checkID)
		switch status {
		case "match":
			t.Matched++
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE household_id = $1
				AND dedupe_key LIKE $2 || ':%' AND status = 'open'`, hh, key); err != nil {
				return t, err
			}
		case "mismatch":
			t.Mismatched++
			m := member
			title := mismatchTitle(*a, ours, fy)
			ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "ais_mismatch",
				DedupeKey: fmt.Sprintf("%s:%d:%d", key, a.paise, ours), Title: title,
				Payload: map[string]any{"check_id": checkID, "fy": fy, "category": a.category, "source": a.name,
					"ais_paise": a.paise, "ours_paise": ours, "body": mismatchBody(*a, ours)}})
			if err != nil {
				return t, err
			}
			if ok {
				t.Cards++
				// An older card for the same check (other figures) steps aside.
				if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE household_id = $1
					AND dedupe_key LIKE $2 || ':%' AND dedupe_key <> $3 AND status = 'open'`, hh, key,
					fmt.Sprintf("%s:%d:%d", key, a.paise, ours)); err != nil {
					return t, err
				}
			}
		default:
			t.Decided++
		}
	}
	return t, nil
}

func mismatchTitle(a aisAmount, ours int64, fy string) string {
	what := categoryNames[a.category]
	from := ""
	if a.name != "" {
		from = " from " + a.name
	}
	return fmt.Sprintf("AIS shows %s of %s%s for %s; your books have %s", invtrack.Rupees(a.paise), what, from, fy, invtrack.Rupees(ours))
}

func mismatchBody(a aisAmount, ours int64) string {
	switch {
	case ours == 0:
		return "I found none of it in your accounts. It may have reached an account I don't see, or been reported against your PAN by mistake. If the AIS is right, it goes in your return as the AIS says; if not, give feedback on the AIS on the tax portal."
	case a.paise > ours:
		return "The AIS has more than your books. Some of it may have reached an account I don't see. If the AIS is right, the return uses its figure; if your books are right, give feedback on the AIS on the tax portal."
	}
	return "Your books have more than the AIS. The reporter may not have filed it yet, or I booked something that isn't this. The return should use the right figure either way."
}

var interestRe = regexp.MustCompile(`(?i)\bint(?:erest)?\b|\bint\.?\s?(?:pd|paid|cr|credit)\b|int\.pd|credit interest|\bsb int|\bfd int|\btd int|\brd int`)

// oursFor is what the books show for one AIS figure in the year.
func oursFor(ctx context.Context, q db.Q, hh, member int64, a aisAmount, from, to time.Time) (int64, error) {
	switch a.category {
	case Dividend:
		// Dividends found and booked (gross), from the company the AIS names.
		rows, err := q.Query(ctx, `SELECT company, COALESCE(gross_paise, net_paise, 0) FROM dividend
			WHERE household_id = $1 AND member_id = $2 AND status = 'received' AND pay_date BETWEEN $3 AND $4`, hh, member, from, to)
		if err != nil {
			return 0, err
		}
		var sum int64
		var company string
		var v int64
		_, err = pgx.ForEachRow(rows, []any{&company, &v}, func() error {
			k := invtrack.Key(company)
			if k == a.key || (k != "" && match.TextScore(k, a.key) >= 0.8) {
				sum += v
			}
			return nil
		})
		if err != nil || sum > 0 {
			return sum, err
		}
		// Mutual-fund dividends come through the CAS, booked under the folio's fund house.
		var cas int64
		err = q.QueryRow(ctx, `SELECT COALESCE(SUM(-p.amount_paise), 0)::bigint FROM posting p JOIN journal_entry e ON e.id = p.entry_id
			JOIN account a ON a.id = p.account_id
			WHERE e.household_id = $1 AND a.owner_member_id = $2 AND a.name LIKE 'Income:Dividends:%' AND e.entry_date BETWEEN $3 AND $4
			  AND NOT EXISTS (SELECT 1 FROM dividend d WHERE d.entry_id = e.id OR d.booked_entry_id = e.id OR d.tds_entry_id = e.id)
			  AND e.narration ILIKE '%' || $5 || '%'`, hh, member, from, to, firstWord(a.key)).Scan(&cas)
		return cas, err
	case InterestSavings, InterestDeposit, InterestOther:
		// Interest credited to the member's accounts at that bank.
		rows, err := q.Query(ctx, `SELECT r.institution, p.amount_paise, concat_ws(' ', e.narration, re.body_redacted)
			FROM journal_entry e JOIN posting p ON p.entry_id = e.id
			JOIN account_registry r ON r.account_id = p.account_id AND r.kind IN ('bank','fd','deposit')
			LEFT JOIN raw_event re ON re.id = e.raw_event_id
			WHERE e.household_id = $1 AND r.legal_owner_member_id = $2 AND p.amount_paise > 0 AND e.entry_date BETWEEN $3 AND $4
			  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry v WHERE v.reverses_id = e.id)`, hh, member, from, to)
		if err != nil {
			return 0, err
		}
		var sum, v int64
		var inst, text string
		_, err = pgx.ForEachRow(rows, []any{&inst, &v, &text}, func() error {
			if !interestRe.MatchString(text) || match.TextScore(invtrack.Key(inst), a.key) < 0.5 {
				return nil
			}
			fd := regexp.MustCompile(`(?i)\b(?:fd|td|rd|term deposit|fixed deposit|deposit)\b`).MatchString(text)
			if (a.category == InterestSavings && fd) || (a.category == InterestDeposit && !fd) {
				return nil
			}
			sum += v
			return nil
		})
		return sum, err
	case SecuritiesSale:
		ds, err := tax.LoadDisposals(ctx, q, hh, member, from, to)
		if err != nil {
			return 0, err
		}
		var sum int64
		for _, d := range ds {
			sum += d.ProceedsPaise
		}
		return sum, nil
	}
	return 0, nil
}

func firstWord(k string) string {
	if f := strings.Fields(k); len(f) > 0 {
		return f[0]
	}
	return k
}

// Answer records which side of a mismatch is right: "ais" or "ours". Only the member it belongs to.
func Answer(ctx context.Context, q db.Q, hh, member, id int64, right string) (string, error) {
	status := map[string]string{"ais": "ais_right", "ours": "ours_right"}[right]
	if status == "" {
		return "", fmt.Errorf("%w: say ais or ours", ErrInvalid)
	}
	tag, err := q.Exec(ctx, `UPDATE ais_check SET status = $4, decided_at = now() WHERE id = $1 AND household_id = $2 AND member_id = $3
		AND status IN ('mismatch','ais_right','ours_right')`, id, hh, member, status)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "", ErrNotFound
	}
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE household_id = $1
		AND dedupe_key LIKE $2 AND status = 'open'`, hh, fmt.Sprintf("ais_mismatch:%d:%%", id)); err != nil {
		return "", err
	}
	if right == "ais" {
		return "Noted: the return uses the AIS figure", nil
	}
	return "Noted: give feedback on the AIS on the tax portal", nil
}

// Check is one AIS figure against the books.
type Check struct {
	ID         int64  `json:"id"`
	Category   string `json:"category"`
	What       string `json:"what"`
	Source     string `json:"source,omitempty"`
	AISPaise   int64  `json:"ais_paise"`
	OursPaise  int64  `json:"ours_paise"`
	Status     string `json:"status"` // match, mismatch, ais_right, ours_right
	UsePaise   int64  `json:"use_paise"`
	Unresolved bool   `json:"unresolved"`
}

// Listed is an AIS line not compared with the books (salary, rent, purchases).
type Listed struct {
	Code        string `json:"code"`
	What        string `json:"what"`
	Source      string `json:"source,omitempty"`
	AmountPaise int64  `json:"amount_paise"`
	TDSPaise    int64  `json:"tds_paise,omitempty"`
}

// Summary is the member's AIS for a year as the screen, the agent and the filing pack see it.
type Summary struct {
	FY         string   `json:"fy"`
	Imported   bool     `json:"imported"`
	ImportedAt *string  `json:"imported_at,omitempty"`
	Checks     []Check  `json:"checks"`
	Listed     []Listed `json:"listed"`
	TDSPaise   int64    `json:"ais_tds_paise"`
	Open       int      `json:"open_mismatches"`
	Warnings   []string `json:"warnings,omitempty"`
}

// Load reads the member's AIS checks for a year (q may be the member's role or the owner's).
func Load(ctx context.Context, q db.Q, hh, member int64, fy string) (*Summary, error) {
	s := &Summary{FY: fy, Checks: []Check{}, Listed: []Listed{}}
	var at time.Time
	var warnings []string
	err := q.QueryRow(ctx, `SELECT imported_at, warnings FROM ais_import WHERE household_id = $1 AND member_id = $2 AND fy = $3
		ORDER BY imported_at DESC, id DESC LIMIT 1`, hh, member, fy).Scan(&at, &warnings)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	s.Imported, s.Warnings = true, warnings
	a := at.In(invtrack.IST).Format("2006-01-02")
	s.ImportedAt = &a
	rows, err := q.Query(ctx, `SELECT id, category, source_name, ais_paise, ours_paise, status FROM ais_check
		WHERE household_id = $1 AND member_id = $2 AND fy = $3 ORDER BY category, source_name`, hh, member, fy)
	if err != nil {
		return nil, err
	}
	var c Check
	if _, err := pgx.ForEachRow(rows, []any{&c.ID, &c.Category, &c.Source, &c.AISPaise, &c.OursPaise, &c.Status}, func() error {
		x := c
		x.What = categoryNames[x.Category]
		x.UsePaise = x.OursPaise
		if x.Status == "ais_right" || x.Status == "mismatch" {
			x.UsePaise = x.AISPaise // until answered, the department's figure is the safer one to file
		}
		if x.Status == "match" && x.AISPaise > x.OursPaise {
			x.UsePaise = x.AISPaise
		}
		x.Unresolved = x.Status == "mismatch"
		if x.Unresolved {
			s.Open++
		}
		s.Checks = append(s.Checks, x)
		return nil
	}); err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `SELECT code, category, source_name, amount_paise, tds_paise FROM ais_line
		WHERE household_id = $1 AND member_id = $2 AND fy = $3 ORDER BY id`, hh, member, fy)
	if err != nil {
		return nil, err
	}
	var l Listed
	var cat string
	if _, err := pgx.ForEachRow(rows, []any{&l.Code, &cat, &l.Source, &l.AmountPaise, &l.TDSPaise}, func() error {
		s.TDSPaise += l.TDSPaise
		if !checked[cat] {
			x := l
			x.What = categoryNames[cat]
			s.Listed = append(s.Listed, x)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sort.SliceStable(s.Checks, func(i, j int) bool { return s.Checks[i].Unresolved && !s.Checks[j].Unresolved })
	return s, nil
}
