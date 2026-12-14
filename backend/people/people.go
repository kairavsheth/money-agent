// Package people keeps the people ledger (spec, N1): money lent to and borrowed from people outside
// the household, repayments, loans let go, and gifts given and received (who gave what at which
// occasion, so the household knows what to give back).
//
// Found from the sources first. A payment to or from a person is filed like any other payment, and
// its card offers "Lent to Ravi", "Ravi paid back", "Gift to Ravi" when they are likely (an open
// loan with that person, loan or gift words in the payment's text, the payee's history). Filing it
// to a loan account (Assets:Loans:<member>:<person> or Liabilities:Loans:<member>:<person>) or a
// gift category is what records it here (Sync). Splitwise debts stay in Splitwise's person accounts
// and are shown beside the loans, never copied into them.
//
// Money behind the gate: a loan's money moves only through a filed payment, the member's own tap
// (cash, an earlier loan, letting a loan go) or the member's own words. A gift with no money in the
// books (an envelope at a wedding, a present that was a thing) is a note, not money.
package people

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/contacts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid")
)

// Kinds of person_money rows.
const (
	Lent          = "lent"
	Borrowed      = "borrowed"
	RepaidToMe    = "repaid_to_me"
	RepaidByMe    = "repaid_by_me"
	Forgiven      = "forgiven"
	GiftGiven     = "gift_given"
	GiftReceived  = "gift_received"
	DirLent       = "lent"
	DirBorrowed   = "borrowed"
	GiftsExpense  = "Expenses:Gifts"
	GiftsIncome   = "Income:Gifts"
	lentPrefix    = "Assets:Loans:"
	borrowPrefix  = "Liabilities:Loans:"
	maxPersonName = 80
)

// LoanName is the ledger account for money the member lent to (dir lent) or borrowed from (dir
// borrowed) person.
func LoanName(memberName, person, dir string) string {
	p := lentPrefix
	if dir == DirBorrowed {
		p = borrowPrefix
	}
	return p + ledger.Component(memberName) + ":" + ledger.Component(person)
}

var loanName = regexp.MustCompile(`^(Assets|Liabilities):Loans:([A-Z0-9][A-Za-z0-9-]*):([A-Z0-9][A-Za-z0-9-]*)$`)

// ParseLoanName splits a loan account name: its direction, member component and person component.
func ParseLoanName(name string) (dir, member, person string, ok bool) {
	m := loanName.FindStringSubmatch(name)
	if m == nil {
		return "", "", "", false
	}
	dir = DirLent
	if m[1] == "Liabilities" {
		dir = DirBorrowed
	}
	return dir, m[2], m[3], true
}

// IsLoan reports whether a category name is a loan account.
func IsLoan(name string) bool { _, _, _, ok := ParseLoanName(name); return ok }

// IsGift reports whether a category is a gift given or received.
func IsGift(name string) bool {
	return name == GiftsExpense || name == GiftsIncome || strings.HasPrefix(name, GiftsExpense+":") || strings.HasPrefix(name, GiftsIncome+":")
}

// Key is how people are compared: contacts.NameKey.
func Key(person string) string { return contacts.NameKey(person) }

func memberName(ctx context.Context, q db.Q, hh, member int64) (string, error) {
	var name string
	err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: member %d is not in this household", ErrInvalid, member)
	}
	return name, err
}

func cleanPerson(p string) (string, error) {
	p = strings.Join(strings.Fields(p), " ")
	if p == "" || Key(p) == "" {
		return "", fmt.Errorf("%w: name the person", ErrInvalid)
	}
	if len([]rune(p)) > maxPersonName {
		return "", fmt.Errorf("%w: a name is at most %d characters", ErrInvalid, maxPersonName)
	}
	return p, nil
}

// EnsureLoanAccount returns the loan account for member and person (created, with its owner and
// the person it is about, on first use).
func EnsureLoanAccount(ctx context.Context, q db.Q, hh, member int64, person, dir string) (int64, string, error) {
	person, err := cleanPerson(person)
	if err != nil {
		return 0, "", err
	}
	if dir != DirLent && dir != DirBorrowed {
		return 0, "", fmt.Errorf("%w: lent or borrowed", ErrInvalid)
	}
	key := Key(person)
	var id int64
	var name string
	err = q.QueryRow(ctx, `SELECT l.account_id, a.name FROM loan_account l JOIN account a ON a.id = l.account_id
		WHERE l.member_id = $1 AND l.person_key = $2 AND l.direction = $3`, member, key, dir).Scan(&id, &name)
	if err == nil {
		return id, name, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, "", err
	}
	mn, err := memberName(ctx, q, hh, member)
	if err != nil {
		return 0, "", err
	}
	name = LoanName(mn, person, dir)
	kind := "asset"
	if dir == DirBorrowed {
		kind = "liability"
	}
	if id, err = ledger.EnsureAccount(ctx, q, hh, name, kind, &member); err != nil {
		return 0, "", err
	}
	var contact *int64
	_ = q.QueryRow(ctx, `SELECT id FROM contact WHERE household_id = $1 AND member_id = $2 AND lower(name) = lower($3)
		ORDER BY id LIMIT 1`, hh, member, person).Scan(&contact)
	_, err = q.Exec(ctx, `INSERT INTO loan_account (account_id, household_id, member_id, person, person_key, direction, contact_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`, id, hh, member, person, key, dir, contact)
	return id, name, err
}

// AccountForCategory: a loan category a member picked on a card, created when needed. The name's
// member part must be the member's own; the person comes from the payment (when it names the same
// person) or from the name itself.
func AccountForCategory(ctx context.Context, q db.Q, hh, member int64, name, counterparty string) (int64, error) {
	dir, mpart, ppart, ok := ParseLoanName(name)
	if !ok {
		return 0, fmt.Errorf("%w: %q is not a loan account", ErrInvalid, name)
	}
	mn, err := memberName(ctx, q, hh, member)
	if err != nil {
		return 0, err
	}
	if ledger.Component(mn) != mpart {
		return 0, fmt.Errorf("%w: a loan account must be your own", ErrInvalid)
	}
	var id int64
	err = q.QueryRow(ctx, `SELECT l.account_id FROM loan_account l JOIN account a ON a.id = l.account_id
		WHERE l.member_id = $1 AND a.name = $2`, member, name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	person := strings.ReplaceAll(ppart, "-", " ")
	if cp := PersonName(counterparty, ""); cp != "" && ledger.Component(cp) == ppart {
		person = cp
	}
	id, got, err := EnsureLoanAccount(ctx, q, hh, member, person, dir)
	if err == nil && got != name {
		// Someone with the same name key under another spelling: that account is the one.
		return id, nil
	}
	return id, err
}

// Sync records (or drops) the people-ledger row of a payment from where it is filed now: a loan
// account makes a loan or repayment, a gift category a gift; anything else, or a payment left out,
// none. Idempotent; called whenever a payment is filed or changed.
func Sync(ctx context.Context, q db.Q, pid int64) error {
	var (
		hh                int64
		member            *int64
		status, direction string
		amount            int64
		on                time.Time
		entry             *int64
		catID             *int64
		cat, cp, mkey     *string
		note, spentFor    *string
		ctxName           *string
	)
	err := q.QueryRow(ctx, `SELECT p.household_id, p.member_id, p.status, p.direction, p.amount_paise, p.occurred_on, p.entry_id,
		  p.category_account_id, a.name, p.counterparty, p.merchant_key, p.note, p.spent_for,
		  (SELECT c.name FROM txn_context t JOIN context c ON c.id = t.context_id WHERE t.entry_id = p.entry_id)
		FROM txn_proposal p LEFT JOIN account a ON a.id = p.category_account_id WHERE p.id = $1`, pid).
		Scan(&hh, &member, &status, &direction, &amount, &on, &entry, &catID, &cat, &cp, &mkey, &note, &spentFor, &ctxName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	drop := func() error {
		_, err := q.Exec(ctx, `DELETE FROM person_money WHERE proposal_id = $1 AND created_by = 'source'`, pid)
		return err
	}
	filed := status == "confirmed" || status == "edited" || status == "auto_posted"
	if !filed || cat == nil || entry == nil || member == nil {
		return drop()
	}
	var kind, person, key string
	var contact *int64
	shared := false
	var occasion *string
	switch {
	case IsLoan(*cat):
		var dir string
		err := q.QueryRow(ctx, `SELECT direction, person, person_key, contact_id FROM loan_account WHERE account_id = $1`, *catID).
			Scan(&dir, &person, &key, &contact)
		if errors.Is(err, pgx.ErrNoRows) {
			return drop()
		}
		if err != nil {
			return err
		}
		switch {
		case dir == DirLent && direction == "debit":
			kind = Lent
		case dir == DirLent:
			kind = RepaidToMe
		case direction == "credit":
			kind = Borrowed
		default:
			kind = RepaidByMe
		}
	case IsGift(*cat):
		kind = GiftGiven
		if direction == "credit" {
			kind = GiftReceived
		}
		if cp != nil {
			person = PersonName(*cp, deref(mkey))
		}
		if person != "" {
			key = Key(person)
		}
		shared = spentFor != nil && *spentFor == "family"
		occasion = OccasionOf(deref(note))
		if occasion == nil && ctxName != nil {
			occasion = ctxName
		}
	default:
		return drop()
	}
	var personArg, keyArg *string
	if person != "" {
		personArg, keyArg = &person, &key
	}
	_, err = q.Exec(ctx, `INSERT INTO person_money (household_id, member_id, person, person_key, contact_id, kind, amount_paise,
		  occasion, on_date, how, proposal_id, entry_id, shared, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'bank', $10, $11, $12, 'source')
		ON CONFLICT (proposal_id) DO UPDATE SET kind = EXCLUDED.kind, amount_paise = EXCLUDED.amount_paise,
		  person = COALESCE(person_money.person, EXCLUDED.person), person_key = COALESCE(person_money.person_key, EXCLUDED.person_key),
		  contact_id = EXCLUDED.contact_id, entry_id = EXCLUDED.entry_id, shared = EXCLUDED.shared,
		  occasion = COALESCE(person_money.occasion, EXCLUDED.occasion), on_date = EXCLUDED.on_date`,
		hh, *member, personArg, keyArg, contact, kind, amount, occasion, on, pid, *entry, shared)
	if err != nil {
		return err
	}
	if kind == Lent || kind == Borrowed {
		return scheduleNudge(ctx, q, hh, *member, key, loanDir(kind), on)
	}
	return adoptNote(ctx, q, pid)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func loanDir(kind string) string {
	if kind == Borrowed || kind == RepaidByMe {
		return DirBorrowed
	}
	return DirLent
}

// ReminderAfter: the first gentle reminder about an open loan, days after it was given (when no
// due date was said), and the gap between reminders after that.
const ReminderAfter = 30

// scheduleNudge sets the first reminder for a person's loan, unless one is already scheduled.
func scheduleNudge(ctx context.Context, q db.Q, hh, member int64, key, dir string, on time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO loan_nudge (household_id, member_id, person_key, direction, next_on)
		VALUES ($1, $2, $3, $4, $5::date + $6::int) ON CONFLICT DO NOTHING`, hh, member, key, dir, on, ReminderAfter)
	return err
}

var occasionWords = regexp.MustCompile(`(?i)\b(wedding|marriage|shaadi|engagement|sagai|birthday|bday|anniversary|diwali|rakhi|raksha ?bandhan|holi|eid|christmas|new year|housewarming|griha ?pravesh|baby shower|naming|mundan|graduation|farewell|retirement|festival)\b`)

// OccasionOf picks the occasion a note names ("for Priya's wedding" → "wedding").
func OccasionOf(note string) *string {
	m := occasionWords.FindString(note)
	if m == "" {
		return nil
	}
	m = strings.ToLower(m)
	switch m {
	case "bday":
		m = "birthday"
	case "shaadi", "marriage":
		m = "wedding"
	}
	return &m
}

var businessWords = regexp.MustCompile(`(?i)\b(pvt|ltd|llp|limited|store|stores|mart|enterprises?|traders?|services|solutions|technologies|hospital|clinic|school|college|society|bank|insurance|finance|payments?|merchant|shop|restaurant|cafe|hotel|medical|pharma|agency|industries|foundation|trust|paytm|razorpay|bharatpe|phonepe|gpay|bhim|cred|billdesk|amazon|flipkart|swiggy|zomato|uber|ola|airtel|jio|vodafone|electricity|gas|petrol|fuel|bazaar|retail|online|india)\b`)

// LooksLikeBusiness: a payee name or UPI ID that is a shop, a company or a payment gateway.
func LooksLikeBusiness(name, key string) bool {
	if businessWords.MatchString(name) {
		return true
	}
	v := strings.TrimPrefix(key, "vpa:")
	local := v
	if i := strings.Index(v, "@"); i >= 0 {
		local = v[:i]
	}
	return strings.HasPrefix(local, "q") && len(local) > 8 && strings.Trim(local[1:], "0123456789") == "" ||
		strings.Contains(local, "paytmqr") || strings.Contains(local, "bharatpe") ||
		businessWords.MatchString(strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(local))
}

// PersonName is a person's name from a payment's payee ("RAVI KUMAR" → "Ravi Kumar"; a bare UPI ID
// gives its handle's words); "" when the payee is a business or has no name to go by.
func PersonName(cp, key string) string {
	n := strings.TrimSpace(cp)
	if LooksLikeBusiness(n, key) {
		return ""
	}
	if n == "" || strings.Contains(n, "@") {
		n = strings.TrimPrefix(key, "vpa:")
		if n == "" {
			n = cp
		}
		if i := strings.Index(n, "@"); i >= 0 {
			n = n[:i]
		}
		n = strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
				return ' '
			}
			return r
		}, n)
	}
	words := strings.Fields(strings.ToLower(n))
	var keep []string
	for _, w := range words {
		if len(w) < 2 && len(words) > 1 {
			continue // initials in "RAVI K"
		}
		keep = append(keep, strings.ToUpper(w[:1])+w[1:])
	}
	if len(keep) == 0 || len(keep) > 4 {
		return ""
	}
	out := strings.Join(keep, " ")
	if len([]rune(out)) > maxPersonName {
		return ""
	}
	return out
}

// Event is one row of the people ledger.
type Event struct {
	ID          int64   `json:"id"`
	MemberID    int64   `json:"member_id"`
	Person      string  `json:"person"`
	Kind        string  `json:"kind"`
	AmountPaise *int64  `json:"amount_paise,omitempty"`
	Item        *string `json:"item,omitempty"`
	Occasion    *string `json:"occasion,omitempty"`
	On          string  `json:"on"`
	DueOn       *string `json:"due_on,omitempty"`
	How         string  `json:"how"`
	ProposalID  *int64  `json:"proposal_id,omitempty"`
	EntryID     *int64  `json:"entry_id,omitempty"`
	Shared      bool    `json:"shared,omitempty"`
	Note        *string `json:"note,omitempty"`
	By          string  `json:"by"`

	key string
}

// Person is everything with one person, from the member's side.
type Person struct {
	Name string `json:"name"`
	Key  string `json:"key"`
	// LentPaise: what they still owe the member from loans; OwePaise: what the member still owes them.
	LentPaise int64   `json:"lent_paise"`
	OwePaise  int64   `json:"owe_paise"`
	LentSince *string `json:"lent_since,omitempty"` // the oldest loan not yet paid back
	OweSince  *string `json:"owe_since,omitempty"`
	// SplitwisePaise: their Splitwise balance with the member (+ they owe), kept apart from loans.
	SplitwisePaise int64 `json:"splitwise_paise"`
	// Gifts given to them and received from them (with no amount for things).
	GaveThemPaise int64   `json:"gave_them_paise"`
	TheyGavePaise int64   `json:"they_gave_paise"`
	Events        []Event `json:"events"`
	// VPA: a UPI ID of theirs on the member's contacts, to pay them back.
	VPA  string `json:"vpa,omitempty"`
	Last string `json:"last"`
}

// List is the member's people ledger: their own loans and gifts and the household's shared gifts,
// with Splitwise balances by the same name. q must run as the member (row-level security) or the
// owner role; member filters either way. person, when set, keeps only that person.
func List(ctx context.Context, q db.Q, hh, member int64, person string) ([]Person, error) {
	rows, err := q.Query(ctx, `SELECT id, member_id, COALESCE(person, ''), COALESCE(person_key, ''), kind, amount_paise, item, occasion,
		  to_char(on_date, 'YYYY-MM-DD'), to_char(due_on, 'YYYY-MM-DD'), how, proposal_id, entry_id, shared, note, created_by
		FROM person_money WHERE household_id = $1 AND (member_id = $2 OR shared)
		ORDER BY on_date, id`, hh, member)
	if err != nil {
		return nil, err
	}
	evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		err := r.Scan(&e.ID, &e.MemberID, &e.Person, &e.key, &e.Kind, &e.AmountPaise, &e.Item, &e.Occasion, &e.On, &e.DueOn,
			&e.How, &e.ProposalID, &e.EntryID, &e.Shared, &e.Note, &e.By)
		return e, err
	})
	if err != nil {
		return nil, err
	}
	want := ""
	if person != "" {
		want = Key(person)
	}
	byKey := map[string]*Person{}
	var order []string
	get := func(key, name string) *Person {
		p := byKey[key]
		if p == nil {
			p = &Person{Name: name, Key: key, Events: []Event{}}
			byKey[key] = p
			order = append(order, key)
		}
		return p
	}
	type open struct {
		on  string
		amt int64
	}
	lentQ, oweQ := map[string][]open{}, map[string][]open{}
	pay := func(qs []open, amt int64) []open {
		for amt > 0 && len(qs) > 0 {
			if qs[0].amt <= amt {
				amt -= qs[0].amt
				qs = qs[1:]
			} else {
				qs[0].amt -= amt
				amt = 0
			}
		}
		return qs
	}
	for _, e := range evs {
		key := e.key
		if key == "" {
			key = "?"
		}
		if want != "" && key != want && !nameHas(e.Person, person) {
			continue
		}
		name := e.Person
		if name == "" {
			name = "Someone"
		}
		p := get(key, name)
		p.Events = append(p.Events, e)
		p.Last = e.On
		var amt int64
		if e.AmountPaise != nil {
			amt = *e.AmountPaise
		}
		if e.MemberID != member && !strings.HasPrefix(e.Kind, "gift") {
			continue
		}
		switch e.Kind {
		case Lent:
			p.LentPaise += amt
			lentQ[key] = append(lentQ[key], open{e.On, amt})
		case RepaidToMe, Forgiven:
			p.LentPaise -= amt
			lentQ[key] = pay(lentQ[key], amt)
		case Borrowed:
			p.OwePaise += amt
			oweQ[key] = append(oweQ[key], open{e.On, amt})
		case RepaidByMe:
			p.OwePaise -= amt
			oweQ[key] = pay(oweQ[key], amt)
		case GiftGiven:
			p.GaveThemPaise += amt
		case GiftReceived:
			p.TheyGavePaise += amt
		}
	}
	for k, qs := range lentQ {
		if len(qs) > 0 && byKey[k].LentPaise > 0 {
			s := qs[0].on
			byKey[k].LentSince = &s
		}
	}
	for k, qs := range oweQ {
		if len(qs) > 0 && byKey[k].OwePaise > 0 {
			s := qs[0].on
			byKey[k].OweSince = &s
		}
	}
	// Splitwise balances by the same name, beside the loans.
	srows, err := q.Query(ctx, `SELECT sp.name, COALESCE(SUM(p.amount_paise), 0)::bigint FROM splitwise_person sp
		LEFT JOIN posting p ON p.account_id = sp.account_id WHERE sp.household_id = $1 AND sp.member_id = $2 GROUP BY sp.id, sp.name`, hh, member)
	if err != nil {
		return nil, err
	}
	var sname string
	var sbal int64
	if _, err := pgx.ForEachRow(srows, []any{&sname, &sbal}, func() error {
		if p := byKey[Key(sname)]; p != nil {
			p.SplitwisePaise += sbal
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// A UPI ID to pay them back: a confirmed one on the member's contact, else one they were paid on.
	for _, p := range byKey {
		if p.OwePaise <= 0 {
			continue
		}
		p.VPA, err = VPAOf(ctx, q, hh, member, p.Name)
		if err != nil {
			return nil, err
		}
	}
	out := make([]Person, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	// Open loans first (largest first), then the most recent.
	sort.SliceStable(out, func(i, j int) bool {
		oi, oj := out[i].LentPaise+out[i].OwePaise, out[j].LentPaise+out[j].OwePaise
		if oi != oj {
			return oi > oj
		}
		return out[i].Last > out[j].Last
	})
	return out, nil
}

func nameHas(name, said string) bool {
	n, s := Key(name), Key(said)
	if n == "" || s == "" {
		return false
	}
	for _, w := range strings.Fields(s) {
		if !strings.Contains(" "+n+" ", " "+w+" ") {
			return false
		}
	}
	return true
}

// VPAOf finds a UPI ID for a person: a confirmed one on the member's contact of that name, else the
// UPI ID of the last payment the member filed to a loan or gift with them.
func VPAOf(ctx context.Context, q db.Q, hh, member int64, person string) (string, error) {
	key := Key(person)
	rows, err := q.Query(ctx, `SELECT c.name, v.vpa FROM contact c JOIN contact_vpa v ON v.contact_id = c.id
		WHERE c.household_id = $1 AND c.member_id = $2 AND v.confirmed ORDER BY v.id DESC`, hh, member)
	if err != nil {
		return "", err
	}
	var name, vpa, found string
	if _, err := pgx.ForEachRow(rows, []any{&name, &vpa}, func() error {
		if found == "" && Key(name) == key {
			found = vpa
		}
		return nil
	}); err != nil || found != "" {
		return found, err
	}
	err = q.QueryRow(ctx, `SELECT substr(p.merchant_key, 5) FROM person_money m JOIN txn_proposal p ON p.id = m.proposal_id
		WHERE m.household_id = $1 AND m.member_id = $2 AND m.person_key = $3 AND p.merchant_key LIKE 'vpa:%'
		ORDER BY m.on_date DESC, m.id DESC LIMIT 1`, hh, member, key).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return found, err
}

// Balance is one person's open loans with the member.
func Balance(ctx context.Context, q db.Q, hh, member int64, person string) (Person, error) {
	list, err := List(ctx, q, hh, member, person)
	if err != nil {
		return Person{}, err
	}
	key := Key(person)
	for _, p := range list {
		if p.Key == key {
			return p, nil
		}
	}
	if len(list) == 1 {
		return list[0], nil
	}
	return Person{Name: person, Key: key, Events: []Event{}}, nil
}
