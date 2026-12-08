package agent

import (
	"context"
	"encoding/json"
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

// Email drafts (package N4): when a money action needs the merchant or bank told (a charge disputed,
// a subscription cancelled, an order that never came, a return, a warranty claim, a missing
// statement), a card carries the email, written from the records by backend/drafts. Its button opens
// the phone's mail app with the draft filled in; the member edits and sends it there. Nothing is
// sent by the server and Gmail stays read-only.

// draftCard is the payload of a card carrying an email draft.
type draftCard struct {
	CardPayload
	Draft drafts.Draft `json:"draft"`
}

// postDraft puts a card with an email draft on the member's screen; key keeps it from being shown twice.
func postDraft(ctx context.Context, q db.Q, hh, member int64, key, title, intro string, d drafts.Draft, entryIDs []int64) (bool, error) {
	body := intro
	if d.To == "" {
		body += " Add the address: their app or website lists it under help or contact."
	}
	if len(d.Steps) > 0 {
		body += "\n\nIf that doesn't work:\n• " + strings.Join(d.Steps, "\n• ")
	}
	if entryIDs == nil {
		entryIDs = []int64{}
	}
	m := member
	return inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: KindInsight,
		DedupeKey: fmt.Sprintf("agent:%d:draft:%s", member, key), Title: title,
		Payload: draftCard{CardPayload{Body: body, EntryIDs: entryIDs, Key: "draft:" + key}, d}})
}

// signer is the member's name, to sign drafts with.
func signer(ctx context.Context, q db.Q, member int64) (string, error) {
	var n string
	err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1`, member).Scan(&n)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return n, err
}

// accountName is how an email names an account: "HDFC Bank card ending 4417".
func accountName(inst, last4, kind, vpa string) string {
	inst = strings.TrimSpace(inst)
	s := inst
	switch kind {
	case "card":
		s = strings.TrimSpace(inst + " card")
	case "bank":
		s = strings.TrimSpace(inst + " account")
	case "upi":
		if vpa != "" {
			return "UPI ID " + vpa
		}
		s = strings.TrimSpace(inst + " UPI account")
	case "wallet":
		s = strings.TrimSpace(inst + " wallet")
	}
	if s == "" {
		return ""
	}
	if last4 != "" {
		s += " ending " + last4
	}
	return s
}

// payment is what an entry says for a draft: when, from which account, the bank that holds it.
type payment struct {
	On                time.Time
	Narration         string
	Account, Bank     string
	AmountPaise       int64
	HasAccount, Found bool
}

// paymentOf reads one entry for a draft: its date, the registry account it moved through and the
// amount that left it.
func paymentOf(ctx context.Context, q db.Q, hh, entryID int64) (payment, error) {
	var p payment
	var inst, last4, kind, vpa *string
	var amt *int64
	err := q.QueryRow(ctx, `SELECT e.entry_date, e.narration, r.institution, r.last4, r.kind, r.vpa, -p.amount_paise
		FROM journal_entry e
		LEFT JOIN LATERAL (SELECT p.account_id, p.amount_paise FROM posting p JOIN account_registry r ON r.account_id = p.account_id
		  WHERE p.entry_id = e.id ORDER BY p.amount_paise LIMIT 1) p ON true
		LEFT JOIN account_registry r ON r.account_id = p.account_id
		WHERE e.id = $1 AND e.household_id = $2`, entryID, hh).Scan(&p.On, &p.Narration, &inst, &last4, &kind, &vpa, &amt)
	if err == pgx.ErrNoRows {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	p.Found = true
	if kind != nil {
		p.HasAccount = true
		p.Bank = deref(inst)
		p.Account = accountName(deref(inst), deref(last4), *kind, deref(vpa))
	}
	if amt != nil && *amt > 0 {
		p.AmountPaise = *amt
	}
	return p, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// draftCharge writes the email for a charge the member says is wrong: to the bank when they don't
// know it (why "not recognised"/"not mine"), else to the merchant. back is what is asked back.
func draftCharge(ctx context.Context, q db.Q, hh, member int64, merchant, why string, back int64, entryIDs []int64) (drafts.Draft, string, error) {
	f := drafts.Facts{Who: display(merchant), BackPaise: back, Count: len(entryIDs)}
	var err error
	if f.Signer, err = signer(ctx, q, member); err != nil {
		return drafts.Draft{}, "", err
	}
	var p payment
	if len(entryIDs) > 0 {
		if p, err = paymentOf(ctx, q, hh, entryIDs[len(entryIDs)-1]); err != nil {
			return drafts.Draft{}, "", err
		}
		f.On, f.AmountPaise, f.Account = p.On, p.AmountPaise, p.Account
	}
	if f.AmountPaise == 0 {
		f.AmountPaise = back
	}
	switch why {
	case "not recognised", "not mine", "not_mine":
		f.Who = p.Bank
		if f.Who == "" {
			f.Who = "my bank"
		}
		d, _ := drafts.Write(drafts.ReportUnauthorised, f)
		a, err := drafts.ForName(ctx, q, hh, &member, drafts.Words(p.Bank))
		d.Fill(a)
		return d, fmt.Sprintf("Here's an email to %s reporting the %s charge from %s.", f.Who, Rupees(f.AmountPaise), display(merchant)), err
	case "charged twice", "charged_twice":
		f.Why = drafts.ChargedTwice
	case "overcharged":
		f.Why = drafts.Overcharged
	case "charged after cancelling":
		f.Why = drafts.ChargedAfterCancel
	default:
		f.Why = why
	}
	d, _ := drafts.Write(drafts.DisputeCharge, f)
	a, err := drafts.ForName(ctx, q, hh, &member, drafts.Words(merchant))
	d.Fill(a)
	return d, fmt.Sprintf("Here's an email asking %s for %s back.", display(merchant), Rupees(back)), err
}

// postChargeDraft posts draftCharge's email as a card. It returns a sentence for the tap's answer.
func postChargeDraft(ctx context.Context, q db.Q, hh, member int64, merchant, why string, back int64, entryIDs []int64, key string) (string, error) {
	d, intro, err := draftCharge(ctx, q, hh, member, merchant, why, back, entryIDs)
	if err != nil {
		return "", err
	}
	title := fmt.Sprintf("Ask %s for %s back", display(merchant), Rupees(back))
	if d.Kind == drafts.ReportUnauthorised {
		title = "Report the " + display(merchant) + " charge to " + d.Label[len("Email "):]
	}
	if _, err := postDraft(ctx, q, hh, member, key, title, intro, d, entryIDs); err != nil {
		return "", err
	}
	return " The email is on your home screen.", nil
}

// draftCancel writes the cancellation email for a subscription (an obligation), from its last charge.
func draftCancel(ctx context.Context, q db.Q, hh, member, obligationID int64) (drafts.Draft, string, error) {
	name, err := subName(ctx, q, hh, obligationID)
	if err != nil {
		return drafts.Draft{}, "", err
	}
	f := drafts.Facts{Who: display(name)}
	if f.Signer, err = signer(ctx, q, member); err != nil {
		return drafts.Draft{}, "", err
	}
	var last int64
	err = q.QueryRow(ctx, `SELECT m.entry_id FROM obligation_match m JOIN journal_entry e ON e.id = m.entry_id
		WHERE m.obligation_id = $1 ORDER BY e.entry_date DESC, e.id DESC LIMIT 1`, obligationID).Scan(&last)
	if err != nil && err != pgx.ErrNoRows {
		return drafts.Draft{}, "", err
	}
	if last != 0 {
		p, err := paymentOf(ctx, q, hh, last)
		if err != nil {
			return drafts.Draft{}, "", err
		}
		f.On, f.AmountPaise, f.Account = p.On, p.AmountPaise, p.Account
	}
	d, _ := drafts.Write(drafts.CancelSubscription, f)
	a, err := drafts.ForName(ctx, q, hh, &member, drafts.Words(name))
	d.Fill(a)
	return d, fmt.Sprintf("If %s can't be cancelled in its app, send them this.", f.Who), err
}

func postCancelDraft(ctx context.Context, q db.Q, hh, member, obligationID int64) (string, error) {
	d, intro, err := draftCancel(ctx, q, hh, member, obligationID)
	if err != nil {
		return "", err
	}
	name := strings.TrimPrefix(d.Label, "Email ")
	if _, err := postDraft(ctx, q, hh, member, fmt.Sprintf("cancel:%d", obligationID), "Cancel "+name, intro, d, nil); err != nil {
		return "", err
	}
	return " There's a cancellation email on your home screen if you need it.", nil
}

// draftPurchase writes the chase, return or warranty email for a purchase.
func draftPurchase(ctx context.Context, q db.Q, hh, member int64, p purchaseRow, kind string) (drafts.Draft, error) {
	f := drafts.Facts{Who: display(p.Merchant), Item: p.Item, On: p.OrderedOn}
	if p.Ref != "" && !strings.HasPrefix(p.Ref, "pay:") {
		f.Ref = p.Ref
	}
	if p.AmountPaise != nil {
		f.AmountPaise = *p.AmountPaise
	}
	switch kind {
	case drafts.ReturnRequest:
		if p.ReturnBy != nil {
			f.Until = *p.ReturnBy
		}
	case drafts.WarrantyClaim:
		if p.WarrantyUntil != nil {
			f.Until = *p.WarrantyUntil
		}
	}
	var err error
	if f.Signer, err = signer(ctx, q, member); err != nil {
		return drafts.Draft{}, err
	}
	d, _ := drafts.Write(kind, f)
	a, err := drafts.ForPurchase(ctx, q, p.ID)
	if err != nil {
		return d, err
	}
	d.Fill(a)
	if d.To == "" || d.From == "" {
		a, err = drafts.ForName(ctx, q, hh, &member, drafts.Words(p.Merchant))
		d.Fill(a)
	}
	return d, err
}

func postPurchaseDraft(ctx context.Context, q db.Q, hh, member int64, p purchaseRow, kind string) (string, error) {
	d, err := draftPurchase(ctx, q, hh, member, p, kind)
	if err != nil {
		return "", err
	}
	title, intro := "", ""
	switch kind {
	case drafts.ChaseOrder:
		title, intro = fmt.Sprintf("Chase %s", p.what()), fmt.Sprintf("Here's an email asking %s to deliver it or refund you.", display(p.Merchant))
	case drafts.ReturnRequest:
		title, intro = fmt.Sprintf("Return %s", p.what()), "If the app won't take the return, send them this."
	default:
		title, intro = fmt.Sprintf("Warranty claim: %s", p.what()), "Say what's wrong and attach the invoice."
	}
	if _, err := postDraft(ctx, q, hh, member, fmt.Sprintf("%s:%d", kind, p.ID), title, intro, d, p.entryIDs()); err != nil {
		return "", err
	}
	return " The email is on your home screen.", nil
}

// draftStatement writes the statement request for a registry account.
func draftStatement(ctx context.Context, q db.Q, hh, member, registryID int64, since time.Time) (drafts.Draft, error) {
	var inst, kind string
	var last4, vpa *string
	if err := q.QueryRow(ctx, `SELECT institution, last4, kind, vpa FROM account_registry WHERE household_id = $1 AND id = $2`,
		hh, registryID).Scan(&inst, &last4, &kind, &vpa); err != nil {
		if err == pgx.ErrNoRows {
			return drafts.Draft{}, ErrNotFound
		}
		return drafts.Draft{}, err
	}
	f := drafts.Facts{Who: inst, Account: accountName(inst, deref(last4), kind, deref(vpa)), Since: since}
	var err error
	if f.Signer, err = signer(ctx, q, member); err != nil {
		return drafts.Draft{}, err
	}
	d, _ := drafts.Write(drafts.RequestStatement, f)
	a, err := drafts.ForName(ctx, q, hh, &member, drafts.Words(inst))
	d.Fill(a)
	return d, err
}

// StatementReview counts one missing-statement pass.
type StatementReview struct {
	Cards int `json:"cards"`
}

// statementGapDays: an account whose statements came before and none came for this long, while it
// is still in use, gets a card with a request to the bank.
const statementGapDays = 45

// ReviewStatements posts "statement missing" cards (to the account's owner) with a request email.
// Only accounts that had statements before count, so a bank that never sends them isn't nagged; an
// open locked/unmatched statement item means one did arrive, so nothing is posted then.
func ReviewStatements(ctx context.Context, sys *pgxpool.Pool, hh int64, now time.Time) (StatementReview, error) {
	var res StatementReview
	var waiting bool
	if err := sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_item WHERE household_id = $1 AND status = 'open'
		AND kind IN ('statement_locked', 'statement_unmatched', 'statement_unreadable'))`, hh).Scan(&waiting); err != nil || waiting {
		return res, err
	}
	type gap struct {
		id, owner      int64
		inst, last4    string
		kind           string
		lastTo, lastAt time.Time
	}
	rows, err := sys.Query(ctx, `SELECT r.id, r.legal_owner_member_id, r.institution, COALESCE(r.last4, ''), r.kind,
		  COALESCE(max(si.period_to), max(si.imported_at)::date), max(si.imported_at)
		FROM account_registry r JOIN statement_import si ON si.registry_id = r.id
		WHERE r.household_id = $1 AND r.kind IN ('bank', 'card') AND r.archived_at IS NULL
		GROUP BY r.id
		HAVING max(si.imported_at) < $2::timestamptz - make_interval(days => $3)
		  AND EXISTS (SELECT 1 FROM posting p JOIN journal_entry e ON e.id = p.entry_id WHERE p.account_id = r.account_id
		    AND e.entry_date > ($2::timestamptz - interval '30 days')::date)
		  AND NOT EXISTS (SELECT 1 FROM card_statement c WHERE c.registry_id = r.id
		    AND c.created_at > $2::timestamptz - make_interval(days => $3))
		ORDER BY r.id`, hh, now, statementGapDays)
	if err != nil {
		return res, err
	}
	gaps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (gap, error) {
		var g gap
		return g, r.Scan(&g.id, &g.owner, &g.inst, &g.last4, &g.kind, &g.lastTo, &g.lastAt)
	})
	if err != nil {
		return res, err
	}
	for _, g := range gaps {
		since := g.lastTo.AddDate(0, 0, 1)
		d, err := draftStatement(ctx, sys, hh, g.owner, g.id, since)
		if err != nil {
			return res, err
		}
		name := accountName(g.inst, g.last4, g.kind, "")
		isNew, err := postDraft(ctx, sys, hh, g.owner, fmt.Sprintf("statement:%d:%s", g.id, g.lastAt.Format("2006-01-02")),
			"No statement for "+name+" since "+g.lastTo.Format("2 Jan"),
			fmt.Sprintf("The last one covered up to %s. Ask %s to email it, or upload it from net banking.",
				g.lastTo.Format("2 Jan"), orWord(g.inst, "the bank")), d, nil)
		if err != nil {
			return res, err
		}
		if isNew {
			res.Cards++
		}
	}
	return res, nil
}

func orWord(s, or string) string {
	if strings.TrimSpace(s) == "" {
		return or
	}
	return s
}

var draftTool = router.Tool{Name: "draft_email", Description: "Put an email on the member's home screen, ready to " +
	"open in their phone's mail app, where they edit and send it themselves (nothing is sent for them). Written from " +
	"the records, never by you. Kinds: dispute_charge (entry_id + why: charged_twice, overcharged or " +
	"charged_after_cancelling; to the merchant), report_unauthorised (entry_id; to the bank, for a charge they don't " +
	"know), cancel_subscription (obligation_id from list_subscriptions), request_statement (account: part of the " +
	"account's name or its last 4 digits; since: YYYY-MM-DD), chase_order, return_request, warranty_claim (purchase_id " +
	"from list_purchases). Only when the member asked for the email or agreed to it. Can be undone.",
	Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["kind"], "properties": {
  "kind": {"type": "string", "enum": ["dispute_charge", "report_unauthorised", "cancel_subscription", "request_statement", "chase_order", "return_request", "warranty_claim"]},
  "entry_id": {"type": "integer"},
  "why": {"type": "string", "enum": ["charged_twice", "overcharged", "charged_after_cancelling"]},
  "obligation_id": {"type": "integer"},
  "purchase_id": {"type": "integer"},
  "account": {"type": "string"},
  "since": {"type": "string"}}}`)}

// draftCall is the model's draft_email. Amounts come from the records; every lookup runs under the
// member's row-level security first, so a draft only names what they can see.
func (s *session) draftCall(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Kind         string `json:"kind"`
		EntryID      int64  `json:"entry_id"`
		Why          string `json:"why"`
		ObligationID int64  `json:"obligation_id"`
		PurchaseID   int64  `json:"purchase_id"`
		Account      string `json:"account"`
		Since        string `json:"since"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	need := func(ok bool, what string) error {
		if !ok {
			return fmt.Errorf("%w: %s needs %s", ErrInvalid, in.Kind, what)
		}
		return nil
	}
	posted := func(key, title, intro string, d drafts.Draft, entries []int64) (any, error) {
		var out any
		err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
			isNew, err := postDraft(ctx, tx, s.hh, s.member, key, title, intro, d, entries)
			if err != nil {
				return err
			}
			if !isNew {
				out = map[string]any{"done": "already on the member's screen"}
				return nil
			}
			var id int64
			if err := tx.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2`,
				s.hh, fmt.Sprintf("agent:%d:draft:%s", s.member, key)).Scan(&id); err != nil {
				return err
			}
			aid, err := s.logAction(ctx, tx, "draft_email", in, "Email draft: "+title, map[string]any{"dismiss_inbox": id})
			out = map[string]any{"done": "on the member's home screen", "title": title, "to": d.To, "subject": d.Subject, "action_id": aid}
			return err
		})
		return out, err
	}
	switch in.Kind {
	case drafts.DisputeCharge, drafts.ReportUnauthorised:
		if err := need(in.EntryID > 0, "entry_id"); err != nil {
			return nil, err
		}
		t, err := s.txn(ctx, in.EntryID)
		if err != nil {
			return nil, err
		}
		why := "not mine"
		back := t.AmountPaise
		if in.Kind == drafts.DisputeCharge {
			if err := need(in.Why != "", "why"); err != nil {
				return nil, err
			}
			why = strings.ReplaceAll(in.Why, "_", " ")
			if in.Why == "overcharged" {
				back = 0
				txns, _ := s.load(ctx, s.today().AddDate(0, -6, -flagSince), s.today().AddDate(0, 0, 1))
				for _, f := range Detect(txns, t.Date, s.today()) {
					if f.Kind == "unusual_amount" && len(f.EntryIDs) == 1 && f.EntryIDs[0] == t.EntryID {
						back = f.expect
					}
				}
				if back == 0 {
					return nil, fmt.Errorf("this payment isn't far above the payee's usual; ask what they expect back, or use charged_twice")
				}
			}
		}
		d, intro, err := draftCharge(ctx, s.sys, s.hh, s.member, Merchant(t.Narration), why, back, []int64{t.EntryID})
		if err != nil {
			return nil, err
		}
		title := fmt.Sprintf("Ask %s for %s back", display(Merchant(t.Narration)), Rupees(back))
		if d.Kind == drafts.ReportUnauthorised {
			title = "Report the " + display(Merchant(t.Narration)) + " charge"
		}
		return posted(fmt.Sprintf("%s:%d", in.Kind, t.EntryID), title, intro, d, []int64{t.EntryID})
	case drafts.CancelSubscription:
		if err := need(in.ObligationID > 0, "obligation_id"); err != nil {
			return nil, err
		}
		if err := s.canSee(ctx, `SELECT EXISTS (SELECT 1 FROM obligation WHERE id = $1 AND kind = 'subscription')`, in.ObligationID); err != nil {
			return nil, err
		}
		d, intro, err := draftCancel(ctx, s.sys, s.hh, s.member, in.ObligationID)
		if err != nil {
			return nil, err
		}
		return posted(fmt.Sprintf("cancel:%d", in.ObligationID), "Cancel "+strings.TrimPrefix(d.Label, "Email "), intro, d, nil)
	case drafts.ChaseOrder, drafts.ReturnRequest, drafts.WarrantyClaim:
		if err := need(in.PurchaseID > 0, "purchase_id"); err != nil {
			return nil, err
		}
		var list []purchaseRow
		err := s.asMember(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, purchaseSelect+` WHERE p.id = $1`, in.PurchaseID)
			if err != nil {
				return err
			}
			list, err = scanPurchases(rows)
			return err
		})
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%w: no purchase %d the member can see", ErrInvalid, in.PurchaseID)
		}
		p := list[0]
		d, err := draftPurchase(ctx, s.sys, s.hh, s.member, p, in.Kind)
		if err != nil {
			return nil, err
		}
		title := map[string]string{drafts.ChaseOrder: "Chase ", drafts.ReturnRequest: "Return ", drafts.WarrantyClaim: "Warranty claim: "}[in.Kind] + p.what()
		return posted(fmt.Sprintf("%s:%d", in.Kind, p.ID), title, "Ready to send from your mail app.", d, p.entryIDs())
	case drafts.RequestStatement:
		if err := need(strings.TrimSpace(in.Account) != "", "account"); err != nil {
			return nil, err
		}
		var ids []int64
		err := s.asMember(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id FROM account_registry WHERE household_id = $1 AND archived_at IS NULL
				AND (institution ILIKE '%' || $2 || '%' OR COALESCE(nickname, '') ILIKE '%' || $2 || '%' OR last4 = $2) ORDER BY id`,
				s.hh, strings.TrimSpace(in.Account))
			if err != nil {
				return err
			}
			ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
			return err
		})
		if err != nil {
			return nil, err
		}
		if len(ids) != 1 {
			return nil, fmt.Errorf("%w: %d accounts match %q; use the last 4 digits", ErrInvalid, len(ids), in.Account)
		}
		var since time.Time
		if in.Since != "" {
			if since, err = time.Parse("2006-01-02", in.Since); err != nil {
				return nil, fmt.Errorf("%w: since must be YYYY-MM-DD", ErrInvalid)
			}
		}
		d, err := draftStatement(ctx, s.sys, s.hh, s.member, ids[0], since)
		if err != nil {
			return nil, err
		}
		return posted(fmt.Sprintf("statement:%d:%s", ids[0], s.today().Format("2006-01-02")), "Ask "+orWord(d.Label[len("Email "):], "the bank")+" for a statement",
			"Ready to send from your mail app.", d, nil)
	}
	return nil, fmt.Errorf("%w: unknown kind %q", ErrInvalid, in.Kind)
}

// txn is one spend the member can see, from the last six months.
func (s *session) txn(ctx context.Context, entryID int64) (Txn, error) {
	txns, err := s.load(ctx, s.today().AddDate(0, -6, -flagSince), s.today().AddDate(0, 0, 1))
	if err != nil {
		return Txn{}, err
	}
	for _, t := range txns {
		if t.EntryID == entryID && t.Kind == "spend" {
			return t, nil
		}
	}
	return Txn{}, fmt.Errorf("%w: no payment %d in the last six months the member can see", ErrInvalid, entryID)
}

// canSee runs an EXISTS query as the member and fails when it is false.
func (s *session) canSee(ctx context.Context, sql string, args ...any) error {
	var ok bool
	if err := s.asMember(ctx, func(tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(&ok) }); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: not something the member can see", ErrInvalid)
	}
	return nil
}
