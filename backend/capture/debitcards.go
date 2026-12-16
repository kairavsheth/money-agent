package capture

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/debitcard"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// DebitCardResult is what one DebitCards run did.
type DebitCardResult struct {
	Rekinded int `json:"accounts_rekinded"` // registered as the wrong kind, fixed in place
	Merged   int `json:"accounts_merged"`   // a wrong-kind duplicate whose payments moved to the right one
	Settled  int `json:"held_settled"`      // debit card payments booked to their bank account
	Asked    int `json:"held_asked"`        // "which account?" cards opened
}

// heldAskAfter: how long a debit card payment waits for its bank's alert or statement line before
// the member is asked which account paid it (Kairav's choice 2026-12-16: hold, ask only without proof).
const heldAskAfter = 7 * 24 * time.Hour

// DebitCards runs with the family job: it fixes accounts registered as the wrong kind (a debit card
// as a credit card, a bank account as a card), books held debit card payments that now have proof,
// and asks about the ones that waited too long. q must be the owner role, in a transaction.
func DebitCards(ctx context.Context, q db.Q, hh int64, now time.Time) (DebitCardResult, error) {
	var r DebitCardResult
	if err := fixKinds(ctx, q, hh, now, &r); err != nil {
		return r, fmt.Errorf("fix kinds: %w", err)
	}
	rows, err := q.Query(ctx, `SELECT p.id, p.registry_id, p.created_at, p.amount_paise, p.direction, p.occurred_on,
			COALESCE(p.counterparty, ''), c.institution, COALESCE(c.last4, ''),
			COALESCE((SELECT x.member_id FROM account_access x WHERE x.registry_id = c.id AND x.role = 'manager' ORDER BY x.member_id LIMIT 1),
				c.legal_owner_member_id)
		FROM txn_proposal p JOIN account_registry c ON c.id = p.registry_id AND c.kind = 'debit_card'
		WHERE p.household_id = $1 AND p.status <> 'rejected' ORDER BY p.id`, hh)
	if err != nil {
		return r, err
	}
	type held struct {
		id, card, amount, asker int64
		created, on             time.Time
		direction, payee        string
		inst, last4             string
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (held, error) {
		var h held
		err := row.Scan(&h.id, &h.card, &h.created, &h.amount, &h.direction, &h.on, &h.payee, &h.inst, &h.last4, &h.asker)
		return h, err
	})
	if err != nil {
		return r, err
	}
	for _, h := range list {
		links, err := debitcard.Links(ctx, q, h.card)
		if err != nil {
			return r, err
		}
		if len(links) == 1 {
			ok, err := debitcard.Settle(ctx, q, hh, h.id, links[0], "debit_card", now)
			if err != nil {
				return r, err
			}
			if ok {
				r.Settled++
			}
			continue
		}
		ok, err := debitcard.SettleFromStatement(ctx, q, hh, h.id, now)
		if err != nil {
			return r, err
		}
		if ok {
			r.Settled++
			continue
		}
		// No linked account yet: the card's own "which account does it draw from?" asks first.
		if len(links) == 0 || now.Sub(h.created) < heldAskAfter {
			continue
		}
		what := "₹" + rupees(h.amount)
		if h.payee != "" {
			what += " at " + h.payee
		}
		choices, err := bankChoices(ctx, q, hh, h.asker, h.inst, links)
		if err != nil {
			return r, err
		}
		opened, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &h.asker, Kind: "debit_card_paid_from",
			DedupeKey: fmt.Sprintf("debit_card_paid_from:%d", h.id),
			Title: fmt.Sprintf("Which account did %s on %s (%s) come from?", what, debitcard.Label(h.inst, h.last4),
				h.on.Format("2 Jan")),
			Payload: map[string]any{"proposal_id": h.id, "card_registry_id": h.card, "choices": choices}})
		if err != nil {
			return r, err
		}
		if opened {
			r.Asked++
		}
	}
	return r, nil
}

func rupees(paise int64) string {
	if paise%100 == 0 {
		return fmt.Sprint(paise / 100)
	}
	return fmt.Sprintf("%d.%02d", paise/100, paise%100)
}

// fixKinds: before debit cards existed, the readers called a debit card "card" (so its number
// became a credit card), and a model sometimes read "Account Number XX9260" as a card. An account
// registered from messages and never confirmed, whose every message calls it something else, is
// changed to that kind (a confirmed one only from credit card to debit card); when the right one already exists, its payments move there (only while none
// is posted on the wrong one) and the wrong one is set aside.
func fixKinds(ctx context.Context, q db.Q, hh int64, now time.Time, r *DebitCardResult) error {
	rows, err := q.Query(ctx, `SELECT g.verified_at IS NOT NULL, g.id, g.kind, g.institution, g.last4, g.account_id, g.legal_owner_member_id,
			array_agg(e.body_redacted ORDER BY p.id), (array_agg(e.sender ORDER BY p.id))[1]
		FROM account_registry g JOIN txn_proposal p ON p.registry_id = g.id JOIN raw_event e ON e.id = p.raw_event_id
		WHERE g.household_id = $1 AND g.kind IN ('bank','card') AND g.last4 IS NOT NULL
		  AND g.archived_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM statement_import s WHERE s.registry_id = g.id)
		  AND NOT EXISTS (SELECT 1 FROM card_statement s WHERE s.registry_id = g.id)
		  AND NOT EXISTS (SELECT 1 FROM debit_card_link l WHERE l.bank_registry_id = g.id)
		GROUP BY g.id ORDER BY g.id`, hh)
	if err != nil {
		return err
	}
	type reg struct {
		verified          bool
		id, acc, owner    int64
		kind, inst, last4 string
		texts             []string
		sender            *string
	}
	regs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (reg, error) {
		var g reg
		err := row.Scan(&g.verified, &g.id, &g.kind, &g.inst, &g.last4, &g.acc, &g.owner, &g.texts, &g.sender)
		return g, err
	})
	if err != nil {
		return err
	}
	for _, g := range regs {
		want := ""
		for _, t := range g.texts {
			k := namedKind(t, Parsed{AccountLast4: g.last4, AccountKind: g.kind})
			if want != "" && k != want {
				want = ""
				break
			}
			want = k
		}
		if want == "" || want == g.kind || (want != "bank" && want != "card" && want != "debit_card") {
			continue
		}
		// A member who confirmed the account may have set its kind themselves; only "it's a debit
		// card, not a credit card" is fixed then, since nobody could say that before.
		if g.verified && !(g.kind == "card" && want == "debit_card") {
			continue
		}
		var twin *int64
		if err := q.QueryRow(ctx, `SELECT id FROM account_registry WHERE household_id = $1 AND kind = $2
			AND institution = $3 AND last4 = $4 AND archived_at IS NULL ORDER BY id LIMIT 1`,
			hh, want, g.inst, g.last4).Scan(&twin); err != nil && err != pgx.ErrNoRows {
			return err
		}
		if twin != nil {
			var posted bool
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM posting WHERE account_id = $1)`, g.acc).Scan(&posted); err != nil {
				return err
			}
			if posted {
				continue
			}
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET registry_id = $2,
				card_registry_id = CASE WHEN $3 = 'debit_card' THEN $2 ELSE card_registry_id END
				WHERE registry_id = $1`, g.id, *twin, want); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `UPDATE account_registry SET archived_at = $2 WHERE id = $1`, g.id, now); err != nil {
				return err
			}
			if err := resolvePrompts(ctx, q, hh, g.id, now); err != nil {
				return err
			}
			r.Merged++
			continue
		}
		name := map[string]string{"bank": "Assets:Bank:", "card": "Liabilities:Card:", "debit_card": "Assets:DebitCard:"}[want] +
			ledger.Component(g.inst) + "-" + g.last4
		ledgerKind := "asset"
		if want == "card" {
			ledgerKind = "liability"
		}
		var taken bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE household_id = $1 AND name = $2 AND id <> $3)`,
			hh, name, g.acc).Scan(&taken); err != nil {
			return err
		}
		if taken {
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE account_registry SET kind = $2 WHERE id = $1`, g.id, want); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE account SET name = $2, kind = $3 WHERE id = $1`, g.acc, name, ledgerKind); err != nil {
			return err
		}
		if want == "debit_card" {
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET card_registry_id = $1 WHERE registry_id = $1`, g.id); err != nil {
				return err
			}
		}
		if err := resolvePrompts(ctx, q, hh, g.id, now); err != nil {
			return err
		}
		sender := ""
		if g.sender != nil {
			sender = *g.sender
		}
		if want == "debit_card" {
			err = askDrawsFromKey(ctx, q, hh, g.owner, g.id, g.inst, g.last4, sender, fmt.Sprintf("registry:debit:%d", g.id))
		} else {
			_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &g.owner, Kind: "registry_prompt",
				DedupeKey: fmt.Sprintf("registry:rekind:%d", g.id),
				Title:     fmt.Sprintf("Added %s account ending %s (from %s). Check it's yours and who uses it.", g.inst, g.last4, sender),
				Payload: map[string]any{"registry_id": g.id, "sender": sender, "last4": g.last4, "kind": want,
					"institution": g.inst, "auto_registered": true}})
		}
		if err != nil {
			return err
		}
		r.Rekinded++
	}
	return nil
}

func resolvePrompts(ctx context.Context, q db.Q, hh, reg int64, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = $3
		WHERE household_id = $1 AND kind = 'registry_prompt' AND status = 'open' AND (payload->>'registry_id')::bigint = $2`,
		hh, reg, now)
	return err
}
