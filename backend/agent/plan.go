package agent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/plan"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Planning tools (N2, backend/plan): the member's cash-flow forecast, with "can I afford it?", and
// their savings goals and sinking funds. The forecast reads only the member's own accounts and what
// they pay, so it runs on the system pool with the member as a filter; goals check visibility.
var planTools = []router.Tool{
	{Name: "cash_forecast", Description: "The member's cash-flow forecast for their own bank, wallet and cash accounts: " +
		"today's balance (last stated balance plus the books since), then every payment and credit expected day by day " +
		"(bills, card bills still due, subscriptions and autopay on bank accounts, premiums and other deadlines with an amount, " +
		"staff salaries, pocket money they pay, and income that repeats each month such as salary), the running balance, the " +
		"lowest point and its date, any shortfall, what goals still want set aside this month, and what is free after that. " +
		"Pass spend_rupees (and spend_on) to answer \"can I afford X?\": the spend is added and the lowest point recomputed.",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "properties": {
  "days": {"type": "integer", "minimum": 7, "maximum": 90, "description": "How far ahead. Default 30."},
  "spend_rupees": {"type": "string", "description": "A spend to test, in rupees as the member said it, like \"40000\"."},
  "spend_on": {"type": "string", "description": "YYYY-MM-DD for that spend. Default today."},
  "spend_label": {"type": "string", "maxLength": 60}}}`)},
	{Name: "list_goals", Description: "The member's savings goals (and the household's shared ones) and sinking funds for " +
		"yearly costs (insurance premiums, yearly bills and subscriptions, card annual fees): target, due date, saved so far, " +
		"left, months left, the monthly amount needed, set aside this month and still due this month, whether it is on track, " +
		"what each member has put in, and goals found from sources still waiting for a yes.",
		Schema: noArgs()},
}

func (s *session) runPlan(ctx context.Context, c router.ToolCall) (out any, ok bool, err error) {
	switch c.Name {
	case "cash_forecast":
		var in struct {
			Days        int    `json:"days"`
			SpendRupees string `json:"spend_rupees"`
			SpendOn     string `json:"spend_on"`
			SpendLabel  string `json:"spend_label"`
		}
		if err = json.Unmarshal(c.Input, &in); err != nil {
			return nil, true, err
		}
		var what *plan.WhatIf
		if in.SpendRupees != "" {
			p, perr := money.ParsePaise(in.SpendRupees)
			if perr != nil || p <= 0 {
				return map[string]any{"error": "spend_rupees must be a positive amount"}, true, nil
			}
			what = &plan.WhatIf{AmountPaise: p, Label: in.SpendLabel}
			if in.SpendOn != "" {
				if d, derr := time.Parse("2006-01-02", in.SpendOn); derr == nil {
					what.On = d
				}
			}
		}
		var f plan.Forecast
		err = db.InTx(ctx, s.sys, func(tx pgx.Tx) (err error) {
			f, err = plan.Compute(ctx, tx, s.hh, s.member, s.now, in.Days, what)
			return
		})
		return forecastOut(f), true, err
	case "list_goals":
		var gs []plan.Goal
		err = db.InTx(ctx, s.sys, func(tx pgx.Tx) (err error) {
			gs, err = plan.List(ctx, tx, plan.Viewer{HouseholdID: s.hh, MemberID: s.member}, s.now, false)
			return
		})
		return goalsOut(gs), true, err
	}
	return nil, false, nil
}

func forecastOut(f plan.Forecast) map[string]any {
	items := []map[string]any{}
	for _, it := range f.Items {
		d := map[string]any{"on": it.On, "what": it.Label, "kind": it.Source}
		if it.AmountPaise >= 0 {
			d["in"] = Rupees(it.AmountPaise)
		} else {
			d["out"] = Rupees(-it.AmountPaise)
		}
		if !it.Sure {
			d["amount_is"] = "usual amount, not stated"
		}
		if it.Overdue {
			d["overdue"] = true
		}
		items = append(items, d)
	}
	accts := []map[string]any{}
	for _, a := range f.Accounts {
		d := map[string]any{"account": a.Name, "kind": a.Kind, "balance": Rupees(a.BalancePaise)}
		if a.AsOf != "" {
			d["last_stated_on"] = a.AsOf
		}
		accts = append(accts, d)
	}
	out := map[string]any{"from": f.From, "to": f.To, "accounts": accts, "balance_today": Rupees(f.StartPaise),
		"money_in": Rupees(f.InPaise), "money_out": Rupees(f.OutPaise), "balance_at_end": Rupees(f.EndPaise),
		"lowest_balance": Rupees(f.LowestPaise), "lowest_on": f.LowestOn, "items": items,
		"still_to_set_aside_this_month": Rupees(f.SetAsidePaise), "free_after_set_asides": Rupees(f.FreePaise)}
	if f.ShortPaise > 0 {
		out["short_by"] = Rupees(f.ShortPaise)
		out["first_short_on"] = f.ShortOn
	}
	if f.WhatIfIncluded {
		out["includes_the_spend_asked_about"] = true
	}
	if len(f.Notes) > 0 {
		out["notes"] = f.Notes
	}
	return out
}

func goalsOut(gs []plan.Goal) map[string]any {
	list := []map[string]any{}
	for _, g := range gs {
		d := map[string]any{"id": g.ID, "name": g.Name, "kind": g.Kind, "status": g.Status, "for": g.Owner, "shared": g.Shared,
			"target": Rupees(g.TargetPaise), "saved": Rupees(g.SavedPaise), "left": Rupees(g.LeftPaise),
			"set_aside_this_month": Rupees(g.ThisMonthPaise), "on_track": g.OnTrack, "found_from": g.Source}
		if g.DueOn != nil {
			d["due_on"] = *g.DueOn
			d["months_left"] = g.MonthsLeft
			d["monthly_needed"] = Rupees(g.MonthlyPaise)
			d["still_due_this_month"] = Rupees(g.DueThisMonthPaise)
		}
		if g.Account != "" {
			d["account"] = g.Account
		}
		if g.Recurrence != "none" {
			d["repeats"] = g.Recurrence
		}
		var by []map[string]any
		for _, m := range g.ByMember {
			by = append(by, map[string]any{"member": m.Name, "put_in": Rupees(m.Paise)})
		}
		if len(by) > 0 {
			d["by_member"] = by
		}
		list = append(list, d)
	}
	return map[string]any{"goals": list}
}
