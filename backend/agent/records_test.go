package agent_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/router"
)

// The record tools answer dues, bills, deadlines, balances, budgets, investments, tax and sources,
// each as the member: what another member keeps private never shows.
func TestIntegrationRecordTools(t *testing.T) {
	t.Setenv("TAX_FEATURES", "on")
	e := setup(t)
	sw := e.spend(e.kAcc, e.dining, 650_00, "2026-12-05", "UPI/SWIGGY/2222")
	priv := e.spend(e.pAcc, e.dining, 9999_00, "2026-12-03", "Priya's private dinner")
	tr := e.spend(e.kAcc, e.travel, 3000_00, "2026-12-05", "IRCTC")

	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO obligation (household_id, member_id, kind, expected_paise, due_by, counterparty, matcher, opened_by)
				VALUES ($1, $2, 'card_bill', 4200000, '2026-12-10', 'HDFC card', '{"minimum_paise": 210000}', 'system')`, []any{e.hh, e.kairav}},
			{`INSERT INTO obligation (household_id, member_id, kind, expected_paise, due_by, counterparty, opened_by)
				VALUES ($1, $2, 'refund', 777700, '2026-12-01', 'Secret shop', 'system')`, []any{e.hh, e.priya}},
			{`INSERT INTO household_bill (household_id, kind, name, payer_member_id, expected_paise, cadence, due_day,
				next_due_on, created_by_member_id) VALUES ($1, 'electricity', 'Adani power', $2, 310000, 'monthly', 12, '2026-12-12', $2)`,
				[]any{e.hh, e.priya}},
			{`INSERT INTO family_deadline (household_id, kind, title, responsible_member_id, due_on, recurrence, amount_paise,
				created_by_member_id) VALUES ($1, 'vehicle_insurance', 'Car insurance', $2, '2027-01-04', 'yearly', 1850000, $2)`,
				[]any{e.hh, e.kairav}},
			{`INSERT INTO family_deadline (household_id, kind, title, responsible_member_id, due_on, created_by_member_id)
				VALUES ($1, 'property_tax', 'Property tax', $2, '2027-09-30', $2)`, []any{e.hh, e.kairav}},
			{`INSERT INTO raw_event (id, household_id, member_id, source, source_ref, received_at, body_redacted, content_sha256)
				VALUES (9001, $1, $2, 'sms', 't1', '2026-12-05', 'x', 'x'), (9002, $1, $3, 'sms', 't2', '2026-12-05', 'x', 'x')`,
				[]any{e.hh, e.kairav, e.priya}},
			{`INSERT INTO card_statement (household_id, member_id, institution, last4, due_date, total_due_paise, minimum_due_paise, source, raw_event_id)
				VALUES ($1, $2, 'ICICI Bank', '5678', '2026-12-20', 1500000, 75000, 'sms', 9001),
				       ($1, $3, 'Secret Bank', '1111', '2026-12-20', 99900, 5000, 'sms', 9002)`, []any{e.hh, e.kairav, e.priya}},
			{`INSERT INTO balance_assertion (household_id, account_id, as_of, balance_paise, source)
				VALUES ($1, $2, '2026-12-06', 5432100, 'alert')`, []any{e.hh, e.kAcc}},
		} {
			if _, err := tx.Exec(e.ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		from, to := time.Date(2026, 12, 3, 0, 0, 0, 0, agent.IST), time.Date(2026, 12, 12, 0, 0, 0, 0, agent.IST)
		budget := int64(10000_00)
		id, _, err := contexts.Create(e.ctx, tx, e.hh, contexts.New{Kind: "trip", Name: "Goa trip", CreatedBy: &e.kairav,
			StartsOn: &from, EndsOn: &to, Status: "active", ProposedFrom: "manual", MemberIDs: []int64{e.kairav}, BudgetPaise: &budget})
		if err != nil {
			return err
		}
		if err := contexts.TagEntries(e.ctx, tx, e.hh, e.kairav, id, []int64{tr}, e.now); err != nil {
			return err
		}
		// One holding: 10 units bought for ₹1,000, now ₹150 each.
		var inst, pool int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO instrument (isin, symbol, name, asset_class, listed)
			VALUES ('INE000TEST01', 'TESTCO', 'Test Co', 'equity_share', true) RETURNING id`).Scan(&inst); err != nil {
			return err
		}
		if err := tx.QueryRow(e.ctx, `INSERT INTO holding_pool (household_id, owner_member_id, kind, pool_key, label, account_id, clearing_account_id)
			VALUES ($1, $2, 'demat', 'test', 'Test broker', $3, $3) RETURNING id`, e.hh, e.kairav, e.travel).Scan(&pool); err != nil {
			return err
		}
		if _, err := tx.Exec(e.ctx, `INSERT INTO lot (household_id, owner_member_id, instrument_id, acquired_on, qty_original,
			qty_remaining, cost_paise, pool_id) VALUES ($1, $2, $3, '2025-01-01', 10, 10, 100000, $4)`, e.hh, e.kairav, inst, pool); err != nil {
			return err
		}
		_, err = tx.Exec(e.ctx, `INSERT INTO instrument_price (instrument_id, as_of, source, price_paise) VALUES ($1, '2026-12-05', 'manual', 15000)`, inst)
		return err
	}))

	out := map[string]string{}
	e.s.play = func(ctx context.Context, c router.Converse, call func(string, string) string) string {
		out["dues"] = call("list_dues", `{}`)
		out["bills"] = call("list_bills", `{}`)
		out["deadlines"] = call("list_deadlines", `{"within_days": 60}`)
		out["balances"] = call("account_balances", `{}`)
		out["floats"] = call("cash_floats", `{}`)
		out["budgets"] = call("budget_status", `{"name": "goa"}`)
		out["holdings"] = call("holdings", `{}`)
		out["tax"] = call("tax_status", `{}`)
		out["cards"] = call("card_statements", `{}`)
		out["sources"] = call("transaction_sources", `{"entry_ids": [`+itoa(sw)+`, `+itoa(priv)+`]}`)
		return `{"answer":"Your HDFC card bill of ₹42,000 is due in 3 days; the minimum is ₹2,100.","entry_ids":[],"follow_ups":[]}`
	}
	if _, err := e.a.Ask(e.ctx, e.hh, e.kairav, agent.AskRequest{Question: "what's due?"}); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"dues":      {`"amount":"₹42,000"`, `"minimum_due":"₹2,100"`, `"days_left":3`},
		"bills":     {`"payer":"Priya"`, `"expected":"₹3,100"`, `"days_left":5`},
		"deadlines": {`"Car insurance"`, `"amount":"₹18,500"`, `"days_left":28`},
		"balances":  {`"last_stated":"₹54,321"`, `"last_stated_by":"alert"`},
		"floats":    {`"floats":[]`},
		"budgets":   {`"spent":"₹3,000"`, `"left":"₹7,000"`, `"pct_spent":"30%"`, `"days_gone":5`, `"per_day":"₹600"`, `"on_course_for":"₹6,000"`},
		"holdings":  {`"units":"10"`, `"value":"₹1,500"`, `"unrealised_gain":"₹500"`, `"price":"₹150"`},
		"tax":       {`"sales_count":0`, `blocked until the household owner approves`},
		"sources":   {`"not_visible":1`, `"amount":"-₹650"`},
		"cards":     {`"card":"ICICI Bank card ending 5678"`, `"total_due":"₹15,000"`, `"minimum_due":"₹750"`, `"not_on_file":true`},
	}
	for k, ws := range want {
		for _, w := range ws {
			if !strings.Contains(out[k], w) {
				t.Errorf("%s: want %s in %s", k, w, out[k])
			}
		}
	}
	for k, bad := range map[string]string{"dues": "Secret shop", "deadlines": "Property tax", "sources": "9,999", "cards": "Secret Bank"} {
		if strings.Contains(out[k], bad) {
			t.Errorf("%s leaks %s: %s", k, bad, out[k])
		}
	}
}
