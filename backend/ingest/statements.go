package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/cardpay"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/debitcard"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Row is one statement line in ledger terms: Paise is the change to the account (money out is
// negative, for bank and card alike).
type Row struct {
	Line        int
	Date        time.Time
	Description string
	Ref         string
	Paise       int64
	Balance     *int64 // statement's running balance as printed (positive = in credit / amount owed on a card)
	Holder      string // a card statement's holder column: the add-on cardholder's name, else empty
}

// ParseStatement reads a statement export (any text layout, .xlsx, .xls or an HTML table; see package
// statement) into rows in date order. A PDF needs ReadStatement.
func ParseStatement(data []byte) (*statement.Statement, []Row, error) {
	if statement.IsPDF(data) {
		return nil, nil, errors.New("a PDF statement must be read with ReadStatement first")
	}
	st, err := statement.ParseFile(data)
	if err != nil {
		return nil, nil, err
	}
	return st, statementRows(st), nil
}

// ReadStatement reads any statement file, including a password-protected PDF (see statement.Read).
// It runs external tools and may call docling, so call it before opening the import's transaction
// and pass the result as ImportRequest.Statement. Failures wrap ErrBadStatement.
func ReadStatement(ctx context.Context, data []byte, opt statement.ReadOptions) (*statement.Statement, error) {
	st, err := statement.Read(ctx, data, opt)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadStatement, err)
	}
	return st, nil
}

func statementRows(st *statement.Statement) []Row {
	rows := make([]Row, 0, len(st.Transactions))
	for i, t := range st.Transactions {
		if t.Paise == 0 {
			continue
		}
		rows = append(rows, Row{Line: i + 1, Date: t.Date, Description: t.Particulars, Ref: t.Reference,
			Paise: t.Paise, Balance: t.Balance, Holder: t.CardHolder})
	}
	return rows
}

// lineKey identifies a statement line across overlapping exports of the same account: a usable
// reference plus the signed amount (a charge or reversal often repeats its parent's reference),
// else date, whitespace-free narration and amount plus the line's occurrence among identical ones.
func lineKey(r Row, seen map[string]int) string {
	if ref := usableRef(r.Ref); ref != "" {
		return fmt.Sprintf("R|%s|%d", ref, r.Paise)
	}
	t := fmt.Sprintf("H|%s|%s|%d", r.Date.Format("2006-01-02"), squash(r.Description), r.Paise)
	n := seen[t]
	seen[t]++
	return fmt.Sprintf("%s|%d", t, n)
}

// usableRef keeps a reference only if it is substantial and not a placeholder like "000000000000000".
func usableRef(raw string) string {
	var b strings.Builder
	nonZero := false
	for _, c := range strings.ToUpper(raw) {
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
			nonZero = nonZero || c != '0'
		}
	}
	if b.Len() < 6 || !nonZero {
		return ""
	}
	return b.String()
}

func squash(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

type ImportRequest struct {
	HouseholdID int64
	MemberID    int64
	RegistryID  int64
	FileName    string
	Data        []byte
	// Statement is Data already read by ReadStatement; required for a PDF, optional otherwise.
	Statement *statement.Statement
	// ClosingBalance is the statement's closing balance as printed. Optional: it overrides the one
	// read from the statement's summary, for exports that print none.
	ClosingBalance *int64
}

type ImportResult struct {
	ImportID     int64      `json:"import_id"`
	Account      string     `json:"account"`
	Layout       string     `json:"layout,omitempty"` // the delimiter found, or "fixed-width"
	Source       string     `json:"source,omitempty"` // for a PDF: "pdf-text" or "docling"
	RowsTotal    int        `json:"rows_total"`
	RowsNew      int        `json:"rows_new"`
	RowsLinked   int        `json:"rows_linked"` // lines already posted from a captured SMS or notification
	PeriodFrom   *time.Time `json:"period_from,omitempty"`
	PeriodTo     *time.Time `json:"period_to,omitempty"`
	Assertions   int        `json:"assertions"`
	OpeningPaise *int64     `json:"opening_paise,omitempty"`
	AlreadyDone  bool       `json:"already_imported"`
	Warnings     []string   `json:"warnings,omitempty"`
}

var (
	ErrNotVisible = errors.New("account not found")
	// ErrBadStatement wraps problems with the uploaded file, so callers can answer 400.
	ErrBadStatement = errors.New("bad statement")
)

// cardRounding: card statements round Total Dues to whole rupees, so a summary closing balance can
// differ from the exact sum by under a rupee.
const cardRounding = 99

// ImportStatement posts each new statement line against Expenses:Uncategorized or Income:Uncategorized
// (categorising is P2) and records the statement's balances as assertions. q must be a member
// transaction so row-level security decides which accounts may be imported into.
//
// Any PDF (read first with ReadStatement), text export, workbook or HTML table works (see package
// statement). The account number printed on the statement must
// end in the registry's last four digits when both are known.
//
// Idempotent: a re-uploaded file is recognised by its hash, and each line becomes a raw_event keyed
// on the account and the line's identity (reference and amount, else date, narration, amount and
// occurrence), so overlapping statements never double-post.
func ImportStatement(ctx context.Context, q db.Q, req ImportRequest) (ImportResult, error) {
	var res ImportResult
	var accID int64
	var kind string
	var last4 *string
	err := q.QueryRow(ctx, `SELECT r.account_id, r.kind, r.last4, a.name FROM account_registry r JOIN account a ON a.id = r.account_id
		WHERE r.id = $1 AND r.household_id = $2`, req.RegistryID, req.HouseholdID).Scan(&accID, &kind, &last4, &res.Account)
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

	st := req.Statement
	if st == nil {
		if st, _, err = ParseStatement(req.Data); err != nil {
			return res, fmt.Errorf("%w: %v", ErrBadStatement, err)
		}
	}
	rows := statementRows(st)
	if got := statement.Last4(st.Entity); last4 != nil && got != "" && got != *last4 {
		return res, fmt.Errorf("%w: the statement is for an account ending %s, not %s", ErrBadStatement, got, *last4)
	}
	res.Layout, res.Source, res.Warnings = st.Layout, st.Source, slices.Clone(st.Warnings)
	res.RowsTotal = len(rows)
	if len(rows) == 0 {
		return res, fmt.Errorf("%w: the statement has no transactions", ErrBadStatement)
	}
	closing := req.ClosingBalance
	if closing == nil {
		closing = st.Balances.Closing
	}
	now := time.Now()
	fileEvent, err := insertEvent(ctx, q, req, "file:"+fileSHA, fileSHA,
		fmt.Sprintf("statement file %s (%s, %d lines)", Redact(req.FileName), st.Layout, len(rows)), now)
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

	// The period covers the statement's declared range, widened to its lines.
	first, last := rows[0].Date, rows[len(rows)-1].Date
	if st.PeriodFrom != nil && st.PeriodFrom.Before(first) {
		first = *st.PeriodFrom
	}
	if st.PeriodTo != nil && st.PeriodTo.After(last) {
		last = *st.PeriodTo
	}
	res.PeriodFrom, res.PeriodTo = &first, &last

	// Opening balance, only for an account with no history yet: from the first running balance, else
	// the summary's opening balance, else the closing balance less every line. For an account with
	// history, SyncOpenings keeps the opening right at its earliest balance as alerts and older
	// statements come in.
	var hasHistory bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posting WHERE account_id = $1)`, accID).Scan(&hasHistory); err != nil {
		return res, err
	}
	if !hasHistory {
		var opening *int64
		switch {
		case rows[0].Balance != nil:
			v := balSign*(*rows[0].Balance) - rows[0].Paise
			opening = &v
		case st.Balances.Opening != nil:
			v := balSign * (*st.Balances.Opening)
			opening = &v
		case closing != nil:
			v := balSign * (*closing)
			for _, r := range rows {
				v -= r.Paise
			}
			opening = &v
		}
		if opening != nil {
			day := first.AddDate(0, 0, -1)
			res.OpeningPaise = opening
			if *opening != 0 {
				eq, err := ledger.SystemAccount(ctx, q, req.HouseholdID, ledger.KeyOpeningBalances)
				if err != nil {
					return res, err
				}
				if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: day,
					Narration: "Opening balance from statement", RawEventID: &fileEvent, CreatedBy: "system",
					Postings: []ledger.Posting{{AccountID: accID, Paise: *opening}, {AccountID: eq, Paise: -*opening}}}); err != nil {
					return res, err
				}
			}
			if err := assertBalance(ctx, q, req.HouseholdID, accID, day, *opening, fileEvent); err != nil {
				return res, err
			}
			res.Assertions++
		}
	}

	addOns, err := addOnHolders(ctx, q, req, kind, rows)
	if err != nil {
		return res, err
	}
	seen := map[string]int{}
	var clearing int64
	for _, r := range rows {
		addOn := addOns[r.Holder] // the add-on holder, nil for the card owner
		key := lineKey(r, seen)
		ks := sha256.Sum256([]byte(key))
		// The key holds the unredacted narration, so only its hash is stored.
		sourceRef := fmt.Sprintf("stmt:%d:%s", req.RegistryID, hex.EncodeToString(ks[:16]))
		evID, err := insertEvent(ctx, q, req, sourceRef, "", Redact(r.Description), now)
		if err != nil {
			return res, err
		}
		if evID == 0 {
			continue // already posted from an earlier statement
		}
		// A debit card payment held on the card: this line says the account it came from.
		if kind == "bank" {
			if _, err := debitcard.SettleLine(ctx, q, req.HouseholdID, req.RegistryID, r.Paise, r.Date, now); err != nil {
				return res, fmt.Errorf("line %d: %w", r.Line, err)
			}
		}
		// A payment the phone captured and the member already posted: link the line, don't post it twice.
		linked, err := linkCaptured(ctx, q, req, accID, r, evID)
		if err != nil {
			return res, fmt.Errorf("line %d: %w", r.Line, err)
		}
		if linked {
			res.RowsLinked++
			continue
		}
		counter := expAcc
		if r.Paise > 0 {
			counter = incAcc
			// A payment into a credit card is a transfer from a household account, never income: it
			// waits in the clearing account until settle.PairTransfers finds the bank's debit.
			if kind == "card" && cardpay.Looks(r.Description) {
				if clearing == 0 {
					if clearing, err = ledger.SystemAccount(ctx, q, req.HouseholdID, ledger.KeyTransfers); err != nil {
						return res, err
					}
				}
				counter = clearing
			}
		}
		narr := Redact(r.Description)
		if narr == "" {
			narr = "Statement line"
		}
		entryID, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: r.Date, Narration: narr,
			RawEventID: &evID, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: accID, Paise: r.Paise}, {AccountID: counter, Paise: -r.Paise}}})
		if err != nil {
			return res, fmt.Errorf("line %d: %w", r.Line, err)
		}
		// A capture still waiting for its answer now categorises this entry when answered.
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = $1 WHERE id = (
			SELECT id FROM txn_proposal WHERE household_id = $2 AND registry_id = $3 AND status = 'pending'
			  AND entry_id IS NULL AND amount_paise = $4 AND direction = $5 AND occurred_on BETWEEN $6::date - 3 AND $6::date + 3
			ORDER BY abs(occurred_on - $6::date), id LIMIT 1)`,
			entryID, req.HouseholdID, req.RegistryID, abs(r.Paise), direction(r.Paise), r.Date); err != nil {
			return res, fmt.Errorf("line %d: %w", r.Line, err)
		}
		if addOn != nil && r.Paise < 0 {
			// An add-on card's line: billed on this card, spent by the add-on holder. The holder's own
			// phone capture of it is linked by LinkAddOnCaptures, which can see the holder's cards.
			m := *addOn
			if err := attrib.Record(ctx, q, req.HouseholdID, entryID, req.RegistryID,
				attrib.Facts{SpentBy: &m, Inferred: map[string]string{"spent_by": "addon_holder"}}, nil, false); err != nil {
				return res, fmt.Errorf("line %d: %w", r.Line, err)
			}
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
	if closing != nil && rows[len(rows)-1].Balance == nil {
		want := balSign * (*closing)
		have, err := ledger.Balance(ctx, q, accID, last)
		if err != nil {
			return res, err
		}
		if d := want - have; kind == "card" && req.ClosingBalance == nil && d != 0 && d >= -cardRounding && d <= cardRounding {
			res.Warnings = append(res.Warnings, fmt.Sprintf("closing balance on the statement is rounded by %s; not asserted", money.Format(abs(d))))
		} else {
			if err := assertBalance(ctx, q, req.HouseholdID, accID, last, want, fileEvent); err != nil {
				return res, err
			}
			res.Assertions++
		}
	}
	id, err := db.NextID(ctx, q, "statement_import")
	if err != nil {
		return res, err
	}
	// A card statement's dues open a card bill obligation (oblig.CardBills); the total due falls back
	// to the closing balance (what the card is owed).
	var dues statement.Dues
	if kind == "card" {
		dues = st.Dues
		if dues.TotalDue == nil && closing != nil && *closing >= 0 {
			dues.TotalDue = closing
		}
	}
	_, err = q.Exec(ctx, `INSERT INTO statement_import (id, household_id, registry_id, raw_event_id, profile, period_from, period_to,
		rows_total, rows_new, imported_by_member_id, due_date, minimum_due_paise, total_due_paise)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		id, req.HouseholdID, req.RegistryID, fileEvent, "auto:"+st.Layout, res.PeriodFrom, res.PeriodTo, res.RowsTotal, res.RowsNew, req.MemberID,
		dues.DueDate, dues.MinimumDue, dues.TotalDue)
	res.ImportID = id
	return res, err
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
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
		id, req.HouseholdID, req.MemberID, sourceRef, at, "statement", redacted, contentSHA)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		// Taken back from a reading that didn't add up: this reading posts it again.
		return reuseVoided(ctx, q, req.HouseholdID, sourceRef)
	}
	return id, nil
}

func assertBalance(ctx context.Context, q db.Q, hh, accID int64, asOf time.Time, paise, rawEvent int64) error {
	_, err := q.Exec(ctx, `INSERT INTO balance_assertion (household_id, account_id, as_of, balance_paise, source, raw_event_id)
		VALUES ($1, $2, $3, $4, 'statement', $5) ON CONFLICT DO NOTHING`, hh, accID, asOf, paise, rawEvent)
	return err
}

func direction(paise int64) string {
	if paise < 0 {
		return "debit"
	}
	return "credit"
}

// addOnHolders resolves a card statement's holder names to members other than the card's owner. A
// name matches the member whose display name is its first word ("Kairav Nitin Sheth" is Kairav).
func addOnHolders(ctx context.Context, q db.Q, req ImportRequest, kind string, rows []Row) (map[string]*int64, error) {
	out := map[string]*int64{}
	if kind != "card" {
		return out, nil
	}
	names := map[string]bool{}
	for _, r := range rows {
		if r.Holder != "" {
			names[r.Holder] = true
		}
	}
	if len(names) == 0 {
		return out, nil
	}
	var owner int64
	if err := q.QueryRow(ctx, `SELECT legal_owner_member_id FROM account_registry WHERE id = $1`, req.RegistryID).Scan(&owner); err != nil {
		return nil, err
	}
	type mem struct {
		ID   int64
		Name string
	}
	rs, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1`, req.HouseholdID)
	if err != nil {
		return nil, err
	}
	members, err := pgx.CollectRows(rs, pgx.RowToStructByPos[mem])
	if err != nil {
		return nil, err
	}
	for name := range names {
		// The first name decides ("Kairav Nitin Sheth" carries his father's name too); failing that,
		// a name that has exactly one member's display name in it.
		words := strings.Fields(strings.ToLower(name))
		var first, anyWord []int64
		for _, m := range members {
			dn := strings.ToLower(strings.TrimSpace(m.Name))
			if dn == "" || len(words) == 0 {
				continue
			}
			if words[0] == dn {
				first = append(first, m.ID)
			}
			if slices.Contains(words, dn) {
				anyWord = append(anyWord, m.ID)
			}
		}
		hit := first
		if len(hit) == 0 {
			hit = anyWord
		}
		if len(hit) == 1 && hit[0] != owner {
			out[name] = &hit[0]
		}
	}
	return out, nil
}

// LinkAddOnCaptures links an add-on holder's phone captures, still waiting on their own card, to
// the add-on lines of the primary card's statement (attributed to them on import): same amount
// and direction within three days. The capture's answer then categorises the statement's entry
// instead of posting the spend a second time. It runs with the system connection, since the
// statement's member can't see the holder's cards.
func LinkAddOnCaptures(ctx context.Context, q db.Q) (int64, error) {
	tag, err := q.Exec(ctx, `
		WITH lines AS (
			SELECT e.id AS entry_id, e.household_id, e.entry_date, a.spent_by_member_id AS holder,
			       abs(po.amount_paise) AS paise, src.institution
			FROM txn_attribution a
			JOIN journal_entry e ON e.id = a.entry_id
			JOIN account_registry src ON src.id = a.paid_from_registry_id
			JOIN posting po ON po.entry_id = e.id AND po.account_id = src.account_id
			WHERE a.inferred->>'spent_by' = 'addon_holder'
			  AND NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
		), pick AS (
			SELECT DISTINCT ON (p.id) p.id AS proposal_id, l.entry_id
			FROM lines l
			JOIN account_registry ar ON ar.household_id = l.household_id AND ar.kind = 'card'
			  AND ar.legal_owner_member_id = l.holder AND ar.institution = l.institution
			JOIN txn_proposal p ON p.registry_id = ar.id AND p.household_id = l.household_id
			  AND p.status = 'pending' AND p.entry_id IS NULL AND p.direction = 'debit'
			  AND p.amount_paise = l.paise AND p.occurred_on BETWEEN l.entry_date - 3 AND l.entry_date + 3
			ORDER BY p.id, abs(p.occurred_on - l.entry_date), l.entry_id
		), one AS (
			SELECT DISTINCT ON (entry_id) entry_id, proposal_id FROM pick ORDER BY entry_id, proposal_id
		)
		UPDATE txn_proposal p SET entry_id = one.entry_id FROM one WHERE p.id = one.proposal_id`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// linkCaptured finds an entry the member already posted from a capture for this line: same account
// and amount within three days, not yet claimed by another statement line, the reference deciding
// between candidates. It records the line as confirming that entry.
func linkCaptured(ctx context.Context, q db.Q, req ImportRequest, accID int64, r Row, evID int64) (bool, error) {
	var entryID int64
	err := q.QueryRow(ctx, `SELECT e.id FROM txn_proposal p
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.household_id = $1 AND p.registry_id = $2 AND p.status IN ('confirmed','edited','auto_posted')
		  AND p.occurred_on BETWEEN $5::date - 3 AND $5::date + 3
		  AND e.raw_event_id = p.raw_event_id AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id)
		  -- On the account now: posted there, or moved there later (a debit card payment booked to
		  -- its bank account once known) in an entry of the same raw event.
		  AND (SELECT COALESCE(sum(po.amount_paise), 0) FROM posting po JOIN journal_entry x ON x.id = po.entry_id
		       WHERE x.raw_event_id = p.raw_event_id AND x.household_id = p.household_id AND po.account_id = $3) = $4
		  AND NOT EXISTS (SELECT 1 FROM raw_event_entry x WHERE x.entry_id = e.id AND x.kind = 'statement_line')
		ORDER BY (p.reference IS NOT NULL AND (upper($6) LIKE '%' || p.reference || '%' OR upper($7) = p.reference)) DESC,
		  abs(p.occurred_on - $5::date), e.id
		LIMIT 1`, req.HouseholdID, req.RegistryID, accID, r.Paise, r.Date,
		strings.ToUpper(strings.ReplaceAll(r.Description, " ", "")), strings.ToUpper(r.Ref)).Scan(&entryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = q.Exec(ctx, `INSERT INTO raw_event_entry (raw_event_id, entry_id, household_id, kind) VALUES ($1, $2, $3, 'statement_line')`,
		evID, entryID, req.HouseholdID)
	return err == nil, err
}
