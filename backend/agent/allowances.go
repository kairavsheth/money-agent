package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/kin"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/allow"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Pocket money and money requests (backend/allow): a read tool under the member's row-level
// security, and request_money (context lane: nothing moves until someone approves and pays).

var allowTools = []router.Tool{
	{Name: "pocket_money", Description: "Allowances (pocket money) the member gets or pays, or (an admin) can see: " +
		"who pays whom, how much, weekly or monthly, this period's dates, whether this period's money was paid, and " +
		"the member's own spending against the optional pocket-money budget. Also money requests (\"₹2,000 for " +
		"books\"): who asked whom, what for, and whether it is waiting, approved, declined or paid (and how).",
		Schema: noArgs()},
	{Name: "request_money", Description: "Ask another household member for money on the member's behalf, when the " +
		"member said so (\"ask Dad for 2000 for books\"). The approver gets a card to approve and pay through their UPI " +
		"app, or say no. amount_rupees is the amount the member said. from is the member's name; leave it out to " +
		"ask the household's admins. Can be undone (withdraws the request).",
		Schema: json.RawMessage(`{"type": "object", "additionalProperties": false, "required": ["amount_rupees", "purpose"], "properties": {
  "amount_rupees": {"type": "integer", "minimum": 1, "maximum": 1000000},
  "purpose": {"type": "string", "minLength": 2, "maxLength": 100},
  "from": {"type": "string", "maxLength": 60}}}`)},
}

func (s *session) runAllow(ctx context.Context, c router.ToolCall) (out any, ok bool, err error) {
	switch c.Name {
	case "pocket_money":
		out, err = s.pocketMoney(ctx)
	case "request_money":
		out, err = s.requestMoney(ctx, c.Input)
	default:
		return nil, false, nil
	}
	return out, true, err
}

func (s *session) pocketMoney(ctx context.Context) (any, error) {
	var allowances, requests []map[string]any
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		by, err := allow.Who(ctx, tx, s.hh, s.member)
		if err != nil {
			return err
		}
		list, err := allow.ListAllowances(ctx, tx, by, s.now)
		if err != nil {
			return err
		}
		for _, a := range list {
			d := map[string]any{"for": a.Member, "paid_by": a.Payer, "amount": Rupees(a.AmountPaise), "every": strings.TrimSuffix(a.Period, "ly"),
				"status": a.Status, "this_period": a.PeriodStart + " to " + a.PeriodEnd, "this_period_money": a.Instalment,
				"spent_this_period": Rupees(a.SpentPaise)}
			if a.Period == "weekly" {
				d["every"] = "week"
			}
			if a.BudgetPaise != nil {
				d["budget"] = Rupees(*a.BudgetPaise)
				d["budget_left"] = Rupees(*a.BudgetPaise - a.SpentPaise)
			}
			if a.Note != nil {
				d["note"] = *a.Note
			}
			allowances = append(allowances, d)
		}
		reqs, err := allow.ListRequests(ctx, tx, by, 30)
		if err != nil {
			return err
		}
		for _, r := range reqs {
			d := map[string]any{"id": r.ID, "asked_by": r.Requester, "asked": r.Approver, "amount": Rupees(r.AmountPaise),
				"for": r.Purpose, "status": r.Status, "asked_on": r.CreatedAt[:10]}
			if r.Kind == "allowance" {
				d["pocket_money"] = true
			}
			if r.DecidedBy != "" {
				d["answered_by"] = r.DecidedBy
			}
			if r.AnswerNote != nil {
				d["their_note"] = *r.AnswerNote
			}
			if r.PaidHow != nil {
				d["paid_how"] = *r.PaidHow
			}
			if r.PaidEntryID != nil {
				d["paid_entry_id"] = *r.PaidEntryID
			}
			requests = append(requests, d)
		}
		return nil
	})
	if allowances == nil {
		allowances = []map[string]any{}
	}
	if requests == nil {
		requests = []map[string]any{}
	}
	return map[string]any{"allowances": allowances, "requests": requests}, err
}

func (s *session) requestMoney(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		AmountRupees int64  `json:"amount_rupees"`
		Purpose      string `json:"purpose"`
		From         string `json:"from"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	var out any
	err := db.InTx(ctx, s.sys, func(tx pgx.Tx) error {
		by, err := allow.Who(ctx, tx, s.hh, s.member)
		if err != nil {
			return err
		}
		ri := allow.RequestInput{AmountPaise: in.AmountRupees * 100, Purpose: in.Purpose}
		if f := strings.TrimSpace(in.From); f != "" {
			fam, err := kin.Load(ctx, tx, s.hh, s.member)
			if err != nil {
				return err
			}
			hits := fam.Resolve(f)
			if len(hits) > 1 {
				var names []string
				for _, h := range hits {
					names = append(names, h.Name)
				}
				return fmt.Errorf("%w: %q could mean %s; ask the member which one", ErrInvalid, f, strings.Join(names, " or "))
			}
			if len(hits) == 0 || hits[0].ID == s.member {
				return fmt.Errorf("%w: no other member called %q; household_overview lists them", ErrInvalid, f)
			}
			id := hits[0].ID
			ri.ApproverMemberID = &id
		}
		r, err := allow.CreateRequest(ctx, tx, by, ri, s.now)
		if err != nil {
			return err
		}
		aid, err := s.logAction(ctx, tx, "request_money", in, fmt.Sprintf("Asked %s for %s · %s", r.Approver, Rupees(r.AmountPaise), r.Purpose),
			map[string]any{"withdraw_request": r.ID})
		out = map[string]any{"done": "asked", "request_id": r.ID, "asked": r.Approver, "amount": Rupees(r.AmountPaise),
			"for": r.Purpose, "action_id": aid}
		return err
	})
	return out, err
}
