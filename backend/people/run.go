package people

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Result counts one pass of the family job.
type Result struct {
	Reminders int `json:"reminders"` // gentle reminders opened (to lenders and borrowers)
	Found     int `json:"found"`     // payments back that look like a loan repaid
}

// MaxReminders: after this many reminders about one person's loan, the agent stops asking; the
// loan stays on the people screen.
const MaxReminders = 6

// Run is the family job's pass: gentle reminders that fell due, and loans found from a payment
// and the same amount coming back from the same person. Idempotent.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	var err error
	if res.Reminders, err = remind(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("reminders: %w", err)
	}
	if res.Found, err = discover(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("found: %w", err)
	}
	return res, nil
}

type nudgeRow struct {
	member     int64
	key, dir   string
	next       time.Time
	sent       int
	memberName string
}

func remind(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	today := Today(now)
	rows, err := q.Query(ctx, `SELECT n.member_id, n.person_key, n.direction, n.next_on, n.sent, m.display_name
		FROM loan_nudge n JOIN member m ON m.id = n.member_id
		WHERE n.household_id = $1 AND n.next_on <= $2 ORDER BY n.next_on`, hh, today)
	if err != nil {
		return 0, err
	}
	due, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (nudgeRow, error) {
		var n nudgeRow
		err := r.Scan(&n.member, &n.key, &n.dir, &n.next, &n.sent, &n.memberName)
		return n, err
	})
	if err != nil {
		return 0, err
	}
	made := 0
	for _, n := range due {
		var person string
		if err := q.QueryRow(ctx, `SELECT person FROM loan_account WHERE member_id = $1 AND person_key = $2 AND direction = $3`,
			n.member, n.key, n.dir).Scan(&person); err != nil {
			if err == pgx.ErrNoRows {
				_, err = q.Exec(ctx, `DELETE FROM loan_nudge WHERE member_id = $1 AND person_key = $2 AND direction = $3`, n.member, n.key, n.dir)
			}
			if err != nil {
				return made, err
			}
			continue
		}
		p, err := Balance(ctx, q, hh, n.member, person)
		if err != nil {
			return made, err
		}
		open, since := p.LentPaise, p.LentSince
		if n.dir == DirBorrowed {
			open, since = p.OwePaise, p.OweSince
		}
		if open <= 0 || n.sent >= MaxReminders {
			if _, err := q.Exec(ctx, `DELETE FROM loan_nudge WHERE member_id = $1 AND person_key = $2 AND direction = $3`, n.member, n.key, n.dir); err != nil {
				return made, err
			}
			continue
		}
		if err := resolveCards(ctx, q, hh, n.member, n.key); err != nil {
			return made, err
		}
		sinceText := ""
		if since != nil {
			if t, err := time.Parse("2006-01-02", *since); err == nil {
				sinceText = t.Format("2 Jan")
				if t.Year() != today.Year() {
					sinceText = t.Format("2 Jan 2006")
				}
			}
		}
		payload := map[string]any{"person": p.Name, "person_key": p.Key, "amount_paise": open, "since": since, "direction": n.dir,
			"splitwise_paise": p.SplitwisePaise}
		kind, title := "loan_reminder", p.Name+" still owes you "+splitwise.Rupees(open)
		if n.dir == DirBorrowed {
			kind, title = "loan_owed", "You still owe "+p.Name+" "+splitwise.Rupees(open)
			if p.VPA != "" {
				payload["vpa"] = p.VPA
			}
		} else {
			mine, err := myVPA(ctx, q, hh, n.member)
			if err != nil {
				return made, err
			}
			payload["message"] = ReminderText(p.Name, open, sinceText, mine)
		}
		if sinceText != "" {
			title += " since " + sinceText
		}
		member := n.member
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: kind,
			DedupeKey: fmt.Sprintf("%s:%d:%s:%s", kind, n.member, n.key, n.next.Format("2006-01-02")), Title: title, Payload: payload})
		if err != nil {
			return made, err
		}
		if ok {
			made++
		}
		// The next one a month on, then further apart.
		gap := ReminderAfter * (1 + n.sent/2)
		if _, err := q.Exec(ctx, `UPDATE loan_nudge SET sent = sent + 1, next_on = $4::date + $5::int
			WHERE member_id = $1 AND person_key = $2 AND direction = $3`, n.member, n.key, n.dir, today, gap); err != nil {
			return made, err
		}
	}
	return made, nil
}

// ReminderText is the gentle message a lender can send ("Send a reminder" shares it).
func ReminderText(person string, open int64, since, vpa string) string {
	first := strings.Fields(person + " ")[0]
	s := "Hi " + first + ", hope you're doing well! Just a gentle reminder about the " + splitwise.Rupees(open)
	if since != "" {
		s += " from " + since
	}
	s += "."
	if vpa != "" {
		s += " Whenever it suits you, you can send it to " + vpa + "."
	}
	return s + " Thanks!"
}

func myVPA(ctx context.Context, q db.Q, hh, member int64) (string, error) {
	var v string
	err := q.QueryRow(ctx, `SELECT vpa FROM account_registry WHERE household_id = $1 AND legal_owner_member_id = $2
		AND vpa IS NOT NULL AND vpa <> '' AND archived_at IS NULL ORDER BY id LIMIT 1`, hh, member).Scan(&v)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return v, err
}

// FoundWindow: a payment back of the same amount within this many days of one out looks like a loan.
const (
	FoundWindow = 120
	FoundMin    = 50000 // ₹500
)

// discover: an unanswered credit from a person, of exactly what the member sent them (a filed or
// unanswered debit, not a split, not a Splitwise item, not already a loan) in the 120 days before,
// is asked about: "Was that a loan they paid back?". Only when no loan is open with them (then the
// payment card itself offers "paid back").
func discover(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT c.id, c.member_id, c.amount_paise, c.counterparty, c.merchant_key, d.id, to_char(d.occurred_on, 'YYYY-MM-DD')
		FROM txn_proposal c
		JOIN LATERAL (SELECT d.* FROM txn_proposal d
		  WHERE d.household_id = c.household_id AND d.member_id = c.member_id AND d.direction = 'debit'
		    AND d.amount_paise = c.amount_paise AND d.status <> 'rejected'
		    AND d.merchant_key IS NOT DISTINCT FROM c.merchant_key
		    AND d.occurred_on BETWEEN c.occurred_on - $3::int AND c.occurred_on
		    AND d.spent_for IS DISTINCT FROM 'shared' AND COALESCE(cardinality(d.split_with), 0) = 0
		    AND NOT EXISTS (SELECT 1 FROM person_money m WHERE m.proposal_id = d.id)
		    AND NOT EXISTS (SELECT 1 FROM splitwise_match s WHERE s.bank_entry_id = d.entry_id)
		  ORDER BY d.occurred_on DESC LIMIT 1) d ON true
		WHERE c.household_id = $1 AND c.direction = 'credit' AND c.status = 'pending' AND c.member_id IS NOT NULL
		  AND c.amount_paise >= $4 AND c.merchant_key IS NOT NULL AND c.merchant_key <> ''
		  AND c.occurred_at > $2::timestamptz - interval '30 days'
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match s WHERE s.bank_entry_id = c.entry_id)
		  -- Money back on a credit card is the merchant's refund or reversal, never a person repaying
		  -- (prod 2026-12-16: "Nook And Kettle sent you ₹728" was a café's reversal on card 8605).
		  AND c.account_kind IS DISTINCT FROM 'card'
		  AND NOT EXISTS (SELECT 1 FROM account_registry r WHERE r.id = c.registry_id AND r.kind = 'card')`,
		hh, now, FoundWindow, FoundMin)
	if err != nil {
		return 0, err
	}
	type cand struct {
		credit, member, amount int64
		cp, mkey               *string
		debit                  int64
		on                     string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		err := r.Scan(&c.credit, &c.member, &c.amount, &c.cp, &c.mkey, &c.debit, &c.on)
		return c, err
	})
	if err != nil {
		return 0, err
	}
	made := 0
	for _, c := range list {
		person := PersonName(deref(c.cp), deref(c.mkey))
		if person == "" {
			continue
		}
		if skip, err := notAPerson(ctx, q, hh, person, deref(c.mkey)); err != nil || skip {
			if err != nil {
				return made, err
			}
			continue
		}
		p, err := Balance(ctx, q, hh, c.member, person)
		if err != nil {
			return made, err
		}
		if p.LentPaise > 0 {
			continue
		}
		on := c.on
		if t, err := time.Parse("2006-01-02", c.on); err == nil {
			on = t.Format("2 Jan")
		}
		member := c.member
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "loan_found",
			DedupeKey: fmt.Sprintf("loan_found:%d", c.credit),
			Title:     fmt.Sprintf("%s sent you %s, the same as you sent them on %s", person, splitwise.Rupees(c.amount), on),
			Payload: map[string]any{"person": person, "person_key": Key(person), "amount_paise": c.amount,
				"credit_proposal_id": c.credit, "debit_proposal_id": c.debit, "debit_on": c.on}})
		if err != nil {
			return made, err
		}
		if ok {
			made++
		}
	}
	return made, nil
}

// notAPerson: someone the household already knows as something else, a household member (money
// between members is a transfer) or someone who works for the household.
func notAPerson(ctx context.Context, q db.Q, hh int64, person, mkey string) (bool, error) {
	key := Key(person)
	rows, err := q.Query(ctx, `SELECT display_name FROM member WHERE household_id = $1
		UNION ALL SELECT name FROM staff WHERE household_id = $1 AND status IN ('active','suggested')`, hh)
	if err != nil {
		return false, err
	}
	var name string
	hit := false
	if _, err := pgx.ForEachRow(rows, []any{&name}, func() error {
		if k := Key(name); k != "" && (k == key || strings.HasPrefix(key, k+" ") || strings.HasPrefix(k, key+" ")) {
			hit = true
		}
		return nil
	}); err != nil || hit {
		return hit, err
	}
	if mkey != "" {
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM staff WHERE household_id = $1 AND $2 = ANY(merchant_keys))
			OR EXISTS (SELECT 1 FROM account_registry WHERE household_id = $1 AND 'vpa:' || lower(vpa) = $2)`, hh, mkey).Scan(&hit); err != nil {
			return false, err
		}
	}
	return hit, nil
}

var (
	loanWords = regexp.MustCompile(`(?i)\b(loan|udhaa?r|udhari|karz|qarz|lend|lent|borrow|borrowed|repay|repaid|repayment|paying back|paid back|pay back|returning)\b`)
	giftWords = regexp.MustCompile(`(?i)\b(gift|gifts|shagun|shagan|shaguna|blessings?|birthday|bday|wedding|anniversary|diwali|rakhi|bhai dooj|eidi|christmas)\b`)
)

// Signal reads loan or gift words in what a payment said (the UPI note in an alert, the member's
// note): "loan", "gift" or "".
func Signal(texts ...string) string {
	for _, t := range texts {
		if loanWords.MatchString(t) {
			return "loan"
		}
	}
	for _, t := range texts {
		if giftWords.MatchString(t) {
			return "gift"
		}
	}
	return ""
}

// Hint is what a payment card knows about the person on the other side.
type Hint struct {
	Person    string
	LentKey   string // the member's loan account for them (lent)
	BorrowKey string // and for money borrowed from them
	LentPaise int64  // open: they owe the member
	OwePaise  int64  // open: the member owes them
	// SplitwisePaise: their Splitwise balance with the member, kept apart from loans.
	SplitwisePaise int64
	Signal         string // loan | gift | ""
	// TheyGave: the last gift from them, for "what to give back" ("₹5,100 at the wedding, Feb 2025").
	TheyGave string
}

// Hints works out, for the member's payments ids, who is on the other side when it is a person
// (not a business, a household member or staff), with their open loans and gift history.
func Hints(ctx context.Context, q db.Q, hh, member int64, ids []int64) (map[int64]Hint, error) {
	out := map[int64]Hint{}
	if len(ids) == 0 {
		return out, nil
	}
	mn, err := memberName(ctx, q, hh, member)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT p.id, COALESCE(p.counterparty, ''), COALESCE(p.merchant_key, ''), COALESCE(p.note, ''),
		  COALESCE(r.body_redacted, '')
		FROM txn_proposal p LEFT JOIN raw_event r ON r.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.id = ANY($2)`, hh, ids)
	if err != nil {
		return nil, err
	}
	type pr struct {
		id                   int64
		cp, mkey, note, body string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pr, error) {
		var x pr
		err := r.Scan(&x.id, &x.cp, &x.mkey, &x.note, &x.body)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	var ledgerCache []Person
	loaded := false
	for _, x := range list {
		person := PersonName(x.cp, x.mkey)
		if person == "" {
			continue
		}
		skip, err := notAPerson(ctx, q, hh, person, x.mkey)
		if err != nil {
			return nil, err
		}
		if skip {
			continue
		}
		if !loaded {
			if ledgerCache, err = List(ctx, q, hh, member, ""); err != nil {
				return nil, err
			}
			loaded = true
		}
		h := Hint{Person: person, Signal: Signal(x.note, x.body)}
		key := Key(person)
		for _, p := range ledgerCache {
			if p.Key == key || nameHas(p.Name, person) || nameHas(person, p.Name) {
				h.Person, h.LentPaise, h.OwePaise, h.SplitwisePaise = p.Name, p.LentPaise, p.OwePaise, p.SplitwisePaise
				h.TheyGave = lastGift(p.Events)
				break
			}
		}
		// An existing loan account for them keeps its spelling.
		h.LentKey, h.BorrowKey = LoanName(mn, h.Person, DirLent), LoanName(mn, h.Person, DirBorrowed)
		var name string
		if err := q.QueryRow(ctx, `SELECT a.name FROM loan_account l JOIN account a ON a.id = l.account_id
			WHERE l.member_id = $1 AND l.person_key = $2 AND l.direction = 'lent'`, member, Key(h.Person)).Scan(&name); err == nil {
			h.LentKey = name
		}
		if err := q.QueryRow(ctx, `SELECT a.name FROM loan_account l JOIN account a ON a.id = l.account_id
			WHERE l.member_id = $1 AND l.person_key = $2 AND l.direction = 'borrowed'`, member, Key(h.Person)).Scan(&name); err == nil {
			h.BorrowKey = name
		}
		out[x.id] = h
	}
	return out, nil
}

func lastGift(evs []Event) string {
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Kind != GiftReceived {
			continue
		}
		what := ""
		switch {
		case e.AmountPaise != nil:
			what = splitwise.Rupees(*e.AmountPaise)
		case e.Item != nil:
			what = *e.Item
		}
		if e.Occasion != nil {
			what += " at the " + *e.Occasion
		}
		if t, err := time.Parse("2006-01-02", e.On); err == nil {
			what += ", " + t.Format("Jan 2006")
		}
		return strings.TrimSpace(what)
	}
	return ""
}
