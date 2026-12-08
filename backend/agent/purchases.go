package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/drafts"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Returns, warranties and orders that never came (package C3), without a model. backend/orders reads
// order, shipping, delivery and invoice emails into purchases linked to the payment; here they become
// cards for the member whose mailbox got them: a return window closing, a warranty ending, and an
// order paid for with no delivery email from a merchant that sends them. Taps are handled here; words
// go to the model, which has list_purchases and expect_refund.

// Card flag kinds and options.
const (
	KindPurchaseReturn      = "purchase_return"
	KindPurchaseWarranty    = "purchase_warranty"
	KindPurchaseUndelivered = "purchase_undelivered"

	PurchaseKeep     = "Keeping it"
	PurchaseReturn   = "Returning it"
	PurchaseNoted    = "Got it"
	PurchaseArrived  = "It arrived"
	PurchaseNotCame  = "Never came"
	returnSoonDays   = 2  // remind this many days before a return window closes
	warrantySoonDays = 30 // and this many before a warranty ends
	undeliveredGrace = 3  // days after the expected delivery before asking
	undeliveredDays  = 14 // without an expected date, days after the order
	undeliveredSince = 60 // orders older than this are never asked about
)

// purchaseRow is one purchase with its effective dates.
type purchaseRow struct {
	ID                           int64
	Member                       *int64
	Merchant, Ref, Item          string
	AmountPaise                  *int64
	EntryID                      *int64
	PaidOn                       *time.Time
	OrderedOn                    time.Time
	ExpectedBy, DeliveredOn      *time.Time
	CancelledOn                  *time.Time
	ReturnBy, WarrantyUntil      *time.Time
	Verdict                      string
	MerchantDelivers, ProposalOK bool
}

const warrantyExpr = `coalesce(p.warranty_until, (coalesce(p.delivered_on, p.ordered_on) + make_interval(months => p.warranty_months))::date)`

const purchaseSelect = `SELECT p.id, p.member_id, p.merchant, p.order_ref, coalesce(p.item, ''), p.amount_paise, t.entry_id, t.occurred_on,
	  p.ordered_on, p.expected_by, p.delivered_on, p.cancelled_on,
	  coalesce(p.return_by, p.delivered_on + p.return_days),
	  ` + warrantyExpr + `,
	  coalesce(p.verdict, ''),
	  EXISTS (SELECT 1 FROM purchase d WHERE d.household_id = p.household_id AND d.merchant = p.merchant AND d.id <> p.id AND d.delivered_on IS NOT NULL),
	  t.id IS NOT NULL
	FROM purchase p LEFT JOIN txn_proposal t ON t.id = p.proposal_id AND t.status <> 'rejected'`

func scanPurchases(rows pgx.Rows) ([]purchaseRow, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (purchaseRow, error) {
		var p purchaseRow
		return p, r.Scan(&p.ID, &p.Member, &p.Merchant, &p.Ref, &p.Item, &p.AmountPaise, &p.EntryID, &p.PaidOn, &p.OrderedOn,
			&p.ExpectedBy, &p.DeliveredOn, &p.CancelledOn, &p.ReturnBy, &p.WarrantyUntil, &p.Verdict, &p.MerchantDelivers, &p.ProposalOK)
	})
}

// what names the purchase: the item, else the merchant's order.
func (p purchaseRow) what() string {
	if p.Item != "" {
		item := p.Item
		if len(item) > 50 {
			item = strings.TrimSpace(item[:47]) + "..."
		}
		return item
	}
	return display(p.Merchant) + " order"
}

// paid says what was paid and when, for a card body.
func (p purchaseRow) paid() string {
	s := display(p.Merchant)
	if p.Ref != "" && !strings.HasPrefix(p.Ref, "pay:") {
		s += " order " + p.Ref
	}
	if p.AmountPaise != nil {
		s += ", " + Rupees(*p.AmountPaise)
	}
	on := p.OrderedOn
	if p.PaidOn != nil {
		on = *p.PaidOn
	}
	return s + " on " + on.Format("2 Jan 2006")
}

func (p purchaseRow) entryIDs() []int64 {
	if p.EntryID != nil {
		return []int64{*p.EntryID}
	}
	return []int64{}
}

// PurchaseReview counts one review pass.
type PurchaseReview struct {
	Cards int `json:"cards"`
}

// ReviewPurchases posts return, warranty and not-delivered cards. /tick runs it with the obligations
// pass; each card's key keeps it from being posted twice.
func ReviewPurchases(ctx context.Context, sys *pgxpool.Pool, hh int64, now time.Time) (PurchaseReview, error) {
	var res PurchaseReview
	n := now.In(IST)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	rows, err := sys.Query(ctx, purchaseSelect+` WHERE p.household_id = $1 AND p.member_id IS NOT NULL AND p.cancelled_on IS NULL
		AND coalesce(p.verdict, '') NOT IN ('returning', 'dismissed') ORDER BY p.id`, hh)
	if err != nil {
		return res, err
	}
	list, err := scanPurchases(rows)
	if err != nil {
		return res, err
	}
	days := func(t time.Time) int { return int(t.Sub(today).Hours() / 24) }
	post := func(p purchaseRow, key, kind, title, body string, opts []string, d *drafts.Draft) error {
		isNew, err := inbox.Open(ctx, sys, inbox.Item{HouseholdID: hh, MemberID: p.Member, Kind: KindQuestion,
			DedupeKey: fmt.Sprintf("agent:%d:%s", *p.Member, key), Title: title,
			Payload: struct {
				CardPayload
				Flag  Flag          `json:"flag"`
				Draft *drafts.Draft `json:"draft,omitempty"`
			}{CardPayload{Body: body, EntryIDs: p.entryIDs(), Options: opts, Key: key},
				Flag{Kind: kind, Merchant: p.Merchant, EntryIDs: p.entryIDs(), PurchaseID: p.ID}, d}})
		if isNew {
			res.Cards++
		}
		return err
	}
	for _, p := range list {
		// The return window closing, unless they said they keep it.
		if p.ReturnBy != nil && p.Verdict != "kept" {
			if d := days(*p.ReturnBy); d >= 0 && d <= returnSoonDays {
				when := map[int]string{0: "today", 1: "tomorrow"}[d]
				if when == "" {
					when = "on " + p.ReturnBy.Format("Mon 2 Jan")
				}
				if err := post(p, fmt.Sprintf("return:%d", p.ID), KindPurchaseReturn, fmt.Sprintf("Return window for %s closes %s", p.what(), when),
					fmt.Sprintf("%s. After %s it can't be returned. Keeping it?", p.paid(), p.ReturnBy.Format("2 Jan")),
					[]string{PurchaseKeep, PurchaseReturn}, nil); err != nil {
					return res, err
				}
			}
		}
		// A warranty ending within a month.
		if p.WarrantyUntil != nil {
			if d := days(*p.WarrantyUntil); d >= 0 && d <= warrantySoonDays {
				// The card carries the claim email, for when something is wrong with it.
				claim, err := draftPurchase(ctx, sys, hh, *p.Member, p, drafts.WarrantyClaim)
				if err != nil {
					return res, err
				}
				if err := post(p, fmt.Sprintf("warranty:%d:%s", p.ID, p.WarrantyUntil.Format("2006-01-02")), KindPurchaseWarranty,
					fmt.Sprintf("Warranty on %s ends %s", p.what(), p.WarrantyUntil.Format("2 Jan")),
					fmt.Sprintf("Bought from %s. If anything is wrong with it, claim before %s; the order email has the invoice.",
						p.paid(), p.WarrantyUntil.Format("2 Jan 2006")), []string{PurchaseNoted}, &claim); err != nil {
					return res, err
				}
			}
		}
		// Paid for, from a merchant that sends delivery emails, and none came.
		if p.ProposalOK && p.DeliveredOn == nil && p.Verdict == "" && p.MerchantDelivers && days(p.OrderedOn) >= -undeliveredSince {
			due := p.OrderedOn.AddDate(0, 0, undeliveredDays)
			if p.ExpectedBy != nil {
				due = p.ExpectedBy.AddDate(0, 0, undeliveredGrace)
			}
			if today.After(due) {
				body := p.paid() + ". I haven't seen a delivery email"
				if p.ExpectedBy != nil {
					body += "; it was due " + p.ExpectedBy.Format("2 Jan")
				}
				if err := post(p, fmt.Sprintf("undelivered:%d", p.ID), KindPurchaseUndelivered, fmt.Sprintf("Did %s arrive?", p.what()),
					body+".", []string{PurchaseArrived, PurchaseNotCame}, nil); err != nil {
					return res, err
				}
			}
		}
	}
	return res, nil
}

// answerPurchase handles a tap on a purchase card. ok is false when the option isn't the card's.
func (a *Agent) answerPurchase(ctx context.Context, hh, member, itemID int64, card flagCard, option string) (Answer, bool, error) {
	f := *card.Flag
	s := a.session(hh, member, 0)
	var done string
	err := db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, purchaseSelect+` WHERE p.household_id = $1 AND p.id = $2`, hh, f.PurchaseID)
		if err != nil {
			return err
		}
		list, err := scanPurchases(rows)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return ErrNotFound
		}
		p := list[0]
		set := func(v string) error {
			_, err := tx.Exec(ctx, `UPDATE purchase SET verdict = $2, verdict_at = now(), updated_at = now() WHERE id = $1`, p.ID, v)
			return err
		}
		refund := func(why string) (string, error) {
			if p.AmountPaise == nil {
				return "", nil
			}
			_, due, err := s.expectRefund(ctx, tx, p.Merchant, *p.AmountPaise, why, fmt.Sprintf("purchase:%d", p.ID), p.entryIDs())
			return fmt.Sprintf(" I'll watch for %s back by %s.", Rupees(*p.AmountPaise), due.Format("2 Jan")), err
		}
		email := func(kind string) error {
			w, err := postPurchaseDraft(ctx, tx, hh, member, p, kind)
			done += w
			return err
		}
		switch {
		case f.Kind == KindPurchaseReturn && option == PurchaseKeep:
			done = "Noted, keeping it."
			return set("kept")
		case f.Kind == KindPurchaseReturn && option == PurchaseReturn:
			w, err := refund("returned")
			if err != nil {
				return err
			}
			done = fmt.Sprintf("Request the return in the %s app or website", display(p.Merchant))
			if p.ReturnBy != nil {
				done += " by " + p.ReturnBy.Format("2 Jan")
			}
			done += "." + w
			if err := email(drafts.ReturnRequest); err != nil {
				return err
			}
			return set("returning")
		case f.Kind == KindPurchaseWarranty && option == PurchaseNoted:
			done = "OK."
			return nil
		case f.Kind == KindPurchaseUndelivered && option == PurchaseArrived:
			done = "Good, noted."
			return set("arrived")
		case f.Kind == KindPurchaseUndelivered && option == PurchaseNotCame:
			w, err := refund("not delivered")
			if err != nil {
				return err
			}
			done = fmt.Sprintf("Raise it with %s", display(p.Merchant))
			if p.Ref != "" && !strings.HasPrefix(p.Ref, "pay:") {
				done += " (order " + p.Ref + ")"
			}
			done += ": they should deliver it or refund you." + w
			if err := email(drafts.ChaseOrder); err != nil {
				return err
			}
			return set("not_arrived")
		}
		return errNotOption
	})
	if err == errNotOption {
		return Answer{}, false, nil
	}
	if err != nil {
		return Answer{}, true, err
	}
	return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, option, done)
}

var purchaseTool = router.Tool{Name: "list_purchases", Description: "Things the member bought online, read from order, " +
	"shipping, delivery and invoice emails and linked to the payment (entry_id): merchant, item, order number, amount, " +
	"ordered, expected and delivered dates, whether it was cancelled, the last day to return it and when its warranty " +
	"ends (with days left), and what the member said (kept, returning, arrived, not_arrived). For \"can I still return " +
	"X\", \"is my phone under warranty\", \"did my order come\". A refund for a return or an order that never came is " +
	"expect_refund.", Schema: noArgs()}

// purchases is list_purchases, under the member's row-level security: the last year's orders and
// any older one still under warranty.
func (s *session) purchases(ctx context.Context) (any, error) {
	out := []map[string]any{}
	today := s.today()
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, purchaseSelect+` WHERE p.ordered_on >= $1::date OR `+warrantyExpr+` >= $2::date
			ORDER BY p.ordered_on DESC, p.id DESC LIMIT 60`, today.AddDate(-1, 0, 0).Format("2006-01-02"), today.Format("2006-01-02"))
		if err != nil {
			return err
		}
		list, err := scanPurchases(rows)
		if err != nil {
			return err
		}
		day := func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return t.Format("2006-01-02")
		}
		for _, p := range list {
			m := map[string]any{"purchase_id": p.ID, "merchant": display(p.Merchant), "ordered_on": p.OrderedOn.Format("2006-01-02")}
			put := func(k string, v any, ok bool) {
				if ok {
					m[k] = v
				}
			}
			put("item", p.Item, p.Item != "")
			put("order_ref", p.Ref, !strings.HasPrefix(p.Ref, "pay:"))
			put("amount", Rupees(derefOr(p.AmountPaise)), p.AmountPaise != nil)
			put("entry_id", derefOr(p.EntryID), p.EntryID != nil)
			put("expected_by", day(p.ExpectedBy), p.ExpectedBy != nil && p.DeliveredOn == nil)
			put("delivered_on", day(p.DeliveredOn), p.DeliveredOn != nil)
			put("cancelled_on", day(p.CancelledOn), p.CancelledOn != nil)
			put("member_said", p.Verdict, p.Verdict != "")
			if p.ReturnBy != nil {
				m["return_by"], m["return_days_left"] = day(p.ReturnBy), int(p.ReturnBy.Sub(today).Hours()/24)
			}
			if p.WarrantyUntil != nil {
				m["warranty_until"], m["warranty_days_left"] = day(p.WarrantyUntil), int(p.WarrantyUntil.Sub(today).Hours()/24)
			}
			out = append(out, m)
		}
		return nil
	})
	return map[string]any{"purchases": out}, err
}

func derefOr(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
