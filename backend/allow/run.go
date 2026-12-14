package allow

import (
	"context"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// Result counts one pass.
type Result struct {
	Instalments int `json:"instalments"` // pocket money that fell due (cards to the payer)
	Paid        int `json:"paid"`        // requests closed by a payment read from the sources
	Budget      int `json:"budget"`      // budget cards opened
}

// Run is the family job's pass: this period's pocket money falls due, payments close open requests,
// and members near or past their pocket-money budget hear about it. Idempotent.
func Run(ctx context.Context, q db.Q, hh int64, now time.Time) (Result, error) {
	var res Result
	var err error
	if res.Instalments, err = due(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("instalments: %w", err)
	}
	if res.Paid, err = matchPayments(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("payments: %w", err)
	}
	if res.Budget, err = budgets(ctx, q, hh, now); err != nil {
		return res, fmt.Errorf("budgets: %w", err)
	}
	return res, nil
}

type standing struct {
	id, member, payer, amount int64
	period                    string
	day                       int
	starts                    time.Time
	budget                    *int64
	note                      *string
}

func active(ctx context.Context, q db.Q, hh int64) ([]standing, error) {
	rows, err := q.Query(ctx, `SELECT id, member_id, payer_member_id, amount_paise, period, day, starts_on, budget_paise, note
		FROM allowance WHERE household_id = $1 AND status = 'active' ORDER BY id`, hh)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (standing, error) {
		var a standing
		err := r.Scan(&a.id, &a.member, &a.payer, &a.amount, &a.period, &a.day, &a.starts, &a.budget, &a.note)
		return a, err
	})
}

// due creates this period's instalment of each active allowance (from its start date on), approved
// from the start, with a card for the payer. A missed period is not made up later.
func due(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	list, err := active(ctx, q, hh)
	if err != nil {
		return 0, err
	}
	t := today(now)
	n := 0
	for _, a := range list {
		s := PeriodStart(a.period, a.day, t)
		if s.Before(a.starts) {
			continue
		}
		purpose := "Pocket money"
		if a.note != nil && *a.note != "" {
			purpose = "Pocket money: " + *a.note
			if r := []rune(purpose); len(r) > 100 {
				purpose = string(r[:100])
			}
		}
		var id int64
		err := q.QueryRow(ctx, `INSERT INTO money_request (household_id, kind, requester_member_id, approver_member_id, amount_paise,
			  purpose, allowance_id, period_start, status, decided_by_member_id, decided_at)
			VALUES ($1, 'allowance', $2, $3, $4, $5, $6, $7, 'approved', $3, now())
			ON CONFLICT (allowance_id, period_start) DO NOTHING RETURNING id`,
			hh, a.member, a.payer, a.amount, purpose, a.id, s).Scan(&id)
		if err == pgx.ErrNoRows {
			continue
		}
		if err != nil {
			return n, err
		}
		if err := openCard(ctx, q, hh, id); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// PocketMoneyCategory is where the payer's pocket-money payment is filed by default (a standard
// category, ledger.StandardAdditions; a rename or merge by the family is followed).
const PocketMoneyCategory = "Expenses:Family:PocketMoney"

type openReq struct {
	id, requester, amount int64
	approver              *int64
	since                 time.Time
	kind                  string
}

// matchPayments closes open requests with the payment that paid them, oldest request first, each
// payment used once:
//   - a debit on a payer's phone (the approver, or any admin when none is named) of the same amount
//     whose payee names the requester or one of their UPI IDs; or
//   - a credit of the same amount on the requester's phone.
//
// Either within payWindow days from the day before it was asked (or its period began). A pending
// request paid this way counts as approved by whoever paid.
func matchPayments(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT id, requester_member_id, amount_paise, approver_member_id,
		  COALESCE(period_start, (created_at AT TIME ZONE 'Asia/Kolkata')::date), kind
		FROM money_request WHERE household_id = $1 AND status IN ('pending','approved') ORDER BY created_at, id`, hh)
	if err != nil {
		return 0, err
	}
	reqs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (openReq, error) {
		var o openReq
		err := r.Scan(&o.id, &o.requester, &o.amount, &o.approver, &o.since, &o.kind)
		return o, err
	})
	if err != nil {
		return 0, err
	}
	nm, err := names(ctx, q, hh)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, o := range reqs {
		vpas, err := memberVPAs(ctx, q, hh, o.requester)
		if err != nil {
			return n, err
		}
		first := strings.ToLower(strings.Fields(nm[o.requester] + " x")[0])
		var pid, payer int64
		var dir string
		err = q.QueryRow(ctx, `SELECT p.id, p.direction, COALESCE(p.member_id, 0) FROM txn_proposal p
			WHERE p.household_id = $1 AND p.status <> 'rejected' AND p.amount_paise = $2
			  AND p.occurred_on BETWEEN $3::date - 1 AND $3::date + $4::int
			  AND NOT EXISTS (SELECT 1 FROM money_request m WHERE m.paid_proposal_id = p.id)
			  AND (
			    (p.direction = 'credit' AND p.member_id = $5)
			    OR (p.direction = 'debit' AND p.member_id <> $5
			        AND (p.member_id = $6 OR ($6 IS NULL AND EXISTS (SELECT 1 FROM member m WHERE m.id = p.member_id AND m.role = 'admin')))
			        AND (lower(COALESCE(p.counterparty, '')) LIKE '%' || $7 || '%'
			             OR lower(COALESCE(p.counterparty, '')) = ANY($8::text[])
			             OR EXISTS (SELECT 1 FROM unnest($8::text[]) v WHERE lower(COALESCE(p.counterparty, '')) LIKE '%' || v || '%'))))
			ORDER BY (p.direction = 'debit') DESC, p.occurred_on, p.id LIMIT 1`,
			hh, o.amount, o.since, payWindow, o.requester, o.approver, first, vpas).Scan(&pid, &dir, &payer)
		if err == pgx.ErrNoRows {
			continue
		}
		if err != nil {
			return n, err
		}
		var by *int64
		if dir == "debit" && payer != 0 {
			by = &payer
		}
		if _, err := q.Exec(ctx, `UPDATE money_request SET status = 'paid', paid_how = 'upi', paid_at = now(), paid_proposal_id = $2,
			decided_by_member_id = COALESCE(decided_by_member_id, $3, approver_member_id), decided_at = COALESCE(decided_at, now()),
			approver_member_id = COALESCE(approver_member_id, $3) WHERE id = $1`, o.id, pid, by); err != nil {
			return n, err
		}
		if err := resolveCards(ctx, q, o.id); err != nil {
			return n, err
		}
		if dir == "debit" && o.kind == "allowance" {
			// The payer's card for it offers Pocket money first (the family's category).
			cat, err := ledger.EnsureAccount(ctx, q, hh, PocketMoneyCategory, "expense", nil)
			if err != nil {
				return n, err
			}
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = $2 WHERE id = $1 AND status = 'pending'`, pid, cat); err != nil {
				return n, err
			}
		}
		if err := answerCard(ctx, q, hh, o.id); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// memberVPAs: every UPI ID on an account the member owns, lowercased.
func memberVPAs(ctx context.Context, q db.Q, hh, member int64) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT lower(vpa) FROM account_registry
		WHERE household_id = $1 AND legal_owner_member_id = $2 AND vpa IS NOT NULL AND vpa <> ''`, hh, member)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if out == nil {
		out = []string{}
	}
	return out, err
}

// budgets: a member who has spent 80% of their pocket-money budget this period hears it once; at
// 100% they hear again, and so does the payer.
func budgets(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	list, err := active(ctx, q, hh)
	if err != nil {
		return 0, err
	}
	nm, err := names(ctx, q, hh)
	if err != nil {
		return 0, err
	}
	t := today(now)
	n := 0
	for _, a := range list {
		if a.budget == nil {
			continue
		}
		s := PeriodStart(a.period, a.day, t)
		if s.Before(a.starts) {
			continue
		}
		spent, err := Spent(ctx, q, hh, a.member, s, t)
		if err != nil {
			return n, err
		}
		b := *a.budget
		end := NextStart(a.period, s).AddDate(0, 0, -1)
		left := int(end.Sub(t).Hours()/24) + 1
		payload := map[string]any{"allowance_id": a.id, "spent_paise": spent, "budget_paise": b,
			"period_start": day(s), "period_end": day(end), "days_left": left}
		stage, title := "", ""
		switch {
		case spent >= b:
			stage = "100"
			title = fmt.Sprintf("Pocket money budget used up: %s of %s", Rupees(spent), Rupees(b))
		case spent*5 >= b*4:
			stage = "80"
			title = fmt.Sprintf("%s of your %s pocket money budget spent, %d days to go", Rupees(spent), Rupees(b), left)
		default:
			continue
		}
		payload["stage"] = stage
		to := []int64{a.member}
		if stage == "100" {
			to = append(to, a.payer)
		}
		for _, m := range to {
			m := m
			tt := title
			if m != a.member {
				tt = fmt.Sprintf("%s has used up their pocket money budget: %s of %s", nm[a.member], Rupees(spent), Rupees(b))
			}
			ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "allowance_budget",
				DedupeKey: fmt.Sprintf("allowance_budget:%d:%s:%s:%d", a.id, day(s), stage, m), Title: tt, Payload: payload})
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
		if stage == "100" {
			// The 80% card is old news.
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
				WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh,
				fmt.Sprintf("allowance_budget:%d:%s:80:%d", a.id, day(s), a.member)); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}
