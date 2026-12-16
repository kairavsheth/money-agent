// Package sources says where a transaction came from: every message, statement line, Splitwise
// expense and location fix that created, confirmed or enriched it, and which fact each one gave.
//
// It reads on the owner role, filtered to one household: the API checks first, as the member, that
// the entry or proposal is theirs to see (row-level security). A confirming source can come from
// another member's phone or mailbox (the same payment seen twice), and showing that it exists is
// the point; its redacted text is what the backend already holds.
package sources

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/places"
)

// Kinds, as the phone draws them (one small icon each).
const (
	SMS          = "sms"
	Notification = "notification"
	Email        = "email"
	Statement    = "statement"
	Splitwise    = "splitwise"
	Dictation    = "dictation"
	Manual       = "manual"
	Location     = "location"
	Investments  = "investments"
)

// Roles.
const (
	Created   = "created"   // the transaction was made from it
	Confirmed = "confirmed" // it reported the same payment again
	Enriched  = "enriched"  // it added a fact (a split, a place)
)

// ErrNotFound: no such entry or proposal in the household.
var ErrNotFound = errors.New("not found")

// Source is one thing the transaction was read from.
type Source struct {
	RawEventID int64     `json:"raw_event_id,omitempty"`
	Kind       string    `json:"kind"`
	Role       string    `json:"role"`
	At         time.Time `json:"at"`
	Title      string    `json:"title"`          // "SMS from VM-HDFCBK", the email's subject, the Splitwise expense
	Text       string    `json:"text,omitempty"` // redacted
	Member     string    `json:"member,omitempty"`
	// Gave: the facts this source supplied ("amount", "account", "merchant", "reference", "time",
	// "date", "split", "place", "payer").
	Gave []string `json:"gave"`
}

// Fact is one thing known about the transaction and where it came from.
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
	From  string `json:"from"` // a source kind, or "you" | "auto" | "agent" | "pattern" | "account"
}

type Posting struct {
	Account     string `json:"account"`
	AmountPaise int64  `json:"amount_paise"`
}

type Entry struct {
	ID        int64     `json:"id"`
	Date      string    `json:"date"`
	Narration string    `json:"narration"`
	CreatedBy string    `json:"created_by"`
	Postings  []Posting `json:"postings"`
}

type Place struct {
	Label string `json:"label"`
	From  string `json:"from"` // capture | nearby
}

// Detail is the transaction with its sources.
type Detail struct {
	EntryID     *int64   `json:"entry_id,omitempty"`
	ProposalID  *int64   `json:"proposal_id,omitempty"`
	Date        string   `json:"date"`
	Title       string   `json:"title"`
	AmountPaise int64    `json:"amount_paise"` // negative: spent
	Kind        string   `json:"kind"`         // spend | income | transfer
	Status      string   `json:"status"`       // posted | pending | auto_posted | confirmed | edited | rejected
	Place       *Place   `json:"place,omitempty"`
	Facts       []Fact   `json:"facts"`
	Sources     []Source `json:"sources"`
	// Links: what the agent matched this transaction with (the refund or bill it closed, the other
	// side of a transfer, the broker or fund settlement), each opening the other entry where there is one.
	Links []Link `json:"links"`
	// Entries: where the money sits now, as one entry of net lines per account (zero lines left
	// out): a payment re-filed three times shows the bank and its current category, nothing more.
	// Changes: the full trail behind it, oldest first, each entry as written (the books are
	// append-only, so every move and reversal is kept and shown here, not in the lines).
	Entries []Entry  `json:"entries"`
	Changes []Change `json:"changes"`
	// ReadOnly: another member's payment, opened to look at (the family is open); the member can't
	// change it.
	ReadOnly bool `json:"read_only,omitempty"`
}

// Change is one entry in a transaction's trail, with a plain label of what it did.
type Change struct {
	Entry
	Label string `json:"label"`
}

// Link is a match the agent made between this transaction and something else.
type Link struct {
	Kind    string `json:"kind"` // obligation | transfer | broker_funds | fund | booking
	Title   string `json:"title"`
	Detail  string `json:"detail,omitempty"`
	EntryID *int64 `json:"entry_id,omitempty"` // the other entry, to open
	By      string `json:"by,omitempty"`       // auto | you
}

// Badge is the glanceable summary: which kinds of source, and the place.
type Badge struct {
	Sources []string `json:"sources"`
	Place   string   `json:"place,omitempty"`
}

type proposal struct {
	id, rawEvent                     int64
	member                           int64
	entryID, placeID, spentBy        *int64
	regID                            *int64
	status, direction                string
	amount                           int64
	occurredOn                       string
	occurredAt                       *time.Time
	counterparty, reference, placeFr *string
	decidedBy                        *string
	attribution                      map[string]string
	spentFor                         *string
}

// ForEntry builds the detail of a posted transaction.
func ForEntry(ctx context.Context, q db.Q, hh, entryID int64) (*Detail, error) {
	group, err := entryGroup(ctx, q, hh, entryID)
	if err != nil {
		return nil, err
	}
	props, err := loadProposals(ctx, q, `p.household_id = $1 AND (p.entry_id = ANY($2) OR p.raw_event_id IN
		(SELECT raw_event_id FROM journal_entry WHERE id = ANY($2) AND raw_event_id IS NOT NULL))`, hh, group)
	if err != nil {
		return nil, err
	}
	return build(ctx, q, hh, group, props)
}

// ForProposal builds the detail of a proposal (pending or posted).
func ForProposal(ctx context.Context, q db.Q, hh, proposalID int64) (*Detail, error) {
	props, err := loadProposals(ctx, q, `p.household_id = $1 AND p.id = $2`, hh, proposalID)
	if err != nil {
		return nil, err
	}
	if len(props) == 0 {
		return nil, ErrNotFound
	}
	var group []int64
	if e := props[0].entryID; e != nil {
		if group, err = entryGroup(ctx, q, hh, *e); err != nil {
			return nil, err
		}
	}
	return build(ctx, q, hh, group, props)
}

// entryGroup: the entry and every other entry made from the same raw event (a category move, a
// Splitwise reclass), and any entry reversing one of them, as History folds them into one row.
func entryGroup(ctx context.Context, q db.Q, hh, entryID int64) ([]int64, error) {
	rows, err := q.Query(ctx, `WITH g AS (SELECT e.id FROM journal_entry e
		WHERE e.household_id = $1 AND (e.id = $2 OR e.raw_event_id = (SELECT raw_event_id FROM journal_entry WHERE id = $2 AND household_id = $1)))
		SELECT id FROM g UNION SELECT r.id FROM journal_entry r WHERE r.reverses_id IN (SELECT id FROM g) ORDER BY 1`, hh, entryID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, ErrNotFound
	}
	return ids, nil
}

func loadProposals(ctx context.Context, q db.Q, where string, args ...any) ([]proposal, error) {
	rows, err := q.Query(ctx, `SELECT p.id, p.raw_event_id, p.member_id, p.entry_id, p.place_id, p.spent_by_member_id, p.registry_id,
		p.status, p.direction, p.amount_paise, p.occurred_on::text, p.occurred_at, p.counterparty, p.reference, p.place_from,
		p.decided_by, p.attribution, p.spent_for
		FROM txn_proposal p WHERE `+where+` ORDER BY p.id`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (proposal, error) {
		var p proposal
		var attr []byte
		err := r.Scan(&p.id, &p.rawEvent, &p.member, &p.entryID, &p.placeID, &p.spentBy, &p.regID, &p.status, &p.direction,
			&p.amount, &p.occurredOn, &p.occurredAt, &p.counterparty, &p.reference, &p.placeFr, &p.decidedBy, &attr, &p.spentFor)
		if len(attr) > 0 {
			_ = json.Unmarshal(attr, &p.attribution)
		}
		return p, err
	})
}

type rawEvent struct {
	id                   int64
	source, sender, body string
	at                   time.Time
	member               string
	subject, from        *string
}

func loadEvents(ctx context.Context, q db.Q, hh int64, ids []int64) (map[int64]rawEvent, error) {
	out := map[int64]rawEvent{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT r.id, r.source, COALESCE(r.sender, ''), r.body_redacted, r.received_at,
		COALESCE(m.display_name, ''), em.subject, NULLIF(em.header_from, '')
		FROM raw_event r LEFT JOIN member m ON m.id = r.member_id LEFT JOIN email_message em ON em.raw_event_id = r.id
		WHERE r.household_id = $1 AND r.id = ANY($2)`, hh, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e rawEvent
		if err := rows.Scan(&e.id, &e.source, &e.sender, &e.body, &e.at, &e.member, &e.subject, &e.from); err != nil {
			return nil, err
		}
		out[e.id] = e
	}
	return out, rows.Err()
}

// KindOf maps a raw_event source to the kind the phone draws.
func KindOf(source string) string {
	switch source {
	case "sms":
		return SMS
	case "notification":
		return Notification
	case "email", "gmail":
		return Email
	case "csv", "pdf":
		return Statement
	case "splitwise":
		return Splitwise
	case "dictation":
		return Dictation
	case "cas", "contract_note", "broker":
		return Investments
	default:
		return Manual
	}
}

func title(e rawEvent) string {
	switch KindOf(e.source) {
	case SMS:
		return "SMS from " + e.sender
	case Notification:
		return "Notification from " + appName(e.sender)
	case Email:
		if e.subject != nil && *e.subject != "" {
			return *e.subject
		}
		if e.from != nil {
			return "Email from " + *e.from
		}
		return "Email from " + e.sender
	case Statement:
		return "Statement line"
	case Splitwise:
		if strings.TrimSpace(e.body) != "" {
			return "Splitwise: " + firstLine(e.body)
		}
		return "Splitwise expense"
	case Dictation:
		return "You said"
	}
	return "Added by hand"
}

// appName: "com.phonepe.app" -> "PhonePe" for the usual payment apps, else the package's last word.
func appName(pkg string) string {
	known := map[string]string{"com.phonepe.app": "PhonePe", "com.google.android.apps.nbu.paisa.user": "Google Pay",
		"net.one97.paytm": "Paytm", "in.org.npci.upiapp": "BHIM", "in.amazon.mShop.android.shopping": "Amazon",
		"com.dreamplug.androidapp": "CRED", "com.snapwork.hdfc": "HDFC Bank", "com.csam.icici.bank.imobile": "iMobile",
		"com.sbi.lotusintouch": "YONO SBI", "com.axis.mobile": "Axis Mobile"}
	if n, ok := known[pkg]; ok {
		return n
	}
	if i := strings.LastIndex(pkg, "."); i >= 0 && i < len(pkg)-1 {
		return pkg[i+1:]
	}
	return pkg
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return s
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 1200 {
		return s[:1200] + "…"
	}
	return s
}

func build(ctx context.Context, q db.Q, hh int64, group []int64, props []proposal) (*Detail, error) {
	d := &Detail{Facts: []Fact{}, Sources: []Source{}, Links: []Link{}, Entries: []Entry{}, Changes: []Change{}}
	roles := map[int64]string{}
	gave := map[int64][]string{}
	order := []int64{}
	add := func(id int64, role string, g ...string) {
		if id == 0 {
			return
		}
		if _, ok := roles[id]; !ok {
			order = append(order, id)
			roles[id] = role
		} else if role == Created {
			roles[id] = Created
		}
		for _, x := range g {
			if !contains(gave[id], x) {
				gave[id] = append(gave[id], x)
			}
		}
	}

	var main *proposal
	if len(props) > 0 {
		main = &props[0]
		d.ProposalID = &main.id
		d.Status = main.status
		d.Date = main.occurredOn
		if main.direction == "debit" {
			d.AmountPaise, d.Kind = -main.amount, "spend"
		} else {
			d.AmountPaise, d.Kind = main.amount, "income"
		}
		if main.counterparty != nil {
			d.Title = *main.counterparty
		}
	}
	for _, p := range props {
		g := []string{"amount"}
		if p.regID != nil {
			g = append(g, "account")
		}
		if p.counterparty != nil {
			g = append(g, "merchant")
		}
		if p.reference != nil {
			g = append(g, "reference")
		}
		if p.occurredAt != nil {
			g = append(g, "time")
		}
		add(p.rawEvent, Created, g...)
	}
	if len(props) > 0 {
		ids := make([]int64, len(props))
		for i, p := range props {
			ids[i] = p.id
		}
		rows, err := q.Query(ctx, `SELECT raw_event_id, kind FROM proposal_evidence WHERE household_id = $1 AND proposal_id = ANY($2)
			ORDER BY raw_event_id`, hh, ids)
		if err != nil {
			return nil, err
		}
		type evid struct {
			id   int64
			kind string
		}
		evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (evid, error) {
			var x evid
			return x, r.Scan(&x.id, &x.kind)
		})
		if err != nil {
			return nil, err
		}
		for _, x := range evs {
			switch x.kind {
			case "repeat":
				add(x.id, Confirmed, "amount")
			case "investment_confirmation":
				add(x.id, Enriched, "investment")
			case "refund_notice":
				add(x.id, Enriched, "refund")
			case "order":
				add(x.id, Enriched, "order")
			case "invoice":
				add(x.id, Enriched, "invoice", "items")
			case "broker_mail":
				add(x.id, Enriched, "investment")
			default:
				add(x.id, Enriched, "details")
			}
		}
	}

	if len(group) > 0 {
		d.EntryID = &group[0]
		if err := loadEntries(ctx, q, hh, group, d); err != nil {
			return nil, err
		}
		// Raw events entries were made from; the first is the transaction's origin.
		rows, err := q.Query(ctx, `SELECT e.raw_event_id, r.source FROM journal_entry e JOIN raw_event r ON r.id = e.raw_event_id
			WHERE e.id = ANY($1) ORDER BY e.id`, group)
		if err != nil {
			return nil, err
		}
		type ev struct {
			id  int64
			src string
		}
		evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ev, error) {
			var x ev
			return x, r.Scan(&x.id, &x.src)
		})
		if err != nil {
			return nil, err
		}
		for _, x := range evs {
			switch KindOf(x.src) {
			case Statement:
				add(x.id, Created, "amount", "date", "description")
			case Splitwise:
				add(x.id, Created, "split")
			default:
				add(x.id, Created)
			}
		}
		// Sources that confirmed a posted entry: a statement line for a captured payment.
		rows, err = q.Query(ctx, `SELECT raw_event_id, kind FROM raw_event_entry WHERE household_id = $1 AND entry_id = ANY($2) ORDER BY raw_event_id`, hh, group)
		if err != nil {
			return nil, err
		}
		evs, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ev, error) {
			var x ev
			return x, r.Scan(&x.id, &x.src)
		})
		if err != nil {
			return nil, err
		}
		for _, x := range evs {
			add(x.id, Confirmed, "amount", "date")
		}
		// Splitwise: an expense matched to this bank payment splits it.
		rows, err = q.Query(ctx, `SELECT l.raw_event_id FROM splitwise_link l
			LEFT JOIN splitwise_match m ON m.link_id = l.id
			WHERE l.household_id = $1 AND l.raw_event_id IS NOT NULL
			  AND (l.entry_id = ANY($2) OR m.bank_entry_id = ANY($2) OR m.reclass_entry_id = ANY($2))
			ORDER BY l.id`, hh, group)
		if err != nil {
			return nil, err
		}
		sw, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return nil, err
		}
		for _, id := range sw {
			add(id, Enriched, "split")
		}
	}

	if len(group) > 0 {
		evs, err := addLinks(ctx, q, hh, group, d)
		if err != nil {
			return nil, err
		}
		for _, x := range evs {
			add(x.id, Enriched, x.gave)
		}
	}

	events, err := loadEvents(ctx, q, hh, order)
	if err != nil {
		return nil, err
	}
	for _, id := range order {
		e, ok := events[id]
		if !ok {
			continue
		}
		g := gave[id]
		if g == nil {
			g = []string{}
		}
		d.Sources = append(d.Sources, Source{RawEventID: id, Kind: KindOf(e.source), Role: roles[id], At: e.at,
			Title: title(e), Text: clip(e.body), Member: e.member, Gave: g})
	}

	if err := addFacts(ctx, q, hh, d, main, group); err != nil {
		return nil, err
	}
	// Created first, then by time.
	rank := map[string]int{Created: 0, Confirmed: 1, Enriched: 2}
	sort.SliceStable(d.Sources, func(i, j int) bool {
		a, b := d.Sources[i], d.Sources[j]
		if rank[a.Role] != rank[b.Role] {
			return rank[a.Role] < rank[b.Role]
		}
		return a.At.Before(b.At)
	})
	if d.Title == "" && len(d.Entries) > 0 {
		d.Title = d.Entries[0].Narration
	}
	return d, nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// loadEntries fills the current lines and the trail. Lines also take in a Splitwise item matched
// to the payment (others' shares moved to the people), as History does; the amount and kind are
// worked out on the payment's own entries.
func loadEntries(ctx context.Context, q db.Q, hh int64, group []int64, d *Detail) error {
	rows, err := q.Query(ctx, `WITH sw AS (SELECT e.id FROM splitwise_match sm JOIN splitwise_link sl ON sl.id = sm.link_id
			JOIN journal_entry e ON e.raw_event_id = sl.raw_event_id AND e.household_id = $1
			WHERE sm.household_id = $1 AND sm.bank_entry_id = ANY($2)),
		g AS (SELECT unnest($2::bigint[]) AS id UNION SELECT id FROM sw
			UNION SELECT r.id FROM journal_entry r WHERE r.reverses_id IN (SELECT id FROM sw))
		SELECT e.id, e.entry_date::text, e.narration, e.created_by, e.reverses_id, a.name, a.kind, p.amount_paise, e.id = ANY($2)
		FROM g JOIN journal_entry e ON e.id = g.id JOIN posting p ON p.entry_id = e.id JOIN account a ON a.id = p.account_id
		WHERE e.household_id = $1 ORDER BY e.id, p.id`, hh, group)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := map[int64]int{}
	net := map[string]int64{}   // the payment's own entries: amount and kind
	lines := map[string]int64{} // everything: where the money sits now
	var order []string
	kinds := map[string]string{}
	var reverses = map[int64]*int64{}
	for rows.Next() {
		var id, amt int64
		var rev *int64
		var own bool
		var date, narr, by, acct, kind string
		if err := rows.Scan(&id, &date, &narr, &by, &rev, &acct, &kind, &amt, &own); err != nil {
			return err
		}
		i, ok := byID[id]
		if !ok {
			d.Changes = append(d.Changes, Change{Entry: Entry{ID: id, Date: date, Narration: narr, CreatedBy: by, Postings: []Posting{}}})
			i = len(d.Changes) - 1
			byID[id] = i
			reverses[id] = rev
		}
		d.Changes[i].Postings = append(d.Changes[i].Postings, Posting{Account: acct, AmountPaise: amt})
		if own {
			net[acct] += amt
		}
		if _, seen := lines[acct]; !seen {
			order = append(order, acct)
		}
		lines[acct] += amt
		kinds[acct] = kind
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(d.Changes) == 0 {
		return nil
	}
	for i := range d.Changes {
		d.Changes[i].Label = changeLabel(i, d.Changes[i].Entry, reverses[d.Changes[i].ID] != nil, kinds)
	}
	head := d.Changes[0].Entry
	now := Entry{ID: head.ID, Date: head.Date, Narration: head.Narration, CreatedBy: head.CreatedBy, Postings: []Posting{}}
	for _, a := range order {
		if lines[a] != 0 {
			now.Postings = append(now.Postings, Posting{Account: a, AmountPaise: lines[a]})
		}
	}
	// Money's source first (asset and liability accounts), then where it went.
	rank := map[string]int{"asset": 0, "liability": 0, "equity": 1, "income": 2, "expense": 2}
	sort.SliceStable(now.Postings, func(i, j int) bool {
		return rank[kinds[now.Postings[i].Account]] < rank[kinds[now.Postings[j].Account]]
	})
	d.Entries = []Entry{now}
	if d.Date == "" {
		d.Date = d.Entries[0].Date
	}
	if d.Status == "" || d.Status == "pending" {
		d.Status = "posted"
	}
	var spend, income, moved int64
	for a, v := range net {
		switch kinds[a] {
		case "expense":
			spend += v
		case "income":
			income -= v
		}
		if v > 0 {
			moved += v
		}
	}
	if d.ProposalID == nil || d.AmountPaise == 0 {
		switch {
		case spend != 0:
			d.AmountPaise, d.Kind = -spend, "spend"
		case income != 0:
			d.AmountPaise, d.Kind = income, "income"
		default:
			d.AmountPaise, d.Kind = moved, "transfer"
		}
	}
	return nil
}

// addFacts: the account, category, who spent and for whom, the context and the place, each with
// the source that gave it.
func addFacts(ctx context.Context, q db.Q, hh int64, d *Detail, main *proposal, group []int64) error {
	originKind := ""
	for _, s := range d.Sources {
		if s.Role == Created {
			originKind = s.Kind
			break
		}
	}
	if main != nil && main.regID != nil {
		var inst, kind string
		var last4 *string
		if err := q.QueryRow(ctx, `SELECT institution, kind, last4 FROM account_registry WHERE id = $1 AND household_id = $2`,
			*main.regID, hh).Scan(&inst, &kind, &last4); err == nil {
			v := strings.TrimSpace(inst)
			if last4 != nil {
				v = strings.TrimSpace(v + " ••" + *last4)
			}
			if v == "" {
				v = kind
			}
			d.Facts = append(d.Facts, Fact{Label: "Account", Value: v, From: originKind})
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if main != nil && main.reference != nil {
		d.Facts = append(d.Facts, Fact{Label: "Reference", Value: *main.reference, From: originKind})
	}
	if len(group) > 0 {
		var cat string
		err := q.QueryRow(ctx, `SELECT a.name FROM posting p JOIN account a ON a.id = p.account_id
			WHERE p.entry_id = ANY($1) AND a.kind IN ('expense','income')
			GROUP BY a.name HAVING sum(p.amount_paise) <> 0 ORDER BY abs(sum(p.amount_paise)) DESC, a.name LIMIT 1`, group).Scan(&cat)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if cat != "" {
			from := "you"
			switch {
			case main == nil:
				from = "auto"
			case main.status == "auto_posted" || (main.decidedBy != nil && *main.decidedBy == "gate"):
				from = "auto"
			}
			d.Facts = append(d.Facts, Fact{Label: "Category", Value: short(cat), From: from})
		}
	}
	// Who spent and for whom: the ledger's attribution, else the proposal's guess.
	var spentBy *int64
	var spentFor *string
	inferred := map[string]string{}
	if len(group) > 0 {
		var raw []byte
		err := q.QueryRow(ctx, `SELECT spent_by_member_id, spent_for, inferred FROM txn_attribution WHERE entry_id = ANY($1) ORDER BY entry_id LIMIT 1`,
			group).Scan(&spentBy, &spentFor, &raw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &inferred)
		}
	}
	if spentBy == nil && main != nil {
		spentBy, spentFor, inferred = main.spentBy, main.spentFor, main.attribution
	}
	if spentBy != nil {
		var name string
		if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1`, *spentBy).Scan(&name); err != nil {
			return err
		}
		d.Facts = append(d.Facts, Fact{Label: "Spent by", Value: name, From: signal(inferred["spent_by"])})
	}
	if spentFor != nil && *spentFor != "" {
		v := map[string]string{"member": "Personal", "family": "Family", "shared": "Shared"}[*spentFor]
		if v == "" {
			v = *spentFor
		}
		d.Facts = append(d.Facts, Fact{Label: "For", Value: v, From: signal(inferred["spent_for"])})
	}
	if len(group) > 0 {
		rows, err := q.Query(ctx, `SELECT DISTINCT c.name, t.set_by FROM txn_context t JOIN context c ON c.id = t.context_id
			WHERE t.entry_id = ANY($1) ORDER BY c.name`, group)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name, by string
			if err := rows.Scan(&name, &by); err != nil {
				return err
			}
			from := "agent"
			if by == "user" {
				from = "you"
			}
			d.Facts = append(d.Facts, Fact{Label: "Plan", Value: name, From: from})
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if main != nil {
		// An emailed invoice, receipt or ticket matched to the payment says what it was for.
		rows, err := q.Query(ctx, `SELECT facts FROM pdf_document WHERE household_id = $1 AND proposal_id = $2 AND status = 'matched'
			AND facts IS NOT NULL ORDER BY attachment_id`, hh, main.id)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return err
		}
		for _, raw := range list {
			var p docread.Purchase
			if json.Unmarshal(raw, &p) != nil {
				continue
			}
			if w := p.What(); w != "" {
				d.Facts = append(d.Facts, Fact{Label: "Bought", Value: w, From: Email})
			}
			if p.Seller != "" {
				d.Facts = append(d.Facts, Fact{Label: "Seller", Value: p.Seller, From: Email})
			}
			if p.InvoiceNo != "" {
				d.Facts = append(d.Facts, Fact{Label: "Invoice", Value: p.InvoiceNo, From: Email})
			}
			if len(p.Items) > 1 && p.Summary != "" {
				var items []string
				for _, it := range p.Items {
					items = append(items, it.Description)
				}
				d.Facts = append(d.Facts, Fact{Label: "Items", Value: strings.Join(items, ", "), From: Email})
			}
		}
	}
	if main != nil {
		// A broker's or fund house's own mail about this money (an SIP debit, an IPO bid, a withdrawal).
		rows, err := q.Query(ctx, `SELECT broker, kind, COALESCE(about, '') FROM money_notice WHERE household_id = $1 AND proposal_id = $2
			AND status = 'linked' ORDER BY raw_event_id`, hh, main.id)
		if err != nil {
			return err
		}
		type notice struct{ broker, kind, about string }
		ns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (notice, error) {
			var n notice
			return n, r.Scan(&n.broker, &n.kind, &n.about)
		})
		if err != nil {
			return err
		}
		for _, n := range ns {
			v := map[string]string{"sip": "SIP instalment", "ipo": "IPO application", "withdrawal": "Withdrawal from the broker",
				"pay_in": "Money added to the broker"}[n.kind]
			if v == "" {
				v = "Mailed about this payment"
			}
			if n.about != "" {
				v += ": " + n.about
			}
			d.Facts = append(d.Facts, Fact{Label: n.broker + " says", Value: v, From: Email})
		}
	}
	if main != nil && main.placeID != nil {
		var label, area, city *string
		if err := q.QueryRow(ctx, `SELECT label, area, city FROM place WHERE id = $1 AND household_id = $2`, *main.placeID, hh).
			Scan(&label, &area, &city); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if l := places.Label(label, area, city); l != "" {
			from := "capture"
			if main.placeFr != nil {
				from = *main.placeFr
			}
			d.Place = &Place{Label: l, From: from}
			d.Facts = append(d.Facts, Fact{Label: "Place", Value: l, From: Location})
			at := d.Date
			var when time.Time
			if main.occurredAt != nil {
				when = *main.occurredAt
			} else if t, err := time.Parse("2006-01-02", at); err == nil {
				when = t
			}
			text := "Your phone was here when the alert arrived."
			if from == "nearby" {
				text = "The payer's phone was here within 20 minutes of the payment."
			}
			d.Sources = append(d.Sources, Source{Kind: Location, Role: Enriched, At: when, Title: l, Text: text, Gave: []string{"place"}})
		}
	}
	return nil
}

// signal names what decided an attribution fact, as a source kind where there is one.
func signal(s string) string {
	switch s {
	case "notification":
		return Notification
	case "dictation":
		return Dictation
	case "asked":
		return "you"
	case "pattern":
		return "pattern"
	case "sole_user", "account_default", "default":
		return "account"
	case "location":
		return Location
	}
	return "auto"
}

// short: "Expenses:Food:Dining" -> "Food · Dining".
func short(name string) string {
	parts := strings.Split(name, ":")
	if len(parts) > 0 && (parts[0] == "Expenses" || parts[0] == "Income") {
		parts = parts[1:]
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return strings.Join(parts, " · ")
}

// ForEntries: the badge of each History row, by the entry id the row carries. Kinds are in a fixed
// order so the icons don't jump between refreshes.
func ForEntries(ctx context.Context, q db.Q, hh int64, entryIDs []int64) (map[int64]Badge, error) {
	out := map[int64]Badge{}
	if len(entryIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `WITH h AS (SELECT e.id AS head, g.id AS eid, g.raw_event_id
			FROM journal_entry e JOIN journal_entry g ON g.household_id = e.household_id
			  AND (g.id = e.id OR (e.raw_event_id IS NOT NULL AND g.raw_event_id = e.raw_event_id))
			WHERE e.household_id = $1 AND e.id = ANY($2)),
		p AS (SELECT DISTINCT h.head, tp.id, tp.raw_event_id, tp.place_id FROM h JOIN txn_proposal tp
			ON tp.household_id = $1 AND (tp.entry_id = h.eid OR tp.raw_event_id = h.raw_event_id)),
		ev AS (
			SELECT head, raw_event_id FROM h WHERE raw_event_id IS NOT NULL
			UNION SELECT head, raw_event_id FROM p
			UNION SELECT p.head, s.raw_event_id FROM p JOIN proposal_evidence s ON s.proposal_id = p.id
			UNION SELECT h.head, x.raw_event_id FROM h JOIN raw_event_entry x ON x.entry_id = h.eid
			UNION SELECT h.head, l.raw_event_id FROM h JOIN splitwise_match m ON m.bank_entry_id = h.eid
				JOIN splitwise_link l ON l.id = m.link_id WHERE l.raw_event_id IS NOT NULL)
		SELECT ev.head, array_agg(DISTINCT r.source),
			(SELECT pl.id FROM p JOIN place pl ON pl.id = p.place_id WHERE p.head = ev.head ORDER BY p.id LIMIT 1)
		FROM ev JOIN raw_event r ON r.id = ev.raw_event_id GROUP BY ev.head`, hh, entryIDs)
	if err != nil {
		return nil, err
	}
	return collectBadges(ctx, q, hh, rows)
}

// ForProposals: the badge of each proposal card.
func ForProposals(ctx context.Context, q db.Q, hh int64, proposalIDs []int64) (map[int64]Badge, error) {
	out := map[int64]Badge{}
	if len(proposalIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `WITH p AS (SELECT id, raw_event_id, place_id, entry_id FROM txn_proposal WHERE household_id = $1 AND id = ANY($2)),
		ev AS (
			SELECT id AS head, raw_event_id FROM p
			UNION SELECT s.proposal_id, s.raw_event_id FROM proposal_evidence s JOIN p ON p.id = s.proposal_id
			UNION SELECT p.id, x.raw_event_id FROM p JOIN raw_event_entry x ON x.entry_id = p.entry_id
			UNION SELECT p.id, e.raw_event_id FROM p JOIN journal_entry e ON e.id = p.entry_id WHERE e.raw_event_id IS NOT NULL)
		SELECT ev.head, array_agg(DISTINCT r.source), (SELECT place_id FROM p WHERE p.id = ev.head)
		FROM ev JOIN raw_event r ON r.id = ev.raw_event_id GROUP BY ev.head`, hh, proposalIDs)
	if err != nil {
		return nil, err
	}
	return collectBadges(ctx, q, hh, rows)
}

var kindOrder = []string{SMS, Notification, Email, Statement, Splitwise, Dictation, Investments, Manual, Location}

func collectBadges(ctx context.Context, q db.Q, hh int64, rows pgx.Rows) (map[int64]Badge, error) {
	type row struct {
		head  int64
		srcs  []string
		place *int64
	}
	rs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.head, &x.srcs, &x.place)
	})
	if err != nil {
		return nil, err
	}
	placeIDs := []int64{}
	for _, r := range rs {
		if r.place != nil {
			placeIDs = append(placeIDs, *r.place)
		}
	}
	labels := map[int64]string{}
	if len(placeIDs) > 0 {
		prow, err := q.Query(ctx, `SELECT id, label, area, city FROM place WHERE household_id = $1 AND id = ANY($2)`, hh, placeIDs)
		if err != nil {
			return nil, err
		}
		defer prow.Close()
		for prow.Next() {
			var id int64
			var label, area, city *string
			if err := prow.Scan(&id, &label, &area, &city); err != nil {
				return nil, err
			}
			labels[id] = places.Label(label, area, city)
		}
		if err := prow.Err(); err != nil {
			return nil, err
		}
	}
	out := map[int64]Badge{}
	for _, r := range rs {
		have := map[string]bool{}
		for _, s := range r.srcs {
			have[KindOf(s)] = true
		}
		b := Badge{Sources: []string{}}
		if r.place != nil && labels[*r.place] != "" {
			have[Location] = true
			b.Place = labels[*r.place]
		}
		for _, k := range kindOrder {
			if have[k] {
				b.Sources = append(b.Sources, k)
			}
		}
		out[r.head] = b
	}
	return out, nil
}

type linkedEvent struct {
	id   int64
	gave string
}

// addLinks: the matches the agent made with this transaction. It returns the raw events behind them
// (the refund notice that opened an obligation, the booking email) to list as sources too.
func addLinks(ctx context.Context, q db.Q, hh int64, group []int64, d *Detail) ([]linkedEvent, error) {
	var evs []linkedEvent
	// Obligations it closed: a refund, a card bill, a settle-up, a subscription charge.
	rows, err := q.Query(ctx, `SELECT DISTINCT o.id, o.kind, COALESCE(o.counterparty, ''), o.status, o.due_by::text, om.matched_by, o.source_raw_event_id
		FROM obligation_match om JOIN obligation o ON o.id = om.obligation_id
		WHERE o.household_id = $1 AND om.entry_id = ANY($2) ORDER BY o.id`, hh, group)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var kind, cp, status, by string
		var due *string
		var src *int64
		if err := rows.Scan(&id, &kind, &cp, &status, &due, &by, &src); err != nil {
			rows.Close()
			return nil, err
		}
		title := map[string]string{"refund": "Refund", "card_bill": "Card bill", "settlement": "Settle-up",
			"reimbursement": "Reimbursement", "subscription": "Subscription", "return_window": "Return window"}[kind]
		if title == "" {
			title = kind
		}
		if cp != "" {
			title += ": " + cp
		}
		detail := "closed by this payment"
		if status != "closed" {
			detail = "matched, still " + status
		}
		if due != nil {
			detail += " · was due " + *due
		}
		d.Links = append(d.Links, Link{Kind: "obligation", Title: title, Detail: detail, By: by2(by)})
		if src != nil {
			evs = append(evs, linkedEvent{*src, kind})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The other side of a transfer between household accounts.
	rows, err = q.Query(ctx, `SELECT CASE WHEN t.out_entry_id = ANY($2) OR t.out_reclass_entry_id = ANY($2) THEN t.in_entry_id ELSE t.out_entry_id END,
			CASE WHEN t.out_entry_id = ANY($2) OR t.out_reclass_entry_id = ANY($2) THEN 'to' ELSE 'from' END,
			r.institution, r.last4, r.kind, t.method
		FROM household_transfer t JOIN account_registry r
		  ON r.id = CASE WHEN t.out_entry_id = ANY($2) OR t.out_reclass_entry_id = ANY($2) THEN t.to_registry_id ELSE t.from_registry_id END
		WHERE t.household_id = $1 AND (t.out_entry_id = ANY($2) OR t.in_entry_id = ANY($2)
		  OR t.out_reclass_entry_id = ANY($2) OR t.in_reclass_entry_id = ANY($2))`, hh, group)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var other int64
		var dir, inst, kind, method string
		var last4 *string
		if err := rows.Scan(&other, &dir, &inst, &last4, &kind, &method); err != nil {
			rows.Close()
			return nil, err
		}
		o := other
		d.Links = append(d.Links, Link{Kind: "transfer", Title: "Transfer " + dir + " " + registryLabel(inst, last4, kind),
			Detail: "the other side of this transfer", EntryID: &o, By: by2(method)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Money moved to or from a broker's funds account.
	rows, err = q.Query(ctx, `SELECT r.institution, r.last4, r.kind, b.amount_paise, b.matched_by
		FROM broker_transfer b JOIN account_registry r ON r.id = b.funds_registry_id
		WHERE b.household_id = $1 AND (b.entry_id = ANY($2) OR b.reclass_entry_id = ANY($2))`, hh, group)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var inst, kind, by string
		var last4 *string
		var amt int64
		if err := rows.Scan(&inst, &last4, &kind, &amt, &by); err != nil {
			rows.Close()
			return nil, err
		}
		dir := "to"
		if amt < 0 {
			dir = "from"
		}
		d.Links = append(d.Links, Link{Kind: "broker_funds", Title: "Broker funds " + dir + " " + registryLabel(inst, last4, kind), By: by2(by)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// A mutual fund purchase, redemption or dividend from the CAS this bank line settled.
	rows, err = q.Query(ctx, `SELECT f.kind, f.trade_date::text, f.entry_id, hp.label
		FROM fund_settlement f JOIN holding_pool hp ON hp.id = f.pool_id
		WHERE f.household_id = $1 AND (f.bank_entry_id = ANY($2) OR f.reclass_entry_id = ANY($2))`, hh, group)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kind, trade, name string
		var entry int64
		if err := rows.Scan(&kind, &trade, &entry, &name); err != nil {
			rows.Close()
			return nil, err
		}
		e := entry
		title := "Mutual fund " + kind
		if name != "" {
			title += ": " + name
		}
		d.Links = append(d.Links, Link{Kind: "fund", Title: title, Detail: "from the CAS, traded " + trade, EntryID: &e, By: "auto"})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The booking behind its plan: same plan, same amount.
	rows, err = q.Query(ctx, `SELECT DISTINCT b.kind, COALESCE(b.provider, ''), COALESCE(b.origin, ''), COALESCE(b.destination, ''),
			b.starts_on::text, b.raw_event_id
		FROM txn_context t JOIN booking b ON b.context_id = t.context_id AND b.household_id = $1
		JOIN posting p ON p.entry_id = t.entry_id
		WHERE t.entry_id = ANY($2) AND b.amount_paise IS NOT NULL AND b.amount_paise = abs(p.amount_paise)`, hh, group)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kind, provider, from, to string
		var starts *string
		var ev *int64
		if err := rows.Scan(&kind, &provider, &from, &to, &starts, &ev); err != nil {
			rows.Close()
			return nil, err
		}
		title := strings.ToUpper(kind[:1]) + kind[1:]
		if provider != "" {
			title += " · " + provider
		}
		detail := strings.Trim(from+" → "+to, " →")
		if starts != nil {
			detail = strings.TrimPrefix(detail+" · "+*starts, " · ")
		}
		d.Links = append(d.Links, Link{Kind: "booking", Title: title, Detail: detail, By: "auto"})
		if ev != nil {
			evs = append(evs, linkedEvent{*ev, "booking"})
		}
	}
	rows.Close()
	return evs, rows.Err()
}

func by2(s string) string {
	switch s {
	case "user", "member", "manual", "confirmed":
		return "you"
	}
	return "auto"
}

func registryLabel(inst string, last4 *string, kind string) string {
	v := strings.TrimSpace(inst)
	if last4 != nil {
		v = strings.TrimSpace(v + " ••" + *last4)
	}
	if v == "" {
		v = kind
	}
	return v
}

// changeLabel says in plain words what one entry of the trail did.
func changeLabel(i int, e Entry, reversal bool, kinds map[string]string) string {
	switch {
	case reversal:
		return "Undone"
	case i == 0:
		return "Recorded"
	}
	// A category move is written from the old category to the new one, in that order.
	if len(e.Postings) == 2 {
		from, to := e.Postings[0].Account, e.Postings[1].Account
		cat := func(a string) bool { return kinds[a] == "expense" || kinds[a] == "income" }
		if cat(from) && cat(to) {
			return "Category " + short(from) + " → " + short(to)
		}
	}
	return e.Narration
}

// Events are the given raw events as sources (role created), in the order of ids, for a page that is
// not a transaction (a refund or card bill the agent expects). Ids not in the household are left out.
func Events(ctx context.Context, q db.Q, hh int64, ids []int64) ([]Source, error) {
	evs, err := loadEvents(ctx, q, hh, ids)
	if err != nil {
		return nil, err
	}
	out := []Source{}
	seen := map[int64]bool{}
	for _, id := range ids {
		e, ok := evs[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, Source{RawEventID: id, Kind: KindOf(e.source), Role: Created, At: e.at,
			Title: title(e), Text: clip(e.body), Member: e.member, Gave: []string{}})
	}
	return out, nil
}
