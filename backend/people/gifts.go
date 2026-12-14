package people

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// How a gift was paid (GiftInput.How).
const (
	// GiftCash: from or into the member's cash wallet; booked as its own entry, so it shows in History.
	GiftCash = "cash"
	// GiftBank: by UPI, bank or card. Linked to that payment (ProposalID), or, until the payment shows
	// up, a note that the payment takes over when it is filed as a gift (Sync).
	GiftBank = "bank"
	// GiftNone: no money moved here (a thing, or money paid by someone outside the household).
	GiftNone = "none"
)

// GiftInput is a gift the member adds: given or received, money or a thing, for an occasion, and how
// it was paid.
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
	// How: cash | bank | none. Empty is bank for money and none for a thing (apps before 0.29).
	How string `json:"how,omitempty"`
	// ProposalID: with bank, the payment it was (from GiftMatches). The caller files the payment as a
	// gift first (capture.Apply), then LinkGift puts these details on it.
	ProposalID int64 `json:"proposal_id,omitempty"`
}

type giftChecked struct {
	person, kind, item, occasion, note string
	on                                 time.Time
	amount                             *int64
}

func (in *GiftInput) check(now time.Time) (giftChecked, error) {
	var g giftChecked
	var err error
	if g.person, err = cleanPerson(in.Person); err != nil {
		return g, err
	}
	switch in.Direction {
	case "given":
		g.kind = GiftGiven
	case "received":
		g.kind = GiftReceived
	default:
		return g, fmt.Errorf("%w: direction is given or received", ErrInvalid)
	}
	g.item, g.occasion, g.note = strings.TrimSpace(in.Item), strings.TrimSpace(in.Occasion), strings.TrimSpace(in.Note)
	if in.AmountPaise < 0 || in.AmountPaise > 1e11 || (in.AmountPaise == 0 && g.item == "" && in.ProposalID == 0) {
		return g, fmt.Errorf("%w: say how much, or what the gift was", ErrInvalid)
	}
	if len(g.item) > 100 || len(g.occasion) > 100 || len(g.note) > 300 {
		return g, fmt.Errorf("%w: too long", ErrInvalid)
	}
	if in.How == "" {
		in.How = GiftNone
		if in.AmountPaise > 0 {
			in.How = GiftBank
		}
	}
	switch in.How {
	case GiftCash:
		if in.AmountPaise == 0 {
			return g, fmt.Errorf("%w: say how much cash", ErrInvalid)
		}
	case GiftBank, GiftNone:
	default:
		return g, fmt.Errorf("%w: how is cash, bank or none", ErrInvalid)
	}
	today := Today(now)
	g.on = today
	if in.On != "" {
		if g.on, err = time.Parse("2006-01-02", in.On); err != nil {
			return g, fmt.Errorf("%w: on is YYYY-MM-DD", ErrInvalid)
		}
		if in.How == GiftCash && g.on.After(today) {
			return g, fmt.Errorf("%w: that date hasn't come yet", ErrInvalid)
		}
	}
	if in.AmountPaise > 0 {
		g.amount = &in.AmountPaise
	}
	return g, nil
}

// GiftCategory is where a gift's money is filed: Expenses:Gifts when given, Income:Gifts when received.
func GiftCategory(direction string) string {
	if direction == "received" {
		return GiftsIncome
	}
	return GiftsExpense
}

// AddGift records a gift the member states. Cash moves between their cash wallet and the gift
// category as an entry of its own (the member's word, so posted, not proposed). Bank without a
// payment yet, or no money, is a note with no entry: a bank one is taken over by its payment when
// that is filed as a gift. Bank with a payment goes through LinkGift instead. by is member or agent.
func AddGift(ctx context.Context, q db.Q, hh, member int64, in GiftInput, by string, now time.Time) (Event, error) {
	g, err := in.check(now)
	if err != nil {
		return Event{}, err
	}
	if in.ProposalID != 0 {
		return Event{}, fmt.Errorf("%w: a gift paid by a payment is linked to it, not added", ErrInvalid)
	}
	how := "other"
	var entry *int64
	if in.How == GiftBank {
		how = "bank"
	}
	if in.How == GiftCash {
		how = "cash"
		id, err := postCashGift(ctx, q, hh, member, g, in.Household)
		if err != nil {
			return Event{}, err
		}
		entry = &id
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO person_money (household_id, member_id, person, person_key, kind, amount_paise, item, occasion,
		  on_date, how, entry_id, shared, note, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9, $10, $11, $12, NULLIF($13, ''), $14) RETURNING id`,
		hh, member, g.person, Key(g.person), g.kind, g.amount, g.item, g.occasion, g.on, how, entry, in.Household, g.note, by).Scan(&id)
	if err != nil {
		return Event{}, err
	}
	return getEvent(ctx, q, id)
}

// postCashGift books cash out of (given) or into (received) the member's wallet against the gift
// category, with the three facts of a spend when given.
func postCashGift(ctx context.Context, q db.Q, hh, member int64, g giftChecked, household bool) (int64, error) {
	reg, err := floats.Wallet(ctx, q, hh, member)
	if err != nil {
		return 0, err
	}
	var wallet int64
	if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg).Scan(&wallet); err != nil {
		return 0, err
	}
	given := g.kind == GiftGiven
	catName, catKind := GiftsExpense, "expense"
	if !given {
		catName, catKind = GiftsIncome, "income"
	}
	cat, err := ledger.EnsureAccount(ctx, q, hh, catName, catKind, nil)
	if err != nil {
		return 0, err
	}
	amt := *g.amount
	narr := "Gift to " + g.person
	toCat := amt
	if !given {
		narr, toCat = "Gift from "+g.person, -amt
	}
	if g.occasion != "" {
		narr += " (" + g.occasion + ")"
	} else if g.item != "" {
		narr += " (" + g.item + ")"
	}
	entry, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: g.on, Narration: narr + ", cash", CreatedBy: "user",
		Postings: []ledger.Posting{{AccountID: cat, Paise: toCat}, {AccountID: wallet, Paise: -toCat}}})
	if err != nil {
		return 0, err
	}
	if given {
		f := attrib.Facts{SpentBy: &member, SpentFor: "member", SpentForMember: &member, Inferred: map[string]string{"spent_for": attrib.Asked}}
		if household {
			f.SpentFor, f.SpentForMember = "family", nil
		}
		if err := attrib.Record(ctx, q, hh, entry, reg, f, nil, true); err != nil {
			return 0, err
		}
	}
	return entry, nil
}

// LinkGift puts what the member said about a gift (person, item, occasion, note, household) on the
// people-ledger row of a payment the caller has just filed as a gift. The payment's own amount and
// date stand.
func LinkGift(ctx context.Context, q db.Q, hh, member int64, in GiftInput, now time.Time) (Event, error) {
	if in.How == "" {
		in.How = GiftBank
	}
	if in.How != GiftBank || in.ProposalID == 0 {
		return Event{}, fmt.Errorf("%w: pick the payment it was", ErrInvalid)
	}
	g, err := in.check(now)
	if err != nil {
		return Event{}, err
	}
	var id int64
	err = q.QueryRow(ctx, `UPDATE person_money SET person = $3, person_key = $4, item = COALESCE(NULLIF($5, ''), item),
		  occasion = COALESCE(NULLIF($6, ''), occasion), note = COALESCE(NULLIF($7, ''), note), shared = shared OR $8
		WHERE proposal_id = $1 AND household_id = $2 AND member_id = $9 AND kind = $10 RETURNING id`,
		in.ProposalID, hh, g.person, Key(g.person), g.item, g.occasion, g.note, in.Household, member, g.kind).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, fmt.Errorf("%w: that payment isn't filed as a gift %s", ErrInvalid, map[string]string{"given": "given", "received": "received"}[in.Direction])
	}
	if err != nil {
		return Event{}, err
	}
	return getEvent(ctx, q, id)
}

// GiftMatch is a payment that may be the gift the member is adding.
type GiftMatch struct {
	ProposalID   int64   `json:"proposal_id"`
	AmountPaise  int64   `json:"amount_paise"`
	On           string  `json:"on"`
	Counterparty *string `json:"counterparty,omitempty"`
	Account      *string `json:"account,omitempty"`
	// Category: where it is filed now (empty while it waits for an answer).
	Category *string `json:"category,omitempty"`
	// SamePerson: the payee or payer looks like the person named.
	SamePerson bool `json:"same_person"`
}

// GiftMatches lists the member's payments that may be a gift: the right way (out for given, in for
// received), the same amount when one is said, within 15 days of the date, not already a loan or
// another gift, the person's own first, then the nearest in time. At most 5.
func GiftMatches(ctx context.Context, q db.Q, hh, member int64, direction string, amountPaise int64, on, person string, now time.Time) ([]GiftMatch, error) {
	dir := "debit"
	switch direction {
	case "given":
	case "received":
		dir = "credit"
	default:
		return nil, fmt.Errorf("%w: direction is given or received", ErrInvalid)
	}
	day := Today(now)
	if on != "" {
		var err error
		if day, err = time.Parse("2006-01-02", on); err != nil {
			return nil, fmt.Errorf("%w: on is YYYY-MM-DD", ErrInvalid)
		}
	}
	rows, err := q.Query(ctx, `SELECT p.id, p.amount_paise, to_char(p.occurred_on, 'YYYY-MM-DD'), p.counterparty,
		  COALESCE(r.nickname, NULLIF(concat_ws(' ', r.institution, r.last4), '')), a.name,
		  COALESCE(p.counterparty, '') || ' ' || COALESCE(p.merchant_key, '')
		FROM txn_proposal p
		LEFT JOIN account_registry r ON r.id = p.registry_id
		LEFT JOIN account a ON a.id = p.category_account_id
		WHERE p.household_id = $1 AND p.member_id = $2 AND p.direction = $3 AND p.status <> 'rejected'
		  AND ($4 = 0 OR p.amount_paise = $4) AND p.occurred_on BETWEEN $5::date - 15 AND $5::date + 15
		  AND NOT EXISTS (SELECT 1 FROM person_money m WHERE m.proposal_id = p.id
		      AND (m.kind NOT LIKE 'gift%' OR m.item IS NOT NULL OR m.occasion IS NOT NULL))
		  AND (a.name IS NULL OR a.name NOT LIKE 'Assets:Loans:%' AND a.name NOT LIKE 'Liabilities:Loans:%')
		ORDER BY abs(p.occurred_on - $5::date), p.id DESC LIMIT 40`, hh, member, dir, amountPaise, day)
	if err != nil {
		return nil, err
	}
	type row struct {
		m    GiftMatch
		said string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.m.ProposalID, &x.m.AmountPaise, &x.m.On, &x.m.Counterparty, &x.m.Account, &x.m.Category, &x.said)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	var same, other []GiftMatch
	for _, x := range list {
		if strings.TrimSpace(person) != "" && looksLike(x.said, person) {
			x.m.SamePerson = true
			same = append(same, x.m)
		} else {
			other = append(other, x.m)
		}
	}
	out := append(same, other...)
	if len(out) > 5 {
		out = out[:5]
	}
	return out, nil
}

// looksLike: a payee's name or UPI ID shares a word of three letters or more with the name said.
func looksLike(payee, person string) bool {
	p := strings.ToLower(payee)
	for _, w := range strings.Fields(strings.ToLower(person)) {
		w = strings.Trim(w, ".,'")
		if len(w) >= 3 && strings.Contains(p, w) {
			return true
		}
	}
	return false
}

// DeleteGift removes a gift the member added by hand: a note goes; a cash gift's entry is reversed
// first, so the wallet gets the money back. A gift that is a filed payment is changed by refiling it.
func DeleteGift(ctx context.Context, q db.Q, hh, member, id int64) error {
	var entry *int64
	var how string
	err := q.QueryRow(ctx, `SELECT entry_id, how FROM person_money WHERE id = $1 AND household_id = $2 AND member_id = $3
		AND kind LIKE 'gift%' AND proposal_id IS NULL AND created_by <> 'source' FOR UPDATE`, id, hh, member).Scan(&entry, &how)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if entry != nil {
		if how != "cash" {
			return ErrNotFound
		}
		if _, err := ledger.Reverse(ctx, q, hh, *entry, "Gift deleted", "user"); err != nil {
			return err
		}
	}
	_, err = q.Exec(ctx, `DELETE FROM person_money WHERE id = $1`, id)
	return err
}

// adoptNote: a payment just filed as a gift takes over a bank gift the member noted before it showed
// up (same member, way and amount, within 15 days, the same person when both are known). The note's
// person, item, occasion and household flag move onto the payment's row, and the note goes.
func adoptNote(ctx context.Context, q db.Q, pid int64) error {
	_, err := q.Exec(ctx, `WITH src AS (SELECT * FROM person_money WHERE proposal_id = $1 AND kind LIKE 'gift%'),
		n AS (SELECT m.* FROM person_money m, src
		  WHERE m.member_id = src.member_id AND m.kind = src.kind AND m.amount_paise = src.amount_paise
		    AND m.proposal_id IS NULL AND m.entry_id IS NULL AND m.how = 'bank'
		    AND abs(m.on_date - src.on_date) <= 15
		    AND (src.person_key IS NULL OR m.person_key IS NULL OR m.person_key = src.person_key)
		  ORDER BY abs(m.on_date - src.on_date), m.id LIMIT 1),
		up AS (UPDATE person_money p SET person = COALESCE(n.person, p.person), person_key = COALESCE(n.person_key, p.person_key),
		    item = COALESCE(p.item, n.item), occasion = COALESCE(n.occasion, p.occasion), note = COALESCE(p.note, n.note),
		    shared = p.shared OR n.shared
		  FROM n WHERE p.proposal_id = $1 RETURNING n.id)
		DELETE FROM person_money WHERE id IN (SELECT id FROM up)`, pid)
	return err
}

// GiftConfirmCard opens a gift_confirm card: a cash gift the agent heard about, booked only when the
// member taps it (the money lane). The card's payload is the GiftInput.
func GiftConfirmCard(ctx context.Context, q db.Q, hh, member int64, in GiftInput, now time.Time) (int64, error) {
	in.How = GiftCash
	g, err := in.check(now)
	if err != nil {
		return 0, err
	}
	in.Person = g.person
	title := "You gave " + g.person + " " + splitwise.Rupees(in.AmountPaise) + " in cash"
	if g.kind == GiftReceived {
		title = g.person + " gave you " + splitwise.Rupees(in.AmountPaise) + " in cash"
	}
	if g.occasion != "" {
		title += " (" + g.occasion + ")"
	}
	key := fmt.Sprintf("gift_confirm:%d:%s:%s:%d:%s", member, Key(g.person), in.Direction, in.AmountPaise, g.on.Format("2006-01-02"))
	if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "gift_confirm", DedupeKey: key,
		Title: title + "?", Payload: in}); err != nil {
		return 0, err
	}
	var id int64
	err = q.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2`, hh, key).Scan(&id)
	return id, err
}

// giftConfirmed books the cash gift on a gift_confirm card the member tapped.
func giftConfirmed(ctx context.Context, q db.Q, hh, member int64, payload []byte, now time.Time) (Event, error) {
	var in GiftInput
	if err := json.Unmarshal(payload, &in); err != nil {
		return Event{}, err
	}
	in.How = GiftCash
	return AddGift(ctx, q, hh, member, in, "agent", now)
}
