package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/allow"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// Pass kinds, and when they run (IST).
const (
	PassEvents = "events" // after new transactions, at most every eventGap
	PassDaily  = "daily"  // every evening from dailyAt
	PassWeekly = "weekly" // Sundays from weeklyAt
)

const (
	eventGap = 2 * time.Hour
	dailyAt  = 21 // hour, IST: after the 21:00 digest
	weeklyAt = 18 // hour, IST, Sunday
)

// cardCap is how many cards one pass may post.
var cardCap = map[string]int{PassEvents: 2, PassDaily: 3, PassWeekly: 4}

// PassResult is one member's pass.
type PassResult struct {
	Member  int64  `json:"member_id"`
	Kind    string `json:"kind"`
	Cards   int    `json:"cards"`
	Summary string `json:"summary,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Pass runs one pass for a member: it reads what changed and posts cards when something is worth it.
func (a *Agent) Pass(ctx context.Context, hh, member int64, kind string, since time.Time) (PassResult, error) {
	pr := PassResult{Member: member, Kind: kind}
	if a.Models == nil {
		return pr, ErrNoModel
	}
	runID, err := a.startRun(ctx, hh, member, kind)
	if err != nil {
		return pr, err
	}
	s := a.session(hh, member, runID)
	s.cards, s.cardsMax = true, cardCap[kind]
	today := s.today()
	var input, task string
	switch kind {
	case PassEvents:
		task = "agent_daily"
		input = fmt.Sprintf(`New transactions have come in since %s. Call household_overview, then find_transactions
from %s to see what is new, and find_unusual since %s. Post a card only for something that needs the member now.`,
			since.In(IST).Format("2 Jan 15:04"), since.In(IST).Format("2006-01-02"), since.In(IST).Format("2006-01-02"))
	case PassDaily:
		task = "agent_daily"
		input = fmt.Sprintf(`Evening look at %s. Call household_overview, then find_unusual since %s, and look at
today's spending, any budget running hot (budget_status), and dues, bills and deadlines in the next 3 days or
overdue (list_dues, list_bills, list_deadlines with within_days 3). Post at most a few cards, only for what the member would want to know
tonight. If today's payments show a payee that is plainly always filed one way, or the member told you how they file one,
call note_payee once for it so the payment cards learn it.`, today.Format("Mon 2 Jan"), today.AddDate(0, 0, -2).Format("2006-01-02"))
	case PassWeekly:
		task = "weekly_review"
		input = fmt.Sprintf(`Weekly review for the week %s to %s. Call household_overview, compare this week with the
week before (compare_periods with group_by category, and by merchant), check find_unusual since %s, and look at
budget_status, list_dues, list_bills and list_deadlines with within_days 14. Post one insight card with key "weekly:%s" titled "Your week" that says, in at most
4 short sentences, what stood out (the biggest changes, anything off, anything due soon). Post other cards only for
something that needs action.`, today.AddDate(0, 0, -6).Format("2 Jan"), today.Format("2 Jan"),
			today.AddDate(0, 0, -6).Format("2006-01-02"), today.Format("2006-01-02"))
	default:
		return pr, fmt.Errorf("%w: pass kind %q", ErrInvalid, kind)
	}
	var out struct {
		Summary string `json:"summary"`
	}
	res, err := a.Models.RunTools(ctx, router.Converse{HouseholdID: hh, Task: task, Subject: fmt.Sprintf("agent_run:%d", runID),
		System: passPrompt, Input: input, Tools: s.tools(), Run: s.run, Schema: passSchema, MaxSteps: 12})
	if err == nil {
		err = json.Unmarshal(res.Output, &out)
	}
	pr.Cards, pr.Summary = s.posted, out.Summary
	a.finishRun(ctx, runID, res, s.posted, out.Summary, err)
	if err != nil {
		pr.Error = err.Error()
	}
	return pr, err
}

// due is the pass a member needs now, if any, and the time "new" counts from.
func (a *Agent) due(ctx context.Context, hh, member int64, now time.Time) (string, time.Time, error) {
	var lastWeekly, lastDaily, lastAny *time.Time
	if err := a.Sys.QueryRow(ctx, `SELECT
		max(started_at) FILTER (WHERE kind = 'weekly'),
		max(started_at) FILTER (WHERE kind = 'daily'),
		max(started_at) FILTER (WHERE kind IN ('events', 'daily', 'weekly'))
		FROM agent_run WHERE household_id = $1 AND member_id = $2`, hh, member).Scan(&lastWeekly, &lastDaily, &lastAny); err != nil {
		return "", time.Time{}, err
	}
	l := now.In(IST)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, IST)
	since := now.Add(-24 * time.Hour)
	if lastAny != nil {
		since = *lastAny
	}
	if l.Weekday() == time.Sunday && l.Hour() >= weeklyAt && (lastWeekly == nil || now.Sub(*lastWeekly) > 6*24*time.Hour) {
		return PassWeekly, since, nil
	}
	if l.Hour() >= dailyAt && (lastDaily == nil || lastDaily.Before(day.Add(dailyAt*time.Hour))) {
		return PassDaily, since, nil
	}
	if lastAny != nil && now.Sub(*lastAny) < eventGap {
		return "", since, nil
	}
	// New transactions the member can see since the last pass (or the last day, the first time).
	var n int
	err := db.AsMember(ctx, a.App, hh, member, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM journal_entry WHERE created_at > $1`, since).Scan(&n)
	})
	if err != nil || n == 0 {
		return "", since, err
	}
	return PassEvents, since, nil
}

// RunDue runs the passes that are due for the household's members with a phone, until the
// deadline. /tick calls it every 15 minutes; a pass that fails is not retried before it is due again.
func (a *Agent) RunDue(ctx context.Context, hh int64, until time.Time) ([]PassResult, error) {
	if a.Models == nil {
		return nil, nil
	}
	rows, err := a.Sys.Query(ctx, `SELECT m.id FROM member m WHERE m.household_id = $1
		AND EXISTS (SELECT 1 FROM member_device d WHERE d.member_id = m.id) ORDER BY m.id`, hh)
	if err != nil {
		return nil, err
	}
	members, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	out := []PassResult{}
	var errs []error
	for _, m := range members {
		if time.Now().After(until) {
			break
		}
		kind, since, err := a.due(ctx, hh, m, a.now())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if kind == "" {
			continue
		}
		pctx, cancel := context.WithDeadline(ctx, until.Add(time.Minute))
		pr, err := a.Pass(pctx, hh, m, kind, since)
		cancel()
		out = append(out, pr)
		if err != nil && ctx.Err() == nil {
			a.log().Warn("agent: pass failed", "household", hh, "member", m, "kind", kind, "err", err)
		}
	}
	return out, errors.Join(errs...)
}

// Action is one thing the agent did, as the app lists it.
type Action struct {
	ID       int64     `json:"id"`
	At       time.Time `json:"at"`
	Tool     string    `json:"tool"`
	Summary  string    `json:"summary"`
	Undone   bool      `json:"undone"`
	Undoable bool      `json:"undoable"`
}

// Actions lists the agent's recent actions for a member, newest first.
func (a *Agent) Actions(ctx context.Context, hh, member int64, limit int) ([]Action, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := a.Sys.Query(ctx, `SELECT id, at, tool, COALESCE(summary, tool), undone_at IS NOT NULL, undo IS NOT NULL AND undo <> 'null'
		FROM agent_log WHERE household_id = $1 AND member_id = $2 ORDER BY at DESC, id DESC LIMIT $3`, hh, member, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Action, error) {
		var x Action
		err := r.Scan(&x.ID, &x.At, &x.Tool, &x.Summary, &x.Undone, &x.Undoable)
		x.Undoable = x.Undoable && !x.Undone
		return x, err
	})
	if out == nil {
		out = []Action{}
	}
	return out, err
}

// Undo reverses one of the agent's context-lane writes. Undoing twice is a no-op.
func (a *Agent) Undo(ctx context.Context, hh, member, actionID int64) (Action, error) {
	var x Action
	// A Splitwise write is taken back in Splitwise first, outside any transaction.
	if ok, err := a.undoSplitwise(ctx, hh, member, actionID); err != nil {
		return x, err
	} else if ok {
		_, err := a.Sys.Exec(ctx, `UPDATE agent_log SET undone_at = now() WHERE id = $1 AND undone_at IS NULL`, actionID)
		if err != nil {
			return x, err
		}
	}
	err := db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
		var undo []byte
		var undone *time.Time
		err := tx.QueryRow(ctx, `SELECT id, at, tool, COALESCE(summary, tool), undo, undone_at FROM agent_log
			WHERE id = $1 AND household_id = $2 AND member_id = $3 FOR UPDATE`, actionID, hh, member).
			Scan(&x.ID, &x.At, &x.Tool, &x.Summary, &undo, &undone)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if undone != nil {
			x.Undone = true
			return nil
		}
		var u struct {
			Dismiss *int64 `json:"dismiss_inbox"`
			// Refile: payments the member approved moving, with the category each had.
			Refile []refile `json:"refile"`
			// Unsplit: a payment the member approved marking as split.
			Unsplit *int64 `json:"unsplit_entry"`
			Forget  *int64 `json:"forget_note"`
			Cancel  *int64 `json:"cancel_obligation"`
			// Withdraw: a money request the agent made for the member.
			Withdraw *int64 `json:"withdraw_request"`
			// DeleteGift: a gift the agent noted.
			DeleteGift *int64 `json:"delete_gift"`
			// Unnote: what a note_payee taught the payment cards.
			Unnote  []noteEdge `json:"unnote"`
			Restore *struct {
				ObligationID int64         `json:"obligation_id"`
				Before       oblig.SubInfo `json:"before"`
			} `json:"restore_subscription"`
			Untag *struct {
				ContextID int64   `json:"context_id"`
				EntryIDs  []int64 `json:"entry_ids"`
				Before    []struct {
					EntryID   int64  `json:"entry_id"`
					ContextID int64  `json:"context_id"`
					SetBy     string `json:"set_by"`
				} `json:"before"`
			} `json:"untag"`
		}
		if len(undo) == 0 || json.Unmarshal(undo, &u) != nil {
			return fmt.Errorf("%w: this action can't be undone", ErrInvalid)
		}
		switch {
		case u.Refile != nil:
			c := capture.Caller{HouseholdID: hh, MemberID: member}
			for _, r := range u.Refile {
				if r.Category == "" {
					continue
				}
				if _, err := capture.Apply(ctx, tx, c, capture.Answer{ProposalID: r.ProposalID, Action: "change", Category: r.Category}, a.now()); err != nil {
					return fmt.Errorf("%w: %v", ErrInvalid, err)
				}
			}
		case u.Unsplit != nil:
			if err := splitwise.NotSplitting(ctx, tx, hh, member, *u.Unsplit); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalid, err)
			}
		case u.Dismiss != nil:
			if _, err := tx.Exec(ctx, `UPDATE inbox_item SET status = 'dismissed', resolved_at = now()
				WHERE id = $1 AND household_id = $2 AND status = 'open'`, *u.Dismiss, hh); err != nil {
				return err
			}
		case len(u.Unnote) > 0:
			if err := unnote(ctx, tx, hh, u.Unnote); err != nil {
				return err
			}
		case u.DeleteGift != nil:
			if err := people.DeleteNote(ctx, tx, hh, member, *u.DeleteGift); err != nil && !errors.Is(err, people.ErrNotFound) {
				return err
			}
		case u.Cancel != nil:
			if err := oblig.Cancel(ctx, tx, hh, *u.Cancel); err != nil {
				return err
			}
		case u.Withdraw != nil:
			by, err := allow.Who(ctx, tx, hh, member)
			if err != nil {
				return err
			}
			if _, err := allow.Cancel(ctx, tx, by, *u.Withdraw); err != nil {
				return err
			}
		case u.Restore != nil:
			if err := oblig.RestoreSubscription(ctx, tx, hh, u.Restore.ObligationID, u.Restore.Before); err != nil {
				return err
			}
		case u.Forget != nil:
			if _, err := tx.Exec(ctx, `UPDATE agent_note SET forgotten_at = now() WHERE id = $1 AND household_id = $2`, *u.Forget, hh); err != nil {
				return err
			}
		case u.Untag != nil:
			if _, err := tx.Exec(ctx, `DELETE FROM txn_context WHERE context_id = $1 AND entry_id = ANY($2)`,
				u.Untag.ContextID, u.Untag.EntryIDs); err != nil {
				return err
			}
			for _, b := range u.Untag.Before {
				if _, err := tx.Exec(ctx, `INSERT INTO txn_context (entry_id, context_id, set_by, set_by_member_id)
					VALUES ($1, $2, $3, $4) ON CONFLICT (entry_id) DO NOTHING`, b.EntryID, b.ContextID, b.SetBy, member); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("%w: this action can't be undone", ErrInvalid)
		}
		x.Undone = true
		_, err = tx.Exec(ctx, `UPDATE agent_log SET undone_at = now() WHERE id = $1`, x.ID)
		return err
	})
	return x, err
}
