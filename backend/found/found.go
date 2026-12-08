package found

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound = errors.New("found notice not found")
	ErrInvalid  = errors.New("invalid answer")
	ErrDecided  = errors.New("already answered")
)

// Batch: messages read per run (the cursor moves on; the next tick reads the rest).
const Batch = 500

// PayLookBack: payments to known billers this far back are looked at for bills nobody added.
const PayLookBack = 100

// Result counts what a run did.
type Result struct {
	Read         int `json:"read"`
	Notices      int `json:"notices"`
	Updated      int `json:"updated"` // a tracked bill or deadline took the notice's amount or date
	Asked        int `json:"asked"`   // a new bill_found / deadline_found card
	Jumps        int `json:"jumps"`
	FromPayments int `json:"from_payments"`
}

func day(t time.Time) time.Time {
	l := t.In(IST)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// Run reads the household's new messages and payments (q: the owner role).
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	var last int64
	if err := q.QueryRow(ctx, `INSERT INTO found_scan (household_id) VALUES ($1)
		ON CONFLICT (household_id) DO UPDATE SET household_id = EXCLUDED.household_id RETURNING last_raw_event_id`, hh).Scan(&last); err != nil {
		return res, err
	}
	rows, err := q.Query(ctx, `SELECT r.id, r.member_id, COALESCE(NULLIF(m.header_from, ''), r.sender, m.envelope_from, ''),
		r.body_redacted, COALESCE(m.sent_at, r.received_at)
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
		if m.member == nil {
			continue
		}
		n, ok := Read(m.from, m.text, m.sent)
		if !ok {
			continue
		}
		res.Notices++
		raw := m.id
		if err := handle(ctx, q, hh, *m.member, n, fmt.Sprintf("raw:%d", raw), &raw, nil, now, &res); err != nil {
			return res, fmt.Errorf("found: raw event %d: %w", raw, err)
		}
	}
	if len(list) > 0 {
		if _, err := q.Exec(ctx, `UPDATE found_scan SET last_raw_event_id = $2, updated_at = now() WHERE household_id = $1`, hh, last); err != nil {
			return res, err
		}
	}
	// Payments once a day.
	tag, err := q.Exec(ctx, `UPDATE found_scan SET pay_scanned_on = $2 WHERE household_id = $1
		AND pay_scanned_on IS DISTINCT FROM $2::date`, hh, day(now).Format("2006-01-02"))
	if err != nil || tag.RowsAffected() == 0 {
		return res, err
	}
	return res, fromPayments(ctx, q, hh, now, &res)
}

func ignored(ctx context.Context, q db.Q, hh int64, n Notice) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM found_ignore WHERE household_id = $1 AND what = $2 AND key = $3
		AND (account_ref = $4 OR account_ref = ''))`, hh, n.What, n.Key, n.AccountRef).Scan(&ok)
	return ok, err
}

func foundKey(n Notice) string {
	if n.AccountRef == "" {
		return n.Key
	}
	return n.Key + ":" + n.AccountRef
}

// handle files one notice: it updates what the household tracks, or asks who pays it.
func handle(ctx context.Context, q db.Q, hh, member int64, n Notice, ref string, raw, entry *int64, now time.Time, res *Result) error {
	today := day(now)
	var due *string
	if n.DueOn != nil {
		s := n.DueOn.Format("2006-01-02")
		due = &s
	}
	var amt *int64
	if n.AmountPaise > 0 {
		amt = &n.AmountPaise
	}
	insert := func(status string, billID, deadlineID *int64) (int64, error) {
		var id int64
		err := q.QueryRow(ctx, `INSERT INTO found_notice (household_id, member_id, ref, raw_event_id, entry_id, what, kind, key, account_ref,
			label, amount_paise, due_on, status, bill_id, deadline_id, decided_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, CASE WHEN $13 = 'asked' THEN NULL ELSE now() END)
			ON CONFLICT (household_id, ref) DO NOTHING RETURNING id`,
			hh, member, ref, raw, entry, n.What, n.Kind, n.Key, n.AccountRef, n.Label, amt, due, status, billID, deadlineID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil // read before
		}
		return id, err
	}
	if ign, err := ignored(ctx, q, hh, n); err != nil || ign {
		if err == nil {
			_, err = insert("ignored", nil, nil)
		}
		return err
	}

	switch n.What {
	case "bill":
		b, ok, err := bills.ByBiller(ctx, q, hh, n.Key, n.AccountRef)
		if err != nil {
			return err
		}
		if !ok {
			if b, ok, err = unlinkedBill(ctx, q, hh, n); err != nil {
				return err
			}
		}
		if ok {
			id, err := insert("linked", &b.ID, nil)
			if err != nil || id == 0 {
				return err
			}
			jumped, err := bills.Billed(ctx, q, hh, b, n.AmountPaise, n.DueOn, raw)
			if err != nil {
				return err
			}
			res.Updated++
			if jumped {
				res.Jumps++
			}
			return nil
		}
	case "deadline":
		d, ok, err := deadlines.ByFoundKey(ctx, q, hh, foundKey(n))
		if err != nil {
			return err
		}
		if !ok {
			if d, ok, err = unlinkedDeadline(ctx, q, hh, n, raw); err != nil {
				return err
			}
		}
		if ok {
			id, err := insert("linked", nil, &d.ID)
			if err != nil || id == 0 {
				return err
			}
			if moved, err := deadlines.Found(ctx, q, d, *n.DueOn, amt, raw); err != nil {
				return err
			} else if moved {
				res.Updated++
			}
			return nil
		}
	}

	// Nothing tracks it. An old notice (a backfill) is kept but asks nothing.
	if n.DueOn != nil && n.DueOn.Before(today) {
		_, err := insert("stale", nil, nil)
		return err
	}
	id, err := insert("asked", nil, nil)
	if err != nil || id == 0 {
		return err
	}
	// The newest notice for the same bill or deadline asks; earlier unanswered ones step aside.
	rows, err := q.Query(ctx, `UPDATE found_notice SET status = 'stale', decided_at = now() WHERE household_id = $1 AND what = $2
		AND key = $3 AND account_ref = $4 AND status = 'asked' AND id <> $5 RETURNING id`, hh, n.What, n.Key, n.AccountRef, id)
	if err != nil {
		return err
	}
	old, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, o := range old {
		if err := resolveCard(ctx, q, hh, o); err != nil {
			return err
		}
	}
	return ask(ctx, q, hh, member, id, n, entry != nil, res)
}

func cardKey(id int64) string { return fmt.Sprintf("found:%d", id) }

func resolveCard(ctx context.Context, q db.Q, hh, id int64) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, cardKey(id))
	return err
}

func ask(ctx context.Context, q db.Q, hh, member, id int64, n Notice, fromPayment bool, res *Result) error {
	var title, kind string
	when := ""
	if n.DueOn != nil {
		when = " due " + n.DueOn.Format("Mon 2 Jan")
		if n.DueOn.Year() != time.Now().Year() {
			when = " due " + n.DueOn.Format("2 Jan 2006")
		}
	}
	amt := ""
	if n.AmountPaise > 0 {
		amt = " " + splitwise.Rupees(n.AmountPaise)
	}
	switch {
	case fromPayment:
		kind = "bill_found"
		title = fmt.Sprintf("You pay %s (%s last time). Track it as a monthly bill? Who pays it?", n.Label, strings.TrimSpace(amt))
	case n.What == "bill":
		kind = "bill_found"
		title = fmt.Sprintf("Found a %s:%s%s. Who pays it?", n.Label, amt, when)
	default:
		kind = "deadline_found"
		title = fmt.Sprintf("%s%s%s. Who takes care of it?", n.Label, amt, when)
	}
	m := member
	ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: kind, DedupeKey: cardKey(id), Title: title,
		Payload: map[string]any{"found_id": id, "what": n.What, "kind": n.Kind, "label": n.Label, "amount_paise": n.AmountPaise,
			"due_on": dateOrNil(n.DueOn), "recurrence": n.Recurrence}})
	if ok {
		res.Asked++
	}
	return err
}

func dateOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format("2006-01-02")
}

// unlinkedBill: the one bill of the notice's kind the household added by hand and no biller names
// yet (its name or match words naming the biller, else the only one of that kind) takes the biller.
func unlinkedBill(ctx context.Context, q db.Q, hh int64, n Notice) (bills.Bill, bool, error) {
	list, err := bills.Unlinked(ctx, q, hh, n.Kind)
	if err != nil || len(list) == 0 {
		return bills.Bill{}, false, err
	}
	name := billerName(n.Key)
	var named []bills.Bill
	for _, b := range list {
		if match.TextScore(name, b.Name+" "+strings.Join(b.MatchWords, " ")) >= 0.5 {
			named = append(named, b)
		}
	}
	pick := named
	if len(pick) == 0 {
		pick = list
	}
	if len(pick) != 1 {
		return bills.Bill{}, false, nil
	}
	if err := bills.SetFound(ctx, q, pick[0].ID, n.Key, n.AccountRef); err != nil {
		return bills.Bill{}, false, err
	}
	b, err := bills.Get(ctx, q, pick[0].ID)
	return b, err == nil, err
}

// unlinkedDeadline: a deadline of the same kind added by hand, active, no notice tied to it yet,
// and due within 45 days of the date the notice names (the same renewal) takes the notice.
func unlinkedDeadline(ctx context.Context, q db.Q, hh int64, n Notice, raw *int64) (deadlines.Deadline, bool, error) {
	var id int64
	rows, err := q.Query(ctx, `SELECT id FROM family_deadline WHERE household_id = $1 AND kind = $2 AND found_key IS NULL
		AND status = 'active' AND abs(due_on - $3::date) <= 45`, hh, n.Kind, n.DueOn.Format("2006-01-02"))
	if err != nil {
		return deadlines.Deadline{}, false, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) != 1 {
		return deadlines.Deadline{}, false, err
	}
	id = ids[0]
	if err := deadlines.SetFound(ctx, q, id, foundKey(n), raw); err != nil {
		return deadlines.Deadline{}, false, err
	}
	d, err := deadlines.Get(ctx, q, id)
	return d, err == nil, err
}

// billerName is what a payee shows for a biller key: "bescom" → "BESCOM"; "electricity:somepower" → "somepower".
func billerName(key string) string {
	for _, bl := range billers {
		if bl.key == key && bl.key != bl.kind {
			return bl.name
		}
	}
	if i := strings.Index(key, ":"); i >= 0 {
		return key[i+1:]
	}
	return key
}

// fromPayments finds bills from the household's payments to known billers that no bill tracks.
func fromPayments(ctx context.Context, q db.Q, hh int64, now time.Time, res *Result) error {
	today := day(now)
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, -p.amount_paise, r.legal_owner_member_id,
		e.narration || ' ' || COALESCE((SELECT string_agg(COALESCE(x.counterparty, ''), ' ')
			FROM txn_proposal x WHERE x.entry_id = e.id), '')
		FROM journal_entry e JOIN posting p ON p.entry_id = e.id
		JOIN account_registry r ON r.account_id = p.account_id
		WHERE e.household_id = $1 AND e.entry_date >= $2::date AND p.amount_paise < 0 AND r.legal_owner_member_id IS NOT NULL
		  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry v WHERE v.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM bill_cycle c WHERE c.entry_id = e.id)
		ORDER BY e.entry_date DESC, e.id DESC`, hh, today.AddDate(0, 0, -PayLookBack).Format("2006-01-02"))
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
	seen := map[string]bool{}
	for _, p := range list { // newest first: the latest payment to each biller speaks for it
		key, name, kind, ok := PaidBiller(p.text)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		ref := "pay:" + key
		var known bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM household_bill WHERE household_id = $1 AND biller_key = $2)
			OR EXISTS (SELECT 1 FROM found_notice WHERE household_id = $1 AND (ref = $3 OR (what = 'bill' AND key = $2 AND status IN ('asked','linked'))))`,
			hh, key, ref).Scan(&known); err != nil {
			return err
		}
		if known {
			continue
		}
		// A bill added by hand whose words already find these payments is that biller's.
		var byHand bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM household_bill WHERE household_id = $1 AND kind = $2 AND active
			AND biller_key IS NULL)`, hh, kind).Scan(&byHand); err != nil {
			return err
		}
		n := Notice{What: "bill", Kind: kind, Key: key, Label: name + " " + strings.ReplaceAll(kind, "_", " ") + " bill",
			AmountPaise: p.paise, Cadence: "monthly"}
		if kind == "maintenance" {
			n.Label = name + " maintenance"
		}
		if byHand {
			if _, ok, err := unlinkedBill(ctx, q, hh, n); err != nil || ok {
				if err == nil {
					seen[key] = true
				}
				if err != nil {
					return err
				}
				continue
			}
		}
		next := p.date.AddDate(0, 1, 0)
		for next.Before(today) {
			next = next.AddDate(0, 1, 0)
		}
		n.DueOn = &next
		entry := p.entry
		before := res.Asked
		if err := handle(ctx, q, hh, p.member, n, ref, nil, &entry, now, res); err != nil {
			return err
		}
		if res.Asked > before {
			res.FromPayments++
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Answers

// Row is one found_notice row.
type Row struct {
	ID          int64   `json:"id"`
	MemberID    int64   `json:"member_id"`
	What        string  `json:"what"`
	Kind        string  `json:"kind"`
	Key         string  `json:"key"`
	AccountRef  string  `json:"account_ref,omitempty"`
	Label       string  `json:"label"`
	AmountPaise *int64  `json:"amount_paise,omitempty"`
	DueOn       *string `json:"due_on,omitempty"`
	Status      string  `json:"status"`
	RawEventID  *int64  `json:"raw_event_id,omitempty"`
	EntryID     *int64  `json:"entry_id,omitempty"`
	BillID      *int64  `json:"bill_id,omitempty"`
	DeadlineID  *int64  `json:"deadline_id,omitempty"`
}

const rowCols = `id, member_id, what, kind, key, account_ref, label, amount_paise, to_char(due_on, 'YYYY-MM-DD'), status, raw_event_id,
	entry_id, bill_id, deadline_id`

func scanRow(r pgx.Row) (Row, error) {
	var n Row
	err := r.Scan(&n.ID, &n.MemberID, &n.What, &n.Kind, &n.Key, &n.AccountRef, &n.Label, &n.AmountPaise, &n.DueOn, &n.Status,
		&n.RawEventID, &n.EntryID, &n.BillID, &n.DeadlineID)
	return n, err
}

// Get reads a notice of the household (q: the owner role, or a member transaction).
func Get(ctx context.Context, q db.Q, hh, id int64) (Row, error) {
	n, err := scanRow(q.QueryRow(ctx, `SELECT `+rowCols+` FROM found_notice WHERE household_id = $1 AND id = $2`, hh, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return n, ErrNotFound
	}
	return n, err
}

// Pending lists the household's notices still waiting for an answer.
func Pending(ctx context.Context, q db.Q, hh int64) ([]Row, error) {
	rows, err := q.Query(ctx, `SELECT `+rowCols+` FROM found_notice WHERE household_id = $1 AND status = 'asked'
		ORDER BY due_on NULLS LAST, id`, hh)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Row, error) { return scanRow(r) })
	if list == nil {
		list = []Row{}
	}
	return list, err
}

func memberName(ctx context.Context, q db.Q, hh, id int64) (string, error) {
	var name string
	err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE household_id = $1 AND id = $2`, hh, id).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: member %d is not in this household", ErrInvalid, id)
	}
	return name, err
}

// Accept tracks a found bill or deadline with payer as the member who pays it or takes care of it
// (q: the owner role; me: the member answering). Done is the line the phone shows.
func Accept(ctx context.Context, q db.Q, hh, me, id, payer int64, now time.Time) (string, error) {
	n, err := Get(ctx, q, hh, id)
	if err != nil {
		return "", err
	}
	if n.Status != "asked" {
		return "", ErrDecided
	}
	who, err := memberName(ctx, q, hh, payer)
	if err != nil {
		return "", err
	}
	if payer == me {
		who = "you"
	}
	var done string
	switch n.What {
	case "bill":
		b, ok, err := bills.ByBiller(ctx, q, hh, n.Key, n.AccountRef)
		if err != nil {
			return "", err
		}
		if !ok {
			in := bills.Input{Kind: &n.Kind, Name: &n.Label, PayerMemberID: &payer, MatchWords: []string{billerName(n.Key)}}
			if n.DueOn != nil {
				dd, _ := time.Parse("2006-01-02", *n.DueOn)
				dayN := dd.Day()
				in.DueDay, in.FirstDueOn = &dayN, n.DueOn
			} else {
				dayN := day(now).Day()
				in.DueDay = &dayN
			}
			if b, err = bills.Create(ctx, q, hh, me, in, now); err != nil {
				return "", err
			}
			if err := bills.SetFound(ctx, q, b.ID, n.Key, n.AccountRef); err != nil {
				return "", err
			}
			if _, err := q.Exec(ctx, `UPDATE household_bill SET source = 'found' WHERE id = $1`, b.ID); err != nil {
				return "", err
			}
			if n.RawEventID != nil && n.AmountPaise != nil {
				var due *time.Time
				if n.DueOn != nil {
					dd, _ := time.Parse("2006-01-02", *n.DueOn)
					due = &dd
				}
				if _, err := bills.Billed(ctx, q, hh, b, *n.AmountPaise, due, n.RawEventID); err != nil {
					return "", err
				}
			} else if n.AmountPaise != nil {
				if _, err := q.Exec(ctx, `UPDATE household_bill SET expected_paise = $2 WHERE id = $1`, b.ID, *n.AmountPaise); err != nil {
					return "", err
				}
			}
		} else if _, err := q.Exec(ctx, `UPDATE household_bill SET payer_member_id = $2, active = true, updated_at = now() WHERE id = $1`, b.ID, payer); err != nil {
			return "", err
		}
		if _, err := q.Exec(ctx, `UPDATE found_notice SET status = 'linked', bill_id = $2, decided_at = now() WHERE id = $1`, id, b.ID); err != nil {
			return "", err
		}
		done = fmt.Sprintf("Tracking %s; %s pay%s it", n.Label, who, sIf(who != "you"))
	default:
		if n.DueOn == nil {
			return "", fmt.Errorf("%w: no date", ErrInvalid)
		}
		fk := n.Key
		if n.AccountRef != "" {
			fk += ":" + n.AccountRef
		}
		d, ok, err := deadlines.ByFoundKey(ctx, q, hh, fk)
		if err != nil {
			return "", err
		}
		if !ok {
			rec := recurrenceFor(n.Kind)
			in := deadlines.Input{Kind: &n.Kind, Title: &n.Label, ResponsibleMemberID: &payer, DueOn: n.DueOn, Recurrence: &rec,
				AmountPaise: n.AmountPaise}
			if d, err = deadlines.Create(ctx, q, hh, me, in); err != nil {
				return "", err
			}
			if err := deadlines.SetFound(ctx, q, d.ID, fk, n.RawEventID); err != nil {
				return "", err
			}
		} else if _, err := q.Exec(ctx, `UPDATE family_deadline SET responsible_member_id = $2, updated_at = now() WHERE id = $1`, d.ID, payer); err != nil {
			return "", err
		}
		if _, err := q.Exec(ctx, `UPDATE found_notice SET status = 'linked', deadline_id = $2, decided_at = now() WHERE id = $1`, id, d.ID); err != nil {
			return "", err
		}
		done = fmt.Sprintf("On the calendar; %s get%s the reminders", who, sIf(who != "you"))
	}
	return done, resolveCard(ctx, q, hh, id)
}

func sIf(b bool) string {
	if b {
		return "s"
	}
	return ""
}

func recurrenceFor(kind string) string {
	switch kind {
	case "sip":
		return "monthly"
	case "insurance_premium", "insurance_renewal", "vehicle_insurance", "property_tax":
		return "yearly"
	}
	return "none"
}

// Ignore answers "not ours": this biller or issuer (and account) is never asked about again.
func Ignore(ctx context.Context, q db.Q, hh, id int64) error {
	n, err := Get(ctx, q, hh, id)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO found_ignore (household_id, what, key, account_ref) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		hh, n.What, n.Key, n.AccountRef); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE found_notice SET status = 'ignored', decided_at = now() WHERE id = $1 AND status = 'asked'`, id); err != nil {
		return err
	}
	return resolveCard(ctx, q, hh, id)
}

var (
	notOursRe = regexp.MustCompile(`(?i)\b(not ours|not mine|not ours|ignore|don'?t track|stop|wrong|spam|no$|nope)\b`)
	meRe      = regexp.MustCompile(`(?i)\b(me|i|mine|myself|i do|i'll|i will)\b`)
)

// Answer is what a reply in words did.
type Answer struct {
	Done     string `json:"done,omitempty"`
	Question string `json:"question,omitempty"`
}

// Reply reads an answer in words: a member's name (or "me") accepts with them as the payer, "not
// ours" ignores it; anything else is asked again.
func Reply(ctx context.Context, q db.Q, hh, me, id int64, text string, now time.Time) (Answer, error) {
	n, err := Get(ctx, q, hh, id)
	if err != nil {
		return Answer{}, err
	}
	if n.Status != "asked" {
		return Answer{}, ErrDecided
	}
	t := strings.TrimSpace(text)
	if notOursRe.MatchString(t) {
		if err := Ignore(ctx, q, hh, id); err != nil {
			return Answer{}, err
		}
		return Answer{Done: "Won't ask about " + n.Label + " again"}, nil
	}
	rows, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return Answer{}, err
	}
	type mem struct {
		id   int64
		name string
	}
	ms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mem, error) {
		var m mem
		return m, r.Scan(&m.id, &m.name)
	})
	if err != nil {
		return Answer{}, err
	}
	var hit []int64
	low := strings.ToLower(t)
	for _, m := range ms {
		if name := strings.ToLower(strings.TrimSpace(m.name)); name != "" &&
			regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).MatchString(low) {
			hit = append(hit, m.id)
		}
	}
	if len(hit) == 0 && meRe.MatchString(t) {
		hit = []int64{me}
	}
	if len(hit) != 1 {
		q := "Who pays it? Say a name, or \"not ours\"."
		if n.What == "deadline" {
			q = "Who takes care of it? Say a name, or \"not ours\"."
		}
		return Answer{Question: q}, nil
	}
	done, err := Accept(ctx, q, hh, me, id, hit[0], now)
	return Answer{Done: done}, err
}
