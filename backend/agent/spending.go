package agent

import (
	"context"

	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/spending"
)

// Spending analytics (backend/spending): the member's voluntary spends by category against their
// usual week and month, obligations and budget spends apart. Worked out in code, read as the member.
var spendingTools = []router.Tool{
	{Name: "spending_trends", Description: "The member's spending this week (last 7 days) and this month (1st to today) " +
		"against their usual (median of the 8 weeks or 3 months before, to the same day). Split into voluntary spends " +
		"(what could be avoided: food, shopping, cabs, outings...) by category, each up, down, new or about usual, with its " +
		"biggest payments; obligations (insurance, investments and SIPs, EMIs, rent, bills, staff pay, fees, medical) " +
		"apart; and spends inside a budget (a trip, an event) apart. Use it for \"am I spending more?\", \"where did my money go?\".",
		Schema: noArgs()},
}

func (s *session) runSpending(ctx context.Context, c router.ToolCall) (out any, ok bool, err error) {
	if c.Name != "spending_trends" {
		return nil, false, nil
	}
	end := contexts.Today(s.now)
	from := spending.Need(spending.Month, end)
	if f := spending.Need(spending.Week, end); f.Before(from) {
		from = f
	}
	in, err := spending.Read(ctx, s.sys, s.app, s.hh, s.member, from, end)
	if err != nil {
		return nil, true, err
	}
	res := map[string]any{}
	for _, p := range []string{spending.Week, spending.Month} {
		res["this_"+p] = reportOut(spending.Compute(p, end, in.Rows, in.Classes, in.Links, in.First))
	}
	return res, true, nil
}

func reportOut(r spending.Report) map[string]any {
	lines := func(ls []spending.Line) []map[string]any {
		out := []map[string]any{}
		for _, l := range ls {
			d := map[string]any{"category": l.Name, "spent": Rupees(l.Paise), "payments": l.Payments}
			if l.UsualPaise > 0 {
				d["usual"] = Rupees(l.UsualPaise)
			}
			if l.Change != "" {
				d["change"] = l.Change
			}
			var big []map[string]any
			for _, b := range l.Biggest {
				big = append(big, map[string]any{"payee": b.Label, "amount": Rupees(b.Paise), "date": b.Date, "entry_id": b.EntryID})
			}
			if big != nil {
				d["biggest"] = big
			}
			out = append(out, d)
		}
		return out
	}
	out := map[string]any{"from": r.From, "to": r.To, "spends": Rupees(r.SpendPaise), "verdict": r.Verdict,
		"by_category": lines(r.Groups), "obligations": Rupees(r.ObligationPaise), "obligations_by_category": lines(r.Obligations)}
	if r.Learning {
		out["note"] = "Less than 3 earlier periods of history: nothing is called usual yet."
	} else {
		out["usual_spends"] = Rupees(r.UsualPaise)
		out["usual_obligations"] = Rupees(r.UsualObligationPaise)
	}
	if len(r.Budgets) > 0 {
		out["in_budgets"] = Rupees(r.BudgetPaise)
		out["budgets"] = lines(r.Budgets)
	}
	return out
}
