// Package medical keeps the household's medical bills and health-insurance claims, and its emergency
// information (package L1, migrations 113–114). Both are found from sources first: claim messages from
// insurers and TPAs in mail and SMS, larger hospital payments, and the accounts, policies and FDs the
// household already tracks. Both are open to every member of the household.
//
// The insurer's reimbursement is money owed: a filed or approved reimbursement claim opens a
// 'reimbursement' obligation, which the bank credit closes through the obligation matcher. Nothing
// here writes the ledger.
package medical

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/oblig"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound = errors.New("medical claim not found")
	ErrInvalid  = errors.New("invalid medical claim")
)

const (
	// Batch: messages read per run (the cursor moves on; the next tick reads the rest).
	Batch = 500
	// BillMinPaise: hospital payments from this much are asked about ("Claim it from insurance?").
	BillMinPaise = 300000
	// BillLookBack: payments this many days back are asked about (reimbursement deadlines are 15–30 days).
	BillLookBack = 45
	// approvedDays, filedDays: how long the money may take once approved, or once filed.
	approvedDays = 15
	filedDays    = 45
)

// Statuses (medical_claim.status), in the order a claim moves.
const (
	Asked    = "asked"
	ToFile   = "to_file"
	Filed    = "filed"
	Query    = "query"
	Approved = "approved"
	Settled  = "settled"
	Rejected = "rejected"
	Dropped  = "dropped"
)

var rank = map[string]int{Asked: 0, ToFile: 1, Filed: 2, Query: 3, Approved: 4, Settled: 6, Rejected: 6, Dropped: 7}

// Result counts what a run did.
type Result struct {
	Read      int `json:"read"`
	Notices   int `json:"notices"`
	Claims    int `json:"claims"`    // new claims heard of
	Moved     int `json:"moved"`     // claims whose status changed
	Owed      int `json:"owed"`      // reimbursements opened
	Bills     int `json:"bills"`     // hospital payments asked about
	Emergency int `json:"emergency"` // emergency items found or updated
}

func day(t time.Time) time.Time {
	l := t.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// Run reads the household's new messages, closes claims whose money arrived, asks about new
// hospital payments once a day, and refreshes the emergency list (q: the owner role).
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	var last int64
	var scanned *time.Time
	if err := q.QueryRow(ctx, `INSERT INTO medical_scan (household_id) VALUES ($1)
		ON CONFLICT (household_id) DO UPDATE SET household_id = EXCLUDED.household_id RETURNING last_raw_event_id, pay_scanned_on`, hh).Scan(&last, &scanned); err != nil {
		return res, err
	}
	rows, err := q.Query(ctx, `SELECT r.id, r.member_id, COALESCE(NULLIF(m.header_from, ''), r.sender, m.envelope_from, ''),
		COALESCE(m.subject, '') || ' ' || r.body_redacted, COALESCE(m.sent_at, r.received_at)
		FROM raw_event r LEFT JOIN email_message m ON m.raw_event_id = r.id
		WHERE r.household_id = $1 AND r.id > $2 AND r.source IN ('sms','notification','email','gmail')
		ORDER BY r.id LIMIT $3`, hh, last, Batch)
	if err != nil {
		return res, err
	}
	type msg struct {
		id     int64
		member *int64
		from   string
		text   string
		sent   time.Time
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (msg, error) {
		var m msg
		return m, r.Scan(&m.id, &m.member, &m.from, &m.text, &m.sent)
	})
	if err != nil {
		return res, err
	}
	for _, m := range list {
		last = m.id
		res.Read++
		n, ok := Read(m.from, m.text, m.sent)
		if !ok {
			continue
		}
		res.Notices++
		raw := m.id
		if err := File(ctx, q, hh, m.member, n, &raw, now, &res); err != nil {
			return res, fmt.Errorf("medical: raw event %d: %w", raw, err)
		}
	}
	if len(list) > 0 {
		if _, err := q.Exec(ctx, `UPDATE medical_scan SET last_raw_event_id = $2, updated_at = now() WHERE household_id = $1`, hh, last); err != nil {
			return res, err
		}
	}
	if err := settleFromObligations(ctx, q, hh, now, &res); err != nil {
		return res, err
	}
	today := day(now)
	if scanned == nil || scanned.Before(today) {
		if _, err := q.Exec(ctx, `UPDATE medical_scan SET pay_scanned_on = $2 WHERE household_id = $1`, hh, today.Format("2006-01-02")); err != nil {
			return res, err
		}
		if err := askBills(ctx, q, hh, now, &res); err != nil {
			return res, err
		}
		n, err := SyncEmergency(ctx, q, hh)
		res.Emergency = n
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

func statusOf(ev string) string {
	switch ev {
	case EvQuery:
		return Query
	case EvApproved:
		return Approved
	case EvSettled:
		return Settled
	case EvRejected:
		return Rejected
	}
	return Filed
}

type claimRow struct {
	id                         int64
	member                     *int64
	ref, insurer, kind, status string
	claimed, approved          *int64
	obligation                 *int64
}

// File applies one notice to its claim: it creates the claim the first time its number is seen (or
// takes over a hospital payment the member said they would claim), moves its status forward, and
// opens, updates or cancels the reimbursement owed. raw: the message (nil: said by a member).
func File(ctx context.Context, q db.Q, hh int64, member *int64, n Notice, raw *int64, now time.Time, res *Result) error {
	on := day(n.On)
	if n.On.IsZero() {
		on = day(now)
	}
	kind := "unknown"
	switch {
	case n.Cashless:
		kind = "cashless"
	case n.Reimbursement:
		kind = "reimbursement"
	}
	var c claimRow
	load := func(where string, args ...any) error {
		return q.QueryRow(ctx, `SELECT id, member_id, claim_ref, insurer, kind, status, claimed_paise, approved_paise, obligation_id
			FROM medical_claim WHERE household_id = $1 AND `+where+` FOR UPDATE`, append([]any{hh}, args...)...).
			Scan(&c.id, &c.member, &c.ref, &c.insurer, &c.kind, &c.status, &c.claimed, &c.approved, &c.obligation)
	}
	err := load(`claim_ref = $2`, n.Ref)
	if errors.Is(err, pgx.ErrNoRows) {
		// A hospital payment the member said they'd claim (or that is still asked about), within the
		// last two months, whose bill fits what is claimed or whose hospital is named.
		err = load(`claim_ref LIKE 'pay:%' AND status IN ('asked','to_file') AND treated_on BETWEEN $2::date - 75 AND $2::date
			AND (($3::bigint > 0 AND bill_paise IS NOT NULL AND abs(bill_paise - $3::bigint) * 100 <= bill_paise * 15)
			  OR ($4 <> '' AND hospital <> '' AND (position(lower(split_part($4, ' ', 1)) in lower(hospital)) > 0)))
			ORDER BY treated_on DESC, id DESC LIMIT 1`, on.Format("2006-01-02"), n.ClaimedPaise, n.Hospital)
		if err == nil {
			if _, err = q.Exec(ctx, `UPDATE medical_claim SET claim_ref = $2 WHERE id = $1`, c.id, n.Ref); err != nil {
				return err
			}
			c.ref = n.Ref
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		status := statusOf(n.Event)
		if err := q.QueryRow(ctx, `INSERT INTO medical_claim (household_id, member_id, claim_ref, insurer, patient, hospital, kind, status,
			treated_on, status_on, last_raw_event_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $10)
			RETURNING id, member_id, claim_ref, insurer, kind, status, claimed_paise, approved_paise, obligation_id`,
			hh, member, n.Ref, n.Insurer, n.Patient, n.Hospital, kind, status, on.Format("2006-01-02"), raw).
			Scan(&c.id, &c.member, &c.ref, &c.insurer, &c.kind, &c.status, &c.claimed, &c.approved, &c.obligation); err != nil {
			return err
		}
		res.Claims++
	} else if err != nil {
		return err
	}
	// Each message once.
	var amount *int64
	for _, p := range []int64{n.SettledPaise, n.ApprovedPaise, n.ClaimedPaise} {
		if p > 0 {
			amount = &p
			break
		}
	}
	ev := n.Event
	if raw == nil {
		ev = "member"
	}
	tag, err := q.Exec(ctx, `INSERT INTO medical_claim_event (household_id, claim_id, raw_event_id, event, amount_paise, on_date)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (claim_id, raw_event_id) DO NOTHING`, hh, c.id, raw, ev, amount, on.Format("2006-01-02"))
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	status := c.status
	if to := statusOf(n.Event); n.Event != EvCashless && rank[to] > rank[c.status] && c.status != Dropped {
		status = to
		res.Moved++
	} else if c.status == Asked || c.status == ToFile {
		status = Filed // the insurer has heard of it
		res.Moved++
	}
	if kind == "unknown" {
		kind = c.kind
	}
	if _, err := q.Exec(ctx, `UPDATE medical_claim SET status = $2, kind = $3, status_on = CASE WHEN status <> $2 THEN $4::date ELSE status_on END,
		insurer = CASE WHEN insurer = '' THEN $5 ELSE insurer END, patient = CASE WHEN patient = '' THEN $6 ELSE patient END,
		hospital = CASE WHEN hospital = '' THEN $7 ELSE hospital END,
		claimed_paise = COALESCE(NULLIF($8::bigint, 0), claimed_paise), approved_paise = COALESCE(NULLIF($9::bigint, 0), approved_paise),
		settled_paise = COALESCE(NULLIF($10::bigint, 0), settled_paise), member_id = COALESCE(member_id, $11),
		last_raw_event_id = COALESCE($12, last_raw_event_id), updated_at = now() WHERE id = $1`,
		c.id, status, kind, on.Format("2006-01-02"), n.Insurer, n.Patient, n.Hospital, n.ClaimedPaise, n.ApprovedPaise, n.SettledPaise,
		member, raw); err != nil {
		return err
	}
	return Owe(ctx, q, hh, c.id, now, res)
}

// Owe keeps the claim's reimbursement obligation in step with the claim: open while a reimbursement
// is filed or approved and the insurer and an amount are known, expecting the approved amount (else
// what was claimed, with room for deductions); cancelled when the claim is rejected or dropped.
func Owe(ctx context.Context, q db.Q, hh, id int64, now time.Time, res *Result) error {
	var member, oblID, claimed, approved, bill *int64
	var ref, insurer, kind, status, patient, hospital string
	var statusOn *time.Time
	if err := q.QueryRow(ctx, `SELECT member_id, obligation_id, claimed_paise, approved_paise, bill_paise, claim_ref, insurer, kind, status,
		patient, hospital, status_on FROM medical_claim WHERE household_id = $1 AND id = $2`, hh, id).
		Scan(&member, &oblID, &claimed, &approved, &bill, &ref, &insurer, &kind, &status, &patient, &hospital, &statusOn); err != nil {
		return err
	}
	if status == Rejected || status == Dropped || kind == "cashless" {
		if oblID != nil {
			return oblig.Cancel(ctx, q, hh, *oblID)
		}
		return nil
	}
	if status == Settled && oblID == nil {
		return nil // heard of only once paid; the money is already in
	}
	if rank[status] < rank[Filed] || insurer == "" {
		return nil
	}
	expect := approved
	if expect == nil {
		expect = claimed
	}
	if expect == nil {
		expect = bill
	}
	if expect == nil || *expect == 0 {
		return nil
	}
	from := day(now)
	if statusOn != nil {
		from = *statusOn
	}
	days := filedDays
	if approved != nil {
		days = approvedDays
	}
	by := from.AddDate(0, 0, days)
	if oblID != nil {
		_, err := q.Exec(ctx, `UPDATE obligation SET expected_paise = $3, due_by = GREATEST(due_by, $4::date),
			matcher = matcher || jsonb_build_object('amount_tolerance_pct', $5::int)
			WHERE household_id = $1 AND id = $2 AND status IN ('open','escalated')`, hh, *oblID, *expect, by.Format("2006-01-02"), tolerance(approved != nil))
		return err
	}
	words := append(oblig.Words(insurer), "claim")
	m := oblig.Matcher{Direction: "credit", CounterpartyWords: words, OpenEnded: true, AmountTolerancePct: float64(tolerance(approved != nil))}
	if !strings.Contains(ref, ":") {
		m.Reference = ref
	}
	who := patient
	if who == "" {
		who = hospital
	}
	title := "Health insurance claim from " + insurer
	if who != "" {
		title += " (" + who + ")"
	}
	oid, isNew, err := oblig.Open(ctx, q, oblig.Obligation{HouseholdID: hh, MemberID: member, Kind: oblig.Reimbursement, Title: title,
		ExpectedPaise: expect, DueFrom: &from, DueBy: &by, Counterparty: insurer, Matcher: m.Map(), OpenedBy: "system",
		DedupeKey: fmt.Sprintf("medical:%d", id)})
	if err != nil {
		return err
	}
	if isNew {
		res.Owed++
	}
	_, err = q.Exec(ctx, `UPDATE medical_claim SET obligation_id = $2 WHERE id = $1`, id, oid)
	return err
}

// tolerance: an approved amount is paid as approved (a little TDS-free rounding at most); a claimed
// amount usually comes back less (deductions, non-payables).
func tolerance(approved bool) int {
	if approved {
		return 5
	}
	return 60
}

// settleFromObligations marks claims settled once the bank credit closed their reimbursement.
func settleFromObligations(ctx context.Context, q db.Q, hh int64, now time.Time, res *Result) error {
	tag, err := q.Exec(ctx, `UPDATE medical_claim c SET status = 'settled', status_on = $2::date, updated_at = now(),
		settled_paise = COALESCE(c.settled_paise, (SELECT sum(p.amount_paise) FROM obligation_match om JOIN posting p ON p.entry_id = om.entry_id
			JOIN account_registry r ON r.account_id = p.account_id WHERE om.obligation_id = o.id AND p.amount_paise > 0))
		FROM obligation o WHERE c.household_id = $1 AND o.id = c.obligation_id AND o.status = 'closed'
		  AND c.status IN ('filed','query','approved')`, hh, day(now).Format("2006-01-02"))
	if err == nil {
		res.Moved += int(tag.RowsAffected())
	}
	return err
}

// askBills makes an 'asked' claim for each recent hospital, clinic or lab payment of BillMinPaise or
// more filed under Expenses:Health, when the household has health cover. The card asks its payer.
func askBills(ctx context.Context, q db.Q, hh int64, now time.Time, res *Result) error {
	covered, err := HasCover(ctx, q, hh)
	if err != nil || !covered {
		return err
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, x.amount_paise, r.legal_owner_member_id,
		e.narration || ' ' || COALESCE((SELECT string_agg(COALESCE(t.counterparty, ''), ' ') FROM txn_proposal t WHERE t.entry_id = e.id), '')
		FROM journal_entry e
		JOIN posting x ON x.entry_id = e.id JOIN account a ON a.id = x.account_id AND a.name LIKE 'Expenses:Health:Medical%'
		JOIN posting p ON p.entry_id = e.id AND p.amount_paise < 0 JOIN account_registry r ON r.account_id = p.account_id
		WHERE e.household_id = $1 AND e.entry_date >= $2::date AND x.amount_paise >= $3
		  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry v WHERE v.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM medical_claim c WHERE c.entry_id = e.id)
		ORDER BY e.entry_date, e.id`, hh, day(now).AddDate(0, 0, -BillLookBack).Format("2006-01-02"), BillMinPaise)
	if err != nil {
		return err
	}
	type pay struct {
		entry  int64
		date   time.Time
		paise  int64
		member int64
		text   string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pay, error) {
		var p pay
		return p, r.Scan(&p.entry, &p.date, &p.paise, &p.member, &p.text)
	})
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	for _, p := range list {
		if seen[p.entry] || !HospitalPayment(p.text) {
			continue
		}
		seen[p.entry] = true
		tag, err := q.Exec(ctx, `INSERT INTO medical_claim (household_id, member_id, claim_ref, hospital, kind, status, treated_on, status_on,
			bill_paise, entry_id) VALUES ($1, $2, $3, $4, 'unknown', 'asked', $5, $5, $6, $7) ON CONFLICT (household_id, claim_ref) DO NOTHING`,
			hh, p.member, fmt.Sprintf("pay:%d", p.entry), payee(p.text), p.date.Format("2006-01-02"), p.paise, p.entry)
		if err != nil {
			return err
		}
		res.Bills += int(tag.RowsAffected())
	}
	return nil
}

// payee is a payment's words as a short hospital name: the part that names the hospital, in title case.
func payee(text string) string {
	parts := strings.FieldsFunc(text, func(r rune) bool { return r == '/' || r == '|' || r == '\n' })
	best := strings.TrimSpace(text)
	for _, p := range parts {
		if HospitalPayment(p) {
			best = strings.TrimSpace(p)
			break
		}
	}
	best = strings.Join(strings.Fields(best), " ")
	if len(best) > 60 {
		best = strings.TrimSpace(best[:60])
	}
	if strings.ToUpper(best) == best {
		words := strings.Fields(strings.ToLower(best))
		for i, w := range words {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
		best = strings.Join(words, " ")
	}
	return best
}

// HasCover says whether the household shows health insurance: a claim heard of, a health policy
// among its deadlines or emergency list, or a premium filed under Expenses:Health:Insurance.
func HasCover(ctx context.Context, q db.Q, hh int64) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM medical_claim WHERE household_id = $1 AND claim_ref NOT LIKE 'pay:%')
		OR EXISTS (SELECT 1 FROM family_deadline WHERE household_id = $1 AND status = 'active'
			AND kind IN ('insurance_renewal','insurance_premium') AND (title || ' ' || notes) ~* '(health|medi ?claim|family floater|star|care|niva|bupa|ergo|lombard|cigna)')
		OR EXISTS (SELECT 1 FROM emergency_item WHERE household_id = $1 AND NOT hidden AND kind = 'policy'
			AND (title || ' ' || institution || ' ' || notes) ~* '(health|medi ?claim|floater)')
		OR EXISTS (SELECT 1 FROM posting p JOIN account a ON a.id = p.account_id JOIN journal_entry e ON e.id = p.entry_id
			WHERE a.household_id = $1 AND a.name LIKE 'Expenses:Health:Insurance%' AND e.entry_date > current_date - 400)`, hh).Scan(&ok)
	return ok, err
}
