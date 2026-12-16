package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/sources"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// DueDetail is what opens when a "Coming up" row is tapped: the bill, deadline, money awaited or
// return window, with the facts behind it, the messages it was read from and the payments it
// concerns (each opening its payment page).
type DueDetail struct {
	Ref         string           `json:"ref"`
	Kind        string           `json:"kind"`
	Title       string           `json:"title"`
	DueOn       string           `json:"due_on,omitempty"`
	AmountPaise *int64           `json:"amount_paise,omitempty"`
	Incoming    bool             `json:"incoming"`
	Status      string           `json:"status"` // open | overdue | settled | cancelled | done | paid
	Note        string           `json:"note,omitempty"`
	Facts       []DueFact        `json:"facts"`
	Messages    []sources.Source `json:"messages"`
	Payments    []DuePayments    `json:"payments"`
	// CanCancel: the member may say the money is no longer expected (POST /obligations/{id}/cancel).
	CanCancel    bool   `json:"can_cancel"`
	ObligationID *int64 `json:"obligation_id,omitempty"`
	// Page: where it is kept in the app ("bills" for Coming up > Bills and dues), "" for none.
	Page string `json:"page,omitempty"`
}

type DueFact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// DuePayments is one group of payments with a heading ("The payment it refunds").
type DuePayments struct {
	Title string     `json:"title"`
	Rows  []home.Row `json:"rows"`
}

// dueBuilder collects a detail; rows are read as the member, so only payments they see show.
type dueBuilder struct {
	d      DueDetail
	events []int64
	groups []struct {
		title string
		ids   []int64
	}
}

func (b *dueBuilder) fact(label, value string) {
	if strings.TrimSpace(value) != "" {
		b.d.Facts = append(b.d.Facts, DueFact{label, value})
	}
}

func (b *dueBuilder) event(id *int64) {
	if id != nil && *id != 0 {
		b.events = append(b.events, *id)
	}
}

func (b *dueBuilder) group(title string, ids []int64) {
	if len(ids) > 0 {
		b.groups = append(b.groups, struct {
			title string
			ids   []int64
		}{title, ids})
	}
}

func (s *Server) dueDetail(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	src := r.PathValue("src")
	b := &dueBuilder{d: DueDetail{Ref: src + "/" + strconv.FormatInt(id, 10), Facts: []DueFact{}, Messages: []sources.Source{}, Payments: []DuePayments{}}}
	today := contexts.Today(s.now()).Format("2006-01-02")
	names, err := memberNames(ctx, tx)
	if err != nil {
		return 0, nil, err
	}
	who := func(m *int64) string {
		if m == nil {
			return "Whoever runs the household"
		}
		if *m == c.MemberID {
			return "You"
		}
		return names[*m]
	}
	switch src {
	case "obligation":
		err = s.dueObligation(ctx, tx, b, id, today, who)
	case "bill":
		err = dueBill(ctx, tx, b, id, today, who)
	case "deadline":
		err = dueDeadline(ctx, tx, b, id, today, who)
	case "purchase":
		err = duePurchase(ctx, tx, b, id, today, who)
	default:
		return 0, nil, apiErr{404, "not found"}
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, bills.ErrNotFound) || errors.Is(err, deadlines.ErrNotFound) {
		return 0, nil, apiErr{404, "not found"}
	}
	if err != nil {
		return 0, nil, err
	}
	if b.d.Messages, err = sources.Events(ctx, s.Sys, c.HouseholdID, b.events); err != nil {
		return 0, nil, err
	}
	seen := map[int64]bool{}
	for _, g := range b.groups {
		rows, err := home.Entries(ctx, tx, g.ids)
		if err != nil {
			return 0, nil, err
		}
		keep := rows[:0]
		for _, row := range rows {
			if !seen[row.EntryID] {
				seen[row.EntryID] = true
				keep = append(keep, row)
			}
		}
		if len(keep) == 0 {
			continue
		}
		if err := s.badgeRows(ctx, c.HouseholdID, keep); err != nil {
			return 0, nil, err
		}
		b.d.Payments = append(b.d.Payments, DuePayments{Title: g.title, Rows: keep})
	}
	return 200, b.d, nil
}

// memberNames: the household's members by id (tx runs as a member).
func memberNames(ctx context.Context, tx pgx.Tx) (map[int64]string, error) {
	rows, err := tx.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = app_household()`)
	if err != nil {
		return nil, err
	}
	out := map[int64]string{}
	var id int64
	var n string
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error { out[id] = n; return nil })
	return out, err
}

func rupeesOf(p *int64) string {
	if p == nil {
		return ""
	}
	return splitwise.Rupees(*p)
}

func dayText(d *string) string {
	if d == nil || *d == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02", *d)
	if err != nil {
		return *d
	}
	return t.Format("2 Jan 2006")
}

var obligationKinds = map[string]string{
	"refund": "Refund due", "card_bill": "Card bill", "settlement": "Settlement", "reimbursement": "Reimbursement due",
	"subscription": "Subscription", "return_window": "Return window",
}

func (s *Server) dueObligation(ctx context.Context, tx pgx.Tx, b *dueBuilder, id int64, today string, who func(*int64) string) error {
	var (
		kind, title, status, openedBy string
		member, expected, rawEvent    *int64
		dueFrom, dueBy, counterparty  *string
		matcherJSON, escalationJSON   []byte
		closedAt                      *time.Time
		createdAt                     time.Time
	)
	err := tx.QueryRow(ctx, `SELECT kind, title, status, opened_by, member_id, expected_paise, source_raw_event_id,
		  due_from::text, due_by::text, counterparty, matcher, escalation, closed_at, created_at
		FROM obligation WHERE id = $1`, id).Scan(&kind, &title, &status, &openedBy, &member, &expected, &rawEvent,
		&dueFrom, &dueBy, &counterparty, &matcherJSON, &escalationJSON, &closedAt, &createdAt)
	if err != nil {
		return err
	}
	var m struct {
		RegistryID   *int64 `json:"registry_id"`
		MinimumPaise *int64 `json:"minimum_paise"`
		Reference    string `json:"reference"`
	}
	_ = json.Unmarshal(matcherJSON, &m)
	var esc struct {
		AlsoReportedBy *int64 `json:"also_reported_by"`
	}
	_ = json.Unmarshal(escalationJSON, &esc)

	oid := id
	d := &b.d
	d.Kind, d.Title, d.AmountPaise, d.ObligationID = kind, title, expected, &oid
	d.Incoming = kind == oblig.Refund || kind == oblig.Reimbursement
	if dueBy != nil {
		d.DueOn = *dueBy
	}
	open := status == "open" || status == "escalated"
	switch {
	case !open && status == "closed":
		d.Status = "settled"
	case !open:
		d.Status = status
	case dueBy != nil && *dueBy < today:
		d.Status = "overdue"
	default:
		d.Status = "open"
	}
	d.CanCancel = open && (kind == oblig.Refund || kind == oblig.Reimbursement || kind == oblig.ReturnWindow) &&
		(member == nil || *member == mustMe(ctx, tx))

	b.fact("What", obligationKinds[kind])
	if counterparty != nil {
		label := "From"
		if !d.Incoming {
			label = "To"
		}
		b.fact(label, *counterparty)
	}
	b.fact("Amount", rupeesOf(expected))
	if kind == oblig.CardBill {
		b.fact("Minimum due", rupeesOf(m.MinimumPaise))
		if m.RegistryID != nil {
			var inst string
			var last4 *string
			if err := tx.QueryRow(ctx, `SELECT institution, last4 FROM account_registry WHERE id = $1`, *m.RegistryID).Scan(&inst, &last4); err == nil {
				card := strings.TrimSpace(inst + " card")
				if last4 != nil {
					card += " ending " + *last4
				}
				b.fact("Card", card)
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		b.fact("Statement from", dayText(dueFrom))
	} else {
		b.fact("Expected from", dayText(dueFrom))
	}
	b.fact("Due by", dayText(dueBy))
	b.fact("Reference", m.Reference)
	b.fact("Watched for", who(member))
	switch openedBy {
	case "user":
		b.fact("Started by", "You asked me to watch for it, "+createdAt.Format("2 Jan"))
	case "agent":
		b.fact("Started by", "The agent, "+createdAt.Format("2 Jan"))
	default:
		b.fact("Started by", "Found in a message, "+createdAt.Format("2 Jan"))
	}
	if closedAt != nil {
		b.fact(map[bool]string{true: "Settled", false: "Closed"}[status == "closed"], closedAt.Format("2 Jan 2006"))
	}
	switch {
	case status == "closed":
		d.Note = "Settled: the payment below closed it."
	case status == "cancelled":
		d.Note = "Closed: it's no longer expected."
	case kind == oblig.CardBill:
		d.Note = "It closes on its own once payments to the card add up to the bill, from an SMS or the next statement."
	case d.Incoming:
		d.Note = "It closes on its own when the credit lands, from an SMS, email or statement."
	}

	b.event(rawEvent)
	b.event(esc.AlsoReportedBy)

	matched, err := idList(ctx, tx, `SELECT entry_id FROM obligation_match WHERE obligation_id = $1 AND entry_id IS NOT NULL ORDER BY id`, id)
	if err != nil {
		return err
	}
	switch kind {
	case oblig.Refund:
		b.group("The credit that settled it", matched)
		// The payment it refunds: the debit the failure notice was filed on, else a debit to the same
		// payee for the same amount in the weeks before.
		var paid []int64
		if rawEvent != nil {
			if paid, err = idList(ctx, tx, `SELECT p.entry_id FROM proposal_evidence ev JOIN txn_proposal p ON p.id = ev.proposal_id
				WHERE ev.raw_event_id = $1 AND p.entry_id IS NOT NULL ORDER BY p.id`, *rawEvent); err != nil {
				return err
			}
		}
		title := "The payment it refunds"
		if len(paid) == 0 && expected != nil && counterparty != nil && dueFrom != nil {
			words := oblig.Words(*counterparty)
			if len(words) > 0 {
				if paid, err = idList(ctx, tx, `SELECT p.entry_id FROM txn_proposal p
					WHERE p.direction = 'debit' AND p.amount_paise = $1 AND p.entry_id IS NOT NULL
					  AND p.occurred_on BETWEEN $2::date - 60 AND $2::date + 1
					  AND EXISTS (SELECT 1 FROM unnest($3::text[]) w WHERE lower(coalesce(p.counterparty, '')) LIKE '%' || w || '%')
					ORDER BY p.occurred_on DESC, p.id DESC LIMIT 3`, *expected, *dueFrom, words); err != nil {
					return err
				}
				title = "Payments it may refund"
				if len(paid) == 1 {
					title = "The payment it likely refunds"
				}
			}
		}
		b.group(title, paid)
	case oblig.CardBill:
		b.group("Payments that settled it", matched)
		if m.RegistryID != nil {
			from := today
			if dueFrom != nil {
				from = *dueFrom
			} else if dueBy != nil {
				if t, err := time.Parse("2006-01-02", *dueBy); err == nil {
					from = t.AddDate(0, 0, -30).Format("2006-01-02")
				}
			}
			paid, err := idList(ctx, tx, `SELECT DISTINCT e.id FROM posting p
				JOIN account_registry r ON r.account_id = p.account_id JOIN journal_entry e ON e.id = p.entry_id
				WHERE r.id = $1 AND p.amount_paise > 0 AND e.entry_date >= $2::date
				  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry rv WHERE rv.reverses_id = e.id)
				ORDER BY e.id DESC LIMIT 10`, *m.RegistryID, from)
			if err != nil {
				return err
			}
			b.group("Payments to this card since the statement", paid)
		}
	default:
		b.group("Payments that settled it", matched)
	}
	return nil
}

// mustMe is the member the transaction runs as.
func mustMe(ctx context.Context, tx pgx.Tx) int64 {
	var me int64
	_ = tx.QueryRow(ctx, `SELECT app_member()`).Scan(&me)
	return me
}

func idList(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]int64, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

var cadences = map[string]string{"monthly": "Every month", "bimonthly": "Every two months", "quarterly": "Every quarter", "yearly": "Every year"}

func dueBill(ctx context.Context, tx pgx.Tx, b *dueBuilder, id int64, today string, who func(*int64) string) error {
	bl, err := bills.Get(ctx, tx, id)
	if err != nil {
		return err
	}
	d := &b.d
	amt := bl.ExpectedPaise
	if amt == nil {
		amt = bl.LastPaidPaise
	}
	d.Kind, d.Title, d.DueOn, d.AmountPaise, d.Page = "bill", bl.Name, bl.NextDueOn, amt, "bills"
	switch {
	case !bl.Active:
		d.Status = "done"
	case bl.NextDueOn < today:
		d.Status = "overdue"
	default:
		d.Status = "open"
	}
	payer := bl.PayerMemberID
	b.fact("What", strings.ReplaceAll(bl.Kind, "_", " "))
	b.fact("Amount", rupeesOf(bl.ExpectedPaise))
	if bl.BilledPaise != nil {
		b.fact("Last bill", rupeesOf(bl.BilledPaise)+map[bool]string{true: ", due " + dayText(bl.BilledDueOn), false: ""}[bl.BilledDueOn != nil])
	}
	b.fact("Due", fmt.Sprintf("%s, on day %d", cadences[bl.Cadence], bl.DueDay))
	b.fact("Next due", dayText(&bl.NextDueOn))
	b.fact("Paid by", who(&payer))
	if bl.LastPaidOn != nil {
		b.fact("Last paid", strings.TrimSpace(rupeesOf(bl.LastPaidPaise)+" on "+dayText(bl.LastPaidOn)))
	}
	if bl.AccountRef != "" {
		b.fact("Account", "ending "+bl.AccountRef)
	}
	if bl.Source == "found" {
		b.fact("Found", "Read from the biller's messages")
	}
	d.Note = "It's marked paid on its own when a payment to the biller shows up."
	var raw *int64
	if err := tx.QueryRow(ctx, `SELECT billed_raw_event_id FROM household_bill WHERE id = $1`, id).Scan(&raw); err != nil {
		return err
	}
	b.event(raw)
	paid, err := idList(ctx, tx, `SELECT entry_id FROM bill_cycle WHERE bill_id = $1 AND entry_id IS NOT NULL ORDER BY due_on DESC LIMIT 6`, id)
	if err != nil {
		return err
	}
	b.group("Past payments", paid)
	return nil
}

var deadlineKinds = map[string]string{"insurance_renewal": "Insurance renewal", "insurance_premium": "Insurance premium",
	"fd_maturity": "FD maturity", "sip": "SIP", "property_tax": "Property tax", "vehicle_insurance": "Vehicle insurance",
	"puc": "PUC", "fee": "Fee", "other": "Deadline"}

var recurrences = map[string]string{"monthly": "Every month", "quarterly": "Every quarter", "half_yearly": "Every six months", "yearly": "Every year"}

func dueDeadline(ctx context.Context, tx pgx.Tx, b *dueBuilder, id int64, today string, who func(*int64) string) error {
	dl, err := deadlines.Get(ctx, tx, id)
	if err != nil {
		return err
	}
	d := &b.d
	d.Kind, d.Title, d.DueOn, d.AmountPaise, d.Page = "deadline", dl.Title, dl.DueOn, dl.AmountPaise, "bills"
	switch {
	case dl.Status != "active":
		d.Status = dl.Status
	case dl.DueOn < today:
		d.Status = "overdue"
	default:
		d.Status = "open"
	}
	resp := dl.ResponsibleMemberID
	b.fact("What", deadlineKinds[dl.Kind])
	b.fact("Amount", rupeesOf(dl.AmountPaise))
	b.fact("Due", dayText(&dl.DueOn))
	b.fact("Repeats", recurrences[dl.Recurrence])
	b.fact("Looked after by", who(&resp))
	b.fact("Notes", dl.Notes)
	if dl.Source == "found" {
		b.fact("Found", "Read from a message")
	}
	var raw *int64
	if err := tx.QueryRow(ctx, `SELECT source_raw_event_id FROM family_deadline WHERE id = $1`, id).Scan(&raw); err != nil {
		return err
	}
	b.event(raw)
	return nil
}

func duePurchase(ctx context.Context, tx pgx.Tx, b *dueBuilder, id int64, today string, who func(*int64) string) error {
	var (
		merchant, orderRef                                  string
		item, verdict                                       *string
		amount, member, entry                               *int64
		ordered                                             string
		delivered, returnBy, expectedBy, warranty, canceled *string
	)
	err := tx.QueryRow(ctx, `SELECT p.merchant, p.order_ref, p.item, p.verdict, p.amount_paise, p.member_id,
		  (SELECT tp.entry_id FROM txn_proposal tp WHERE tp.id = p.proposal_id),
		  p.ordered_on::text, p.delivered_on::text, coalesce(p.return_by, p.delivered_on + p.return_days)::text,
		  p.expected_by::text, p.warranty_until::text, p.cancelled_on::text
		FROM purchase p WHERE p.id = $1`, id).Scan(&merchant, &orderRef, &item, &verdict, &amount, &member, &entry,
		&ordered, &delivered, &returnBy, &expectedBy, &warranty, &canceled)
	if err != nil {
		return err
	}
	d := &b.d
	name := titleWords(merchant) + " order"
	if item != nil && *item != "" {
		name = *item
	}
	d.Kind, d.Title, d.AmountPaise = "return_window", "Last day to return "+name, amount
	if returnBy != nil {
		d.DueOn = *returnBy
	}
	switch {
	case canceled != nil:
		d.Status = "cancelled"
	case verdict != nil && *verdict != "":
		d.Status = "done"
	case returnBy != nil && *returnBy < today:
		d.Status = "overdue"
	default:
		d.Status = "open"
	}
	b.fact("What", name)
	b.fact("From", titleWords(merchant))
	if !strings.HasPrefix(orderRef, "pay:") {
		b.fact("Order", orderRef)
	}
	b.fact("Paid", rupeesOf(amount))
	b.fact("Ordered", dayText(&ordered))
	b.fact("Expected by", dayText(expectedBy))
	b.fact("Delivered", dayText(delivered))
	b.fact("Return by", dayText(returnBy))
	b.fact("Warranty until", dayText(warranty))
	b.fact("Bought by", who(member))
	if verdict != nil {
		b.fact("You said", map[string]string{"kept": "Keeping it", "returning": "Returning it", "arrived": "It arrived",
			"not_arrived": "It didn't arrive", "dismissed": "Not needed"}[*verdict])
	}
	raws, err := idList(ctx, tx, `SELECT raw_event_id FROM order_email WHERE purchase_id = $1 ORDER BY sent_at`, id)
	if err != nil {
		return err
	}
	for i := range raws {
		b.event(&raws[i])
	}
	if entry != nil {
		b.group("The payment", []int64{*entry})
	}
	return nil
}

// titleWords: "amazon in" -> "Amazon In", as Postgres initcap does for the Coming up row.
func titleWords(s string) string {
	ws := strings.Fields(s)
	for i, w := range ws {
		ws[i] = strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
	}
	return strings.Join(ws, " ")
}
