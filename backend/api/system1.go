package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/system1"
)

// System 1 runs ahead of time (Kairav 2026-12-11, point 3): when a phone sends new payments
// (POST /events) or what the member did with cards (POST /cards/events, after a card is answered),
// and on every /tick for anything missed. Home only reads what was stored.

// kickBudget bounds the System 1 work done after a phone's sync.
const kickBudget = 12 * time.Second

// afterKey carries work to do once a request's transaction has committed.
type afterKey struct{}

type afterWork struct{ fns []func(context.Context) }

// afterCommit runs fn once the request's transaction has committed (before the response is sent).
func afterCommit(ctx context.Context, fn func(context.Context)) {
	if a, ok := ctx.Value(afterKey{}).(*afterWork); ok {
		a.fns = append(a.fns, fn)
	}
}

func withAfter(ctx context.Context) (context.Context, *afterWork) {
	a := &afterWork{}
	return context.WithValue(ctx, afterKey{}, a), a
}

func (a *afterWork) run(ctx context.Context) {
	for _, fn := range a.fns {
		fn(ctx)
	}
}

// kickSystem1 is queued by the sync handlers: decide the member's new payments, then re-order
// their Home if the cards changed. Failures are logged, never returned: the rules still work.
func (s *Server) kickSystem1(ctx context.Context, hh, member int64) {
	afterCommit(ctx, func(ctx context.Context) {
		if s.System1 == nil || s.System1.Models == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), kickBudget)
		defer cancel()
		if _, err := s.decidePending(ctx, hh, member, 10); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			s.log().Warn("system1: decide payments", "member", member, "err", err)
		}
		if _, err := s.refreshOrder(ctx, hh, member); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			s.log().Warn("system1: card order", "member", member, "err", err)
		}
	})
}

// decidePending decides up to limit of the member's pending payments that have no decision yet,
// or whose decision is older than a filing at the same payee or a new look-alike.
func (s *Server) decidePending(ctx context.Context, hh, member int64, limit int) (int, error) {
	var ids []int64
	err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT t.id FROM txn_proposal t
			LEFT JOIN LATERAL (SELECT d.created_at FROM s1_decision d WHERE d.household_id = t.household_id AND d.subject = 'proposal:' || t.id
			  ORDER BY d.id DESC LIMIT 1) d ON true
			WHERE t.household_id = $1 AND t.member_id = $2 AND t.status = 'pending'
			  AND t.created_at > $3::timestamptz - interval '60 days'
			  AND NOT EXISTS (SELECT 1 FROM external_item x WHERE x.household_id = t.household_id AND x.kind = 's1_decide'
			    AND x.subject = 'proposal:' || t.id AND x.state = 'pending')
			  AND (d.created_at IS NULL OR EXISTS (SELECT 1 FROM txn_proposal h
			    WHERE h.household_id = t.household_id AND h.merchant_key = t.merchant_key AND h.id <> t.id
			      AND ((h.status IN ('confirmed','edited') AND h.decided_at > d.created_at)
			        OR (h.status = 'pending' AND h.member_id = t.member_id AND h.created_at > d.created_at))))
			ORDER BY EXISTS (SELECT 1 FROM txn_proposal o WHERE o.household_id = t.household_id AND o.member_id = t.member_id
			    AND o.merchant_key = t.merchant_key AND o.status = 'pending' AND o.id <> t.id) DESC, t.id DESC
			LIMIT $4`, hh, member, s.now(), limit)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	var ins []system1.PaymentIn
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		c := capture.Caller{HouseholdID: hh, MemberID: member}
		// By id: a member with hundreds of open payments (a backfill) has more than any list page holds.
		var list []capture.Proposal
		for _, id := range ids {
			p, err := capture.GetProposal(ctx, tx, c, id)
			if errors.Is(err, capture.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			list = append(list, p)
		}
		if len(list) == 0 {
			return nil
		}
		env, err := s.cardEnv(ctx, tx, c, list[0].ID)
		if err != nil {
			return err
		}
		pids := make([]int64, len(list))
		for i, p := range list {
			pids[i] = p.ID
		}
		if env.History, err = historyPerPayee(ctx, tx, hh, member, pids, s.now()); err != nil {
			return err
		}
		env.S1 = nil
		names := s1Names(env)
		// Payments from before an external backfill run are decided by the backfill processor.
		lane, err := external.Open(ctx, tx, hh)
		if err != nil {
			return err
		}
		for _, p := range list {
			answers, counts, cats := home.Candidates(p, env)
			hist := env.History[p.ID]
			ins = append(ins, system1.PaymentIn{HouseholdID: hh, MemberID: member, ProposalID: p.ID,
				Answers: answers, Counts: counts, Categories: cats, Names: names, Plans: env.Plans,
				Label: func(f home.Fills) string { return home.FillsLabel(f, env, hist) }, External: lane.Takes(p.OccurredAt)})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	// A few at a time: a backlog (hundreds of payments from a backfill) clears in a few ticks.
	var (
		mu    sync.Mutex
		n     int
		first error
		wg    sync.WaitGroup
	)
	sem := make(chan struct{}, decideParallel)
	for _, in := range ins {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(in system1.PaymentIn) {
			defer func() { <-sem; wg.Done() }()
			err := s.System1.DecidePayment(ctx, in)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				n++
			} else if errors.Is(err, external.ErrPending) {
				// set aside for the backfill processor
			} else if first == nil {
				first = err
			}
		}(in)
	}
	wg.Wait()
	return n, first
}

// decideParallel: decisions in flight at once.
const decideParallel = 4

// s1Names labels the graph's ids for the model's state.
func s1Names(env home.Env) map[string]string {
	out := map[string]string{"for:family": "the family", "for:shared": "split with others"}
	for _, m := range env.Members {
		out[fmt.Sprintf("for:member:%d", m.ID)] = m.Name
	}
	for _, p := range env.Plans {
		out[fmt.Sprintf("plan:%d", p.ID)] = p.Name
	}
	for _, k := range env.Splitwise {
		if k.Kind == "group" {
			out[fmt.Sprintf("group:%d", k.ID)] = k.Name
		}
	}
	return out
}

// refreshOrder re-scores the member's Home cards when they changed since the last run.
func (s *Server) refreshOrder(ctx context.Context, hh, member int64) (bool, error) {
	h, err := s.buildHome(ctx, auth.Caller{HouseholdID: hh, MemberID: member}, false)
	if err != nil {
		return false, err
	}
	return s.System1.RefreshOrder(ctx, hh, member, h.Cards)
}

// RunSystem1 is the /tick job: every member's payments still without a decision, embeddings for
// payees that have none, and each member's card order, until the deadline.
func (s *Server) RunSystem1(ctx context.Context, hh int64, until time.Time) (any, error) {
	if s.System1 == nil || s.System1.Models == nil {
		return "not configured", nil
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	var members []int64
	err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT m.id FROM member m JOIN member_device d ON d.member_id = m.id AND d.revoked_at IS NULL
			WHERE m.household_id = $1 ORDER BY m.id`, hh)
		if err != nil {
			return err
		}
		members, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	embedded, err := s.System1.EmbedKnown(ctx, hh, 20)
	out["embedded"] = embedded
	if err != nil && ctx.Err() == nil {
		s.log().Warn("system1: embeddings", "err", err)
	}
	// Stage C: re-count how often sure answers were right, slot by slot.
	if t, err := s.System1.UpdateTrust(ctx, hh); err != nil {
		if ctx.Err() == nil {
			s.log().Warn("system1: trust", "err", err)
		}
	} else {
		for slot, x := range t {
			if x.Trusted() {
				out["trusted:"+slot] = x.N
			}
		}
	}
	for _, m := range members {
		if ctx.Err() != nil {
			break
		}
		n, err := s.decidePending(ctx, hh, m, 300)
		out["decided"] += n
		if err != nil && ctx.Err() == nil {
			return out, err
		}
		ok, err := s.refreshOrder(ctx, hh, m)
		if ok {
			out["ordered"]++
		}
		if err != nil && ctx.Err() == nil && !errors.Is(err, system1.ErrNoModel) {
			return out, err
		}
	}
	return out, nil
}

// splitGroups: look-alike groups the member split up ("One at a time"), by card id.
func splitGroups(ctx context.Context, tx pgx.Tx) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT card_id FROM card_state WHERE card_id LIKE 'g:%' AND hidden_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// groupRequest names the payments of a look-alike card.
type groupRequest struct {
	IDs   []int64    `json:"ids"`
	Fills home.Fills `json:"fills"`
}

func groupIDs(ids []int64) ([]int64, error) {
	if len(ids) < 2 || len(ids) > 20 {
		return nil, bad("ids must name 2 to 20 payments")
	}
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			return nil, bad("a payment is named twice")
		}
		seen[id] = true
	}
	return ids, nil
}

// fileGroup: "Yes, all …" on a look-alike card files every payment with the same answer. Each
// payment's own next steps fill what history is sure of; nothing is guessed beyond that.
func (s *Server) fileGroup(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req groupRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	ids, err := groupIDs(req.IDs)
	if err != nil {
		return 0, nil, err
	}
	if req.Fills[home.SlotCategory] == "" {
		return 0, nil, bad("fills needs a category")
	}
	filed := 0
	for _, id := range ids {
		p, err := capture.GetProposal(ctx, tx, c, id)
		if err != nil {
			return 0, nil, err
		}
		if p.Status != "pending" {
			continue // filed already (another phone, or one at a time)
		}
		env, err := s.cardEnv(ctx, tx, c, p.ID)
		if err != nil {
			return 0, nil, err
		}
		merged := req.Fills
		if t := home.TxnFor(p, env); t.Ask != nil {
			merged, _ = t.Ask.Next(req.Fills)
		}
		if _, err := capture.Apply(ctx, tx, c, answerFromFills(p, merged), s.now()); err != nil {
			return 0, nil, err
		}
		filed++
	}
	return 200, Reply{Filed: true, Done: fmt.Sprintf("Filed %d payments", filed), Fills: req.Fills}, nil
}

// splitGroup: "One at a time" shows the look-alike card's payments as single cards again.
func (s *Server) splitGroup(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var req groupRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	ids, err := groupIDs(req.IDs)
	if err != nil {
		return 0, nil, err
	}
	for _, id := range ids {
		if _, err := capture.GetProposal(ctx, tx, c, id); err != nil {
			return 0, nil, err
		}
	}
	sorted := append([]int64{}, ids...)
	for i := range sorted {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j] < sorted[i] {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO card_state (member_id, household_id, card_id, hidden_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (member_id, card_id) DO UPDATE SET hidden_at = EXCLUDED.hidden_at, updated_at = now()`,
		c.MemberID, c.HouseholdID, home.GroupCardID(sorted), s.now())
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"done": "Showing them one by one"}, nil
}

// replyToGroup: words on a look-alike card ("dinner with the team, split with Rohan") are read
// once, for the first payment, and the same answer files all of them. When the words leave a
// question open, it comes back (with the answers so far) and nothing is filed yet.
func (s *Server) replyToGroup(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var ids []int64
	for _, part := range strings.Split(r.URL.Query().Get("ids"), ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return 0, nil, bad("ids must be payment ids separated by commas")
		}
		ids = append(ids, id)
	}
	ids, err := groupIDs(ids)
	if err != nil {
		return 0, nil, err
	}
	r.SetPathValue("id", strconv.FormatInt(ids[0], 10))
	first, f, req, err := s.readCardReq(ctx, tx, c, r)
	if err != nil {
		return 0, nil, err
	}
	if f.SelfTransfer || f.NotPayment || f.Cash {
		return 200, Reply{Fill: f, Question: "Say that on each payment: open them one at a time."}, nil
	}
	fills := home.Fills{}
	if req.Fills != nil {
		fills = *req.Fills
	}
	status, out, err := s.replyStep(ctx, tx, c, first, f, fills, Reply{Fill: f})
	if err != nil {
		return 0, nil, err
	}
	rep, ok := out.(Reply)
	if !ok || !rep.Filed {
		return status, out, nil
	}
	n := 1
	for _, id := range ids[1:] {
		p, err := capture.GetProposal(ctx, tx, c, id)
		if err != nil {
			return 0, nil, err
		}
		if p.Status != "pending" {
			continue
		}
		env, err := s.cardEnv(ctx, tx, c, p.ID)
		if err != nil {
			return 0, nil, err
		}
		merged := rep.Fills
		if t := home.TxnFor(p, env); t.Ask != nil {
			merged, _ = t.Ask.Next(rep.Fills)
		}
		a := answerFromFills(p, merged)
		a.Note = f.Note
		if _, err := capture.Apply(ctx, tx, c, a, s.now()); err != nil {
			return 0, nil, err
		}
		n++
	}
	rep.Done = fmt.Sprintf("Filed %d payments: %s", n, strings.TrimPrefix(rep.Done, "Filed as "))
	return 200, rep, nil
}

func (s *Server) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}
