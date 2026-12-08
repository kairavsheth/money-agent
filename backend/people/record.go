package people

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// LoanInput is a loan or repayment the member states themselves: cash ("lent Ravi 2,000 cash"), or
// one from before the household used the app ("Ravi owes me 10,000 from March").
type LoanInput struct {
	Person string `json:"person"`
	// Kind: lent | borrowed | repaid_to_me | repaid_by_me.
	Kind        string `json:"kind"`
	AmountPaise int64  `json:"amount_paise"`
	// How: cash (from or into the member's cash wallet) or earlier (against opening balances).
	How   string `json:"how"`
	On    string `json:"on,omitempty"` // YYYY-MM-DD, default today
	DueOn string `json:"due_on,omitempty"`
	Note  string `json:"note,omitempty"`
}

func (in *LoanInput) check(now time.Time) (time.Time, *time.Time, error) {
	var err error
	if in.Person, err = cleanPerson(in.Person); err != nil {
		return time.Time{}, nil, err
	}
	switch in.Kind {
	case Lent, Borrowed, RepaidToMe, RepaidByMe:
	default:
		return time.Time{}, nil, fmt.Errorf("%w: kind is lent, borrowed, repaid_to_me or repaid_by_me", ErrInvalid)
	}
	if in.AmountPaise <= 0 || in.AmountPaise > 1e11 {
		return time.Time{}, nil, fmt.Errorf("%w: amount must be more than zero", ErrInvalid)
	}
	if in.How != "cash" && in.How != "earlier" {
		return time.Time{}, nil, fmt.Errorf("%w: how is cash or earlier", ErrInvalid)
	}
	if in.How == "earlier" && (in.Kind == RepaidToMe || in.Kind == RepaidByMe) {
		return time.Time{}, nil, fmt.Errorf("%w: an earlier loan is lent or borrowed; a repayment is cash or comes from the bank", ErrInvalid)
	}
	if len(in.Note) > 300 {
		return time.Time{}, nil, fmt.Errorf("%w: a note is at most 300 characters", ErrInvalid)
	}
	today := Today(now)
	on := today
	if in.On != "" {
		if on, err = time.Parse("2006-01-02", in.On); err != nil {
			return on, nil, fmt.Errorf("%w: on is YYYY-MM-DD", ErrInvalid)
		}
		if on.After(today) {
			return on, nil, fmt.Errorf("%w: that date hasn't come yet", ErrInvalid)
		}
	}
	var due *time.Time
	if in.DueOn != "" {
		d, err := time.Parse("2006-01-02", in.DueOn)
		if err != nil {
			return on, nil, fmt.Errorf("%w: due_on is YYYY-MM-DD", ErrInvalid)
		}
		due = &d
	}
	return on, due, nil
}

// Today is the household's calendar day (UTC midnight of the IST date).
func Today(now time.Time) time.Time {
	y, m, d := now.In(IST).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// RecordLoan books a loan or repayment the member stated: cash moves between their cash wallet and
// the person's loan account; an earlier loan opens the loan account against opening balances. It is
// the member's own word (their tap or what they said), so it is posted, not proposed. by is member
// or agent (a loan the agent heard of, confirmed on the member's tap).
func RecordLoan(ctx context.Context, q db.Q, hh, member int64, in LoanInput, by string, now time.Time) (Event, error) {
	on, due, err := in.check(now)
	if err != nil {
		return Event{}, err
	}
	dir := loanDir(in.Kind)
	if in.Kind == RepaidToMe || in.Kind == RepaidByMe {
		p, err := Balance(ctx, q, hh, member, in.Person)
		if err != nil {
			return Event{}, err
		}
		open := p.LentPaise
		if dir == DirBorrowed {
			open = p.OwePaise
		}
		if open <= 0 {
			return Event{}, fmt.Errorf("%w: there's no open loan with %s", ErrInvalid, in.Person)
		}
		if in.AmountPaise > open {
			return Event{}, fmt.Errorf("%w: only %s is open with %s", ErrInvalid, splitwise.Rupees(open), in.Person)
		}
		in.Person = p.Name
	}
	loanAcc, _, err := EnsureLoanAccount(ctx, q, hh, member, in.Person, dir)
	if err != nil {
		return Event{}, err
	}
	var person, key string
	if err := q.QueryRow(ctx, `SELECT person, person_key FROM loan_account WHERE account_id = $1`, loanAcc).Scan(&person, &key); err != nil {
		return Event{}, err
	}
	var other int64
	if in.How == "cash" {
		reg, err := floats.Wallet(ctx, q, hh, member)
		if err != nil {
			return Event{}, err
		}
		if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg).Scan(&other); err != nil {
			return Event{}, err
		}
	} else if other, err = ledger.SystemAccount(ctx, q, hh, ledger.KeyOpeningBalances); err != nil {
		return Event{}, err
	}
	// Money into the loan account when lent or paid back to them; out of it when borrowed or paid back to me.
	toLoan := in.AmountPaise
	if in.Kind == Borrowed || in.Kind == RepaidToMe {
		toLoan = -in.AmountPaise
	}
	narr := map[string]string{Lent: "Lent to ", Borrowed: "Borrowed from ", RepaidToMe: "Paid back by ", RepaidByMe: "Paid back to "}[in.Kind] + person
	if in.How == "cash" {
		narr += " (cash)"
	} else {
		narr += " (from before)"
	}
	entry, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: on, Narration: narr, CreatedBy: "user",
		Postings: []ledger.Posting{{AccountID: loanAcc, Paise: toLoan}, {AccountID: other, Paise: -toLoan}}})
	if err != nil {
		return Event{}, err
	}
	var note *string
	if n := strings.TrimSpace(in.Note); n != "" {
		note = &n
	}
	var id int64
	if err := q.QueryRow(ctx, `INSERT INTO person_money (household_id, member_id, person, person_key, kind, amount_paise, on_date, due_on,
		  how, entry_id, note, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`,
		hh, member, person, key, in.Kind, in.AmountPaise, on, due, in.How, entry, note, by).Scan(&id); err != nil {
		return Event{}, err
	}
	if in.Kind == Lent || in.Kind == Borrowed {
		first := on
		if due != nil {
			first = due.AddDate(0, 0, -ReminderAfter)
		}
		if err := scheduleNudge(ctx, q, hh, member, key, dir, first); err != nil {
			return Event{}, err
		}
	} else if err := settled(ctx, q, hh, member, person, dir); err != nil {
		return Event{}, err
	}
	return getEvent(ctx, q, id)
}

// settled clears reminders and cards about a person's loans once nothing is open.
func settled(ctx context.Context, q db.Q, hh, member int64, person, dir string) error {
	p, err := Balance(ctx, q, hh, member, person)
	if err != nil {
		return err
	}
	open := p.LentPaise
	if dir == DirBorrowed {
		open = p.OwePaise
	}
	if open > 0 {
		return nil
	}
	if _, err := q.Exec(ctx, `DELETE FROM loan_nudge WHERE member_id = $1 AND person_key = $2 AND direction = $3`, member, p.Key, dir); err != nil {
		return err
	}
	return resolveCards(ctx, q, hh, member, p.Key)
}

func resolveCards(ctx context.Context, q db.Q, hh, member int64, key string) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE household_id = $1 AND member_id = $2
		AND kind IN ('loan_reminder','loan_owed') AND status = 'open' AND payload->>'person_key' = $3`, hh, member, key)
	return err
}

func getEvent(ctx context.Context, q db.Q, id int64) (Event, error) {
	var e Event
	err := q.QueryRow(ctx, `SELECT id, member_id, COALESCE(person, ''), COALESCE(person_key, ''), kind, amount_paise, item, occasion,
		  to_char(on_date, 'YYYY-MM-DD'), to_char(due_on, 'YYYY-MM-DD'), how, proposal_id, entry_id, shared, note, created_by
		FROM person_money WHERE id = $1`, id).Scan(&e.ID, &e.MemberID, &e.Person, &e.key, &e.Kind, &e.AmountPaise, &e.Item,
		&e.Occasion, &e.On, &e.DueOn, &e.How, &e.ProposalID, &e.EntryID, &e.Shared, &e.Note, &e.By)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, ErrNotFound
	}
	return e, err
}

// Forgive lets what is left of a person's loans go (all of it when amountPaise is 0): the money
// moves from their loan account to Expenses:Gifts, so it stops showing as owed.
func Forgive(ctx context.Context, q db.Q, hh, member int64, person string, amountPaise int64, now time.Time) (Event, error) {
	p, err := Balance(ctx, q, hh, member, person)
	if err != nil {
		return Event{}, err
	}
	if p.LentPaise <= 0 {
		return Event{}, fmt.Errorf("%w: %s owes you nothing", ErrInvalid, orName(p.Name, person))
	}
	if amountPaise <= 0 || amountPaise > p.LentPaise {
		amountPaise = p.LentPaise
	}
	loanAcc, _, err := EnsureLoanAccount(ctx, q, hh, member, p.Name, DirLent)
	if err != nil {
		return Event{}, err
	}
	gifts, err := ledger.EnsureAccount(ctx, q, hh, GiftsExpense, "expense", nil)
	if err != nil {
		return Event{}, err
	}
	on := Today(now)
	entry, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: on, CreatedBy: "user",
		Narration: "Let go of the loan to " + p.Name,
		Postings:  []ledger.Posting{{AccountID: loanAcc, Paise: -amountPaise}, {AccountID: gifts, Paise: amountPaise}}})
	if err != nil {
		return Event{}, err
	}
	var id int64
	if err := q.QueryRow(ctx, `INSERT INTO person_money (household_id, member_id, person, person_key, kind, amount_paise, on_date,
		  how, entry_id, created_by)
		VALUES ($1, $2, $3, $4, 'forgiven', $5, $6, 'other', $7, 'member') RETURNING id`,
		hh, member, p.Name, p.Key, amountPaise, on, entry).Scan(&id); err != nil {
		return Event{}, err
	}
	if err := settled(ctx, q, hh, member, p.Name, DirLent); err != nil {
		return Event{}, err
	}
	return getEvent(ctx, q, id)
}

func orName(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Later puts off the next reminder about a person's loan by days (30 when 0).
func Later(ctx context.Context, q db.Q, hh, member int64, person, dir string, days int, now time.Time) error {
	if days <= 0 {
		days = ReminderAfter
	}
	if dir != DirBorrowed {
		dir = DirLent
	}
	key := Key(person)
	if _, err := q.Exec(ctx, `INSERT INTO loan_nudge (household_id, member_id, person_key, direction, next_on)
		VALUES ($1, $2, $3, $4, $5::date + $6::int)
		ON CONFLICT (member_id, person_key, direction) DO UPDATE SET next_on = EXCLUDED.next_on`,
		hh, member, key, dir, Today(now), days); err != nil {
		return err
	}
	return resolveCards(ctx, q, hh, member, key)
}

// GiftInput is a gift the member notes: given or received, money or a thing, for an occasion.
type GiftInput struct {
	Person      string `json:"person"`
	Direction   string `json:"direction"` // given | received
	AmountPaise int64  `json:"amount_paise,omitempty"`
	Item        string `json:"item,omitempty"`
	Occasion    string `json:"occasion,omitempty"`
	On          string `json:"on,omitempty"`
	// Household: from or to the whole household (every member sees it), not just the member.
	Household bool   `json:"household,omitempty"`
	Note      string `json:"note,omitempty"`
}

// AddGift notes a gift with no payment behind it here (an envelope, a present). A gift paid by bank
// or card is recorded when its payment is filed as a gift. by is member or agent.
func AddGift(ctx context.Context, q db.Q, hh, member int64, in GiftInput, by string, now time.Time) (Event, error) {
	person, err := cleanPerson(in.Person)
	if err != nil {
		return Event{}, err
	}
	kind := GiftGiven
	switch in.Direction {
	case "given":
	case "received":
		kind = GiftReceived
	default:
		return Event{}, fmt.Errorf("%w: direction is given or received", ErrInvalid)
	}
	item := strings.TrimSpace(in.Item)
	if in.AmountPaise < 0 || in.AmountPaise > 1e11 || (in.AmountPaise == 0 && item == "") {
		return Event{}, fmt.Errorf("%w: say how much, or what the gift was", ErrInvalid)
	}
	if len(item) > 100 || len(in.Occasion) > 100 || len(in.Note) > 300 {
		return Event{}, fmt.Errorf("%w: too long", ErrInvalid)
	}
	on := Today(now)
	if in.On != "" {
		if on, err = time.Parse("2006-01-02", in.On); err != nil {
			return Event{}, fmt.Errorf("%w: on is YYYY-MM-DD", ErrInvalid)
		}
	}
	var amt *int64
	if in.AmountPaise > 0 {
		amt = &in.AmountPaise
	}
	occ := strings.TrimSpace(in.Occasion)
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO person_money (household_id, member_id, person, person_key, kind, amount_paise, item, occasion,
		  on_date, how, shared, note, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9, 'other', $10, NULLIF($11, ''), $12) RETURNING id`,
		hh, member, person, Key(person), kind, amt, item, occ, on, in.Household, strings.TrimSpace(in.Note), by).Scan(&id)
	if err != nil {
		return Event{}, err
	}
	return getEvent(ctx, q, id)
}

// DeleteNote removes a gift the member noted by hand (one with no money in the books). Loans and
// filed payments are changed by refiling the payment instead.
func DeleteNote(ctx context.Context, q db.Q, hh, member, id int64) error {
	tag, err := q.Exec(ctx, `DELETE FROM person_money WHERE id = $1 AND household_id = $2 AND member_id = $3
		AND entry_id IS NULL AND proposal_id IS NULL`, id, hh, member)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// ConfirmCard opens a loan_confirm card: a loan the agent heard about, recorded only when the
// member taps it (the money lane). The card's payload is the LoanInput.
func ConfirmCard(ctx context.Context, q db.Q, hh, member int64, in LoanInput, now time.Time) (int64, error) {
	if _, _, err := in.check(now); err != nil {
		return 0, err
	}
	title := map[string]string{
		Lent:       "You lent " + in.Person + " " + splitwise.Rupees(in.AmountPaise),
		Borrowed:   "You borrowed " + splitwise.Rupees(in.AmountPaise) + " from " + in.Person,
		RepaidToMe: in.Person + " paid you back " + splitwise.Rupees(in.AmountPaise),
		RepaidByMe: "You paid " + in.Person + " back " + splitwise.Rupees(in.AmountPaise),
	}[in.Kind]
	if in.How == "cash" {
		title += " in cash"
	} else {
		title += " before you used the app"
	}
	key := fmt.Sprintf("loan_confirm:%d:%s:%s:%d:%s", member, Key(in.Person), in.Kind, in.AmountPaise, in.On)
	if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "loan_confirm", DedupeKey: key,
		Title: title + "?", Payload: in}); err != nil {
		return 0, err
	}
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2`, hh, key).Scan(&id)
	return id, err
}

// Confirmed records the loan on a loan_confirm card the member tapped, and closes the card.
func Confirmed(ctx context.Context, q db.Q, hh, member, item int64, now time.Time) (Event, error) {
	var in LoanInput
	var payload []byte
	err := q.QueryRow(ctx, `SELECT payload FROM inbox_item WHERE id = $1 AND household_id = $2 AND member_id = $3
		AND kind = 'loan_confirm' AND status = 'open' FOR UPDATE`, item, hh, member).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, ErrNotFound
	}
	if err != nil {
		return Event{}, err
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return Event{}, err
	}
	e, err := RecordLoan(ctx, q, hh, member, in, "agent", now)
	if err != nil {
		return e, err
	}
	_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE id = $1`, item)
	return e, err
}
