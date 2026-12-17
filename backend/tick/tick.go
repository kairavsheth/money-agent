// Package tick runs whatever periodic work is due. Cloud Scheduler calls POST /tick every 15
// minutes; there is no long-running worker. Each job is leased with SELECT ... FOR UPDATE SKIP LOCKED,
// is idempotent, and finishes well inside the request timeout.
package tick

import (
	"context"
	"errors"
	"fmt"
	"github.com/kairavsheth/money-agent/backend/telemetry"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/allow"
	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/backup"
	"github.com/kairavsheth/money-agent/backend/bills"
	"github.com/kairavsheth/money-agent/backend/booking"
	"github.com/kairavsheth/money-agent/backend/books"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/deadlines"
	"github.com/kairavsheth/money-agent/backend/features"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/found"
	"github.com/kairavsheth/money-agent/backend/gate"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invtrack"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/medical"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/orders"
	"github.com/kairavsheth/money-agent/backend/parsers"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/places"
	"github.com/kairavsheth/money-agent/backend/plan"
	"github.com/kairavsheth/money-agent/backend/settle"
	"github.com/kairavsheth/money-agent/backend/spending"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/staff"
	"github.com/kairavsheth/money-agent/backend/storage"
	"github.com/kairavsheth/money-agent/backend/taxplan"
)

var IST = time.FixedZone("IST", 5*3600+1800)

const (
	KindSplitwise = "splitwise_poll"
	KindBooks     = "books_check"
	KindBackup    = "backup"
	KindShadow    = "model_shadow"
	KindEmail     = "email_intake"
	// KindGmail reads one linked mailbox (scope "gmail:<connection id>").
	KindGmail     = "gmail_sync"
	KindHeartbeat = "heartbeat_watch"
	KindDigest    = "evening_digest"
	KindLadder    = "autonomy_ladder"
	KindParse     = "parse_fallback"
	KindTax       = "tax_reminders"
	// KindSettle reads broker payout emails, books bank entries with brokers and fund houses, and
	// reports what is left unmatched (invest.ReconcileFunds).
	KindSettle   = "settlements"
	settleAtIST  = "10:00"
	KindPrices   = "amfi_prices"
	taxAtIST     = "09:30"
	pricesAtIST  = "23:30"
	KindPeople   = "people"
	KindSWMatch  = "splitwise_match"
	KindOblig    = "obligations"
	KindContexts = "contexts"
	// KindFamily: cash floats running low, household bills (due / missed / dearer) and the family
	// deadline calendar.
	KindFamily = "family_reminders"
	// KindAgent runs the agent's passes that are due for the household's members: after new
	// transactions, every evening and every Sunday (agent.RunDue).
	KindAgent = "agent"
	// KindPlan: goals and sinking funds moved on, found and asked about, and cash-flow shortfall
	// cards (plan.Run), once a day after the family job has moved bills on.
	KindPlan = "plan"
	// KindSpending watches each member's voluntary spends against their usual week and month:
	// a card when a category jumps, kudos when spends fall (spending.Run), once a day.
	KindSpending  = "spending"
	spendingAtIST = "09:00"
	// KindSystem1: System 1's catch-up per household (decisions for payments still without one,
	// payee embeddings, each member's card order), every 15 minutes.
	KindSystem1   = "system1"
	planAtIST     = "08:30"
	bookingBatch  = 50
	digestAtIST   = "21:00"
	ladderAtIST   = "02:00"
	pollEvery     = 15 * time.Minute
	lease         = 10 * time.Minute
	defaultBudget = 4 * time.Minute
	shadowBudget  = time.Minute
	booksAtIST    = "02:30"
	parseBatch    = 50
	backupAtIST   = "03:00"
)

type Runner struct {
	Sys       *pgxpool.Pool
	App       *pgxpool.Pool // optional: per-member books views run through RLS
	Store     storage.Store
	Checker   books.Checker
	SysDSN    string // for pg_dump
	BackupKey []byte // nil: backups are reported as not configured
	Splitwise func(c splitwise.Connection) (splitwise.API, error)
	// SplitwiseLink finishes Composio links members left waiting; nil: only the API and the
	// callback page finish them.
	SplitwiseLink *splitwise.Linker
	LLM           parsers.LLM      // nil: unparsed events wait for templates only
	Bookings      booking.LLM      // nil: booking emails are read by the templates only
	Payouts       invest.PayoutLLM // nil: broker payout emails are read by the templates only
	Email         *email.Intake    // nil: no email intake job
	Gmail         *gmail.Syncer    // nil: mailboxes are not read
	Now           func() time.Time
	Budget        time.Duration
	// Shadows runs the model router's queued shadow calls until the deadline (router.RunShadows).
	// Nil: no shadow job is scheduled.
	Shadows func(ctx context.Context, deadline time.Time) (any, error)
	// AMFIURL is where fund NAVs are fetched from each night (invest.AMFIURL); empty: no price job.
	AMFIURL    string
	HTTPClient *http.Client
	// AgentPasses runs the agent passes due for a household until the deadline (agent.RunDue);
	// nil: no agent job.
	AgentPasses func(ctx context.Context, hh int64, until time.Time) (any, error)
	// System1 runs System 1's catch-up for a household until the deadline (api.Server.RunSystem1);
	// nil: no System 1 job.
	System1 func(ctx context.Context, hh int64, until time.Time) (any, error)
}

// runEndKey carries the end of this /tick's budget to jobs that work until a deadline.
type runEndKey struct{}

// JobResult is one job's outcome in the /tick response.
type JobResult struct {
	Kind        string `json:"kind"`
	HouseholdID *int64 `json:"household_id,omitempty"`
	Scope       string `json:"scope,omitempty"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
	Detail      any    `json:"detail,omitempty"`
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// nextDaily is the next HH:MM IST strictly after t.
func nextDaily(t time.Time, hhmm string) time.Time {
	var h, m int
	fmt.Sscanf(hhmm, "%d:%d", &h, &m)
	l := t.In(IST)
	n := time.Date(l.Year(), l.Month(), l.Day(), h, m, 0, 0, IST)
	if !n.After(t) {
		n = n.AddDate(0, 0, 1)
	}
	return n
}

// ensureJobs creates job rows for every household and Splitwise connection. New jobs are due now.
func (r *Runner) ensureJobs(ctx context.Context) error {
	return db.InTx(ctx, r.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindBooks); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindHeartbeat); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindParse); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindPeople); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindOblig); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindContexts); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindFamily); err != nil {
			return err
		}
		if r.AgentPasses != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
				SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindAgent); err != nil {
				return err
			}
		}
		if r.System1 != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
				SELECT $1, h.id, '' FROM household h ON CONFLICT DO NOTHING`, KindSystem1); err != nil {
				return err
			}
		}
		if r.App != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope, next_run_at)
				SELECT $1, h.id, '', $2 FROM household h ON CONFLICT DO NOTHING`, KindSpending, r.next(KindSpending, r.now())); err != nil {
				return err
			}
		}
		for _, k := range []string{KindDigest, KindLadder, KindTax, KindSettle, KindPlan} {
			if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope, next_run_at)
				SELECT $1, h.id, '', $2 FROM household h ON CONFLICT DO NOTHING`, k, r.next(k, r.now())); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT $1, c.household_id, 'member:' || c.member_id FROM splitwise_connection c ON CONFLICT DO NOTHING`, KindSplitwise); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
			SELECT DISTINCT $1, c.household_id, '' FROM splitwise_connection c ON CONFLICT DO NOTHING`, KindSWMatch); err != nil {
			return err
		}
		if r.Gmail != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope)
				SELECT $1, c.household_id, 'gmail:' || c.id FROM gmail_connection c WHERE c.status = 'active'
				ON CONFLICT DO NOTHING`, KindGmail); err != nil {
				return err
			}
		}
		for _, kind := range []string{KindBackup, KindEmail, KindShadow, KindPrices} {
			if (kind == KindEmail && r.Email == nil) || (kind == KindShadow && r.Shadows == nil) || (kind == KindPrices && r.AMFIURL == "") {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO job (kind, household_id, scope) SELECT $1, NULL, ''
				WHERE NOT EXISTS (SELECT 1 FROM job WHERE kind = $1)`, kind); err != nil {
				return err
			}
		}
		return nil
	})
}

type claimed struct {
	id    int64
	kind  string
	hh    *int64
	scope string
}

func (r *Runner) claim(ctx context.Context) (*claimed, error) {
	var c claimed
	// claimed_until marks the job as running until it finishes (or the lease runs out), so the
	// admin hook (RunNow) can't start it in parallel, and a job the hook is running isn't taken here.
	err := r.Sys.QueryRow(ctx, `UPDATE job SET next_run_at = now() + $1::interval, claimed_until = now() + $1::interval
		WHERE id = (SELECT id FROM job WHERE next_run_at <= now() AND (claimed_until IS NULL OR claimed_until < now())
			ORDER BY next_run_at, id FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING id, kind, household_id, scope`, lease.String()).Scan(&c.id, &c.kind, &c.hh, &c.scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (r *Runner) next(kind string, t time.Time) time.Time {
	switch kind {
	case KindBooks:
		return nextDaily(t, booksAtIST)
	case KindBackup:
		return nextDaily(t, backupAtIST)
	case KindDigest:
		return nextDaily(t, digestAtIST)
	case KindLadder:
		return nextDaily(t, ladderAtIST)
	case KindTax:
		return nextDaily(t, taxAtIST)
	case KindPlan:
		return nextDaily(t, planAtIST)
	case KindSpending:
		return nextDaily(t, spendingAtIST)
	case KindSettle:
		return nextDaily(t, settleAtIST)
	case KindPrices:
		return nextDaily(t, pricesAtIST)
	default:
		return t.Add(pollEvery)
	}
}

// Run executes due jobs until none are left or the time budget is spent.
func (r *Runner) Run(ctx context.Context) ([]JobResult, error) {
	if err := r.ensureJobs(ctx); err != nil {
		return nil, err
	}
	budget := r.Budget
	if budget == 0 {
		budget = defaultBudget
	}
	deadline := time.Now().Add(budget)
	ctx = context.WithValue(ctx, runEndKey{}, deadline)
	var out []JobResult
	for time.Now().Before(deadline) {
		c, err := r.claim(ctx)
		if err != nil {
			return out, err
		}
		if c == nil {
			break
		}
		res := JobResult{Kind: c.kind, HouseholdID: c.hh, Scope: c.scope}
		started := time.Now()
		var hh int64
		if c.hh != nil {
			hh = *c.hh
		}
		jctx, endTrace := telemetry.StartTrace(ctx, "job:"+c.kind, hh)
		detail, err := r.runOne(jctx, c)
		endTrace(err)
		telemetry.Capture(telemetry.Household(hh), "job_run", map[string]any{
			"job": c.kind, "ok": err == nil, "ms": time.Since(started).Milliseconds(), "household_id": hh})
		if err != nil {
			telemetry.Exception(telemetry.Household(hh), "job failed: "+c.kind, err,
				map[string]any{"job": c.kind, "household_id": hh}, 0)
		}
		res.Detail = detail
		res.OK = err == nil
		var errText *string
		if err != nil {
			res.Error = err.Error()
			errText = &res.Error
		}
		next := r.next(c.kind, r.now())
		if sr, ok := detail.(gmail.SyncResult); ok && res.OK && sr.More {
			// A backlog (a look back, or a big queue): carry on as soon as there is time, behind
			// whatever else is due.
			next = r.now()
		}
		if _, uerr := r.Sys.Exec(ctx, `UPDATE job SET last_run_at = now(), last_ok = $2, last_error = $3, runs = runs + 1,
			next_run_at = $4, claimed_until = NULL WHERE id = $1`, c.id, res.OK, errText, next); uerr != nil {
			return out, uerr
		}
		out = append(out, res)
	}
	return out, nil
}

func (r *Runner) runOne(ctx context.Context, c *claimed) (any, error) {
	switch c.kind {
	case KindShadow:
		if r.Shadows == nil {
			return "not configured", nil
		}
		// A share of the tick, so shadow calls never crowd out the jobs people wait on.
		return r.Shadows(ctx, time.Now().Add(shadowBudget))

	case KindSplitwise:
		var memberID int64
		if _, err := fmt.Sscanf(c.scope, "member:%d", &memberID); err != nil {
			return nil, err
		}
		// Finishes a link the member left half-done in the browser, skips one that isn't active, and
		// marks one whose grant Composio lost as expired (with one inbox item) instead of failing.
		return splitwise.Poll(ctx, r.Sys, r.SplitwiseLink, r.Splitwise, memberID, r.now())

	case KindContexts:
		// Bookings first (a model may be called: outside any transaction), then proposals, tags and
		// budget alerts.
		bk, err := booking.Process(ctx, r.Sys, *c.hh, r.Bookings, bookingBatch)
		if err != nil {
			return map[string]any{"bookings": bk}, err
		}
		// Order, invoice and bill emails: matched to the payment they name, across members' mailboxes.
		ord, err := orders.Process(ctx, r.Sys, *c.hh, r.now(), bookingBatch)
		if err != nil {
			return map[string]any{"bookings": bk, "orders": ord}, err
		}
		var res contexts.RunResult
		var placed, purged int
		err = db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			// Places first: trip detection reads the city of each payment.
			if placed, err = places.Enrich(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if purged, err = places.Purge(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			res, err = contexts.Run(ctx, tx, *c.hh, r.now())
			return
		})
		return map[string]any{"bookings": bk, "orders": ord, "contexts": res, "placed": placed, "fixes_purged": purged}, err

	case KindSWMatch:
		var res splitwise.MatchResult
		var exp splitwise.ExpectResult
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			if res, err = splitwise.Match(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Splits marked on payments wait for their Splitwise expense, and ask when none came.
			exp, err = splitwise.Expect(ctx, tx, *c.hh, r.now())
			return
		})
		if err != nil {
			return nil, err
		}
		// A bank payment that settles a Splitwise balance asks to be recorded there (on a tap only).
		settles, err := agent.SuggestSettleUps(ctx, r.Sys, *c.hh, r.now())
		return map[string]any{"match": res, "expect": exp, "settle_up_cards": settles}, err

	case KindBooks:
		hh := *c.hh
		var gaps []ledger.Gap
		var reps []books.Report
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			if _, err = ingest.SyncOpenings(ctx, tx, hh); err != nil {
				return err
			}
			if gaps, err = ledger.CheckAssertions(ctx, tx, hh); err != nil {
				return err
			}
			var views func(func(string, db.Q) error) error
			if r.App != nil {
				views = func(check func(string, db.Q) error) error {
					rows, err := tx.Query(ctx, `SELECT id FROM member WHERE household_id = $1 ORDER BY id`, hh)
					if err != nil {
						return err
					}
					ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
					if err != nil {
						return err
					}
					for _, m := range ids {
						if err := db.AsMember(ctx, r.App, hh, m, func(mtx pgx.Tx) error {
							return check(fmt.Sprintf("member:%d", m), mtx)
						}); err != nil {
							return err
						}
					}
					return nil
				}
			}
			reps, err = books.Nightly(ctx, tx, hh, r.Checker, r.Store, r.now().In(IST), views)
			return err
		})
		ok := 0
		for _, rep := range reps {
			if rep.OK() {
				ok++
			}
		}
		return map[string]any{"missing_transactions": len(gaps), "books_checked": len(reps), "books_clean": ok}, err

	case KindEmail:
		if r.Email == nil {
			return nil, fmt.Errorf("email intake is not configured")
		}
		// Up to half the budget for statements waiting on docling or on member details.
		budget := r.Budget
		if budget == 0 {
			budget = defaultBudget
		}
		done, err := r.Email.ProcessPending(ctx, time.Now().Add(budget/2))
		out := map[string]any{"statements_retried": done}
		// Read invoices find the payments that came in since; exchange trades their contract notes.
		docs, derr := r.Email.DocFollowUp(ctx)
		for k, v := range docs {
			out[k] = v
		}
		// An add-on holder's own captures wait on the add-on lines of the primary card's statement.
		linked, lerr := ingest.LinkAddOnCaptures(ctx, r.Email.Sys)
		out["addon_captures_linked"] = linked
		return out, errors.Join(err, derr, lerr)

	case KindGmail:
		if r.Gmail == nil {
			return nil, fmt.Errorf("gmail sync is not configured")
		}
		var id int64
		if _, err := fmt.Sscanf(c.scope, "gmail:%d", &id); err != nil {
			return nil, err
		}
		// A third of the budget per mailbox, so several mailboxes share one tick; the rest waits queued.
		budget := r.Budget
		if budget == 0 {
			budget = defaultBudget
		}
		until := time.Now().Add(budget / 3)
		if end, ok := ctx.Value(runEndKey{}).(time.Time); ok && end.Before(until) {
			until = end
		}
		return r.Gmail.Sync(ctx, id, until)

	case KindHeartbeat:
		var n int
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			n, err = capture.CheckHeartbeats(ctx, tx, *c.hh, r.now())
			return
		})
		return map[string]any{"quiet_phones": n}, err

	case KindAgent:
		if r.AgentPasses == nil {
			return "not configured", nil
		}
		// Half the budget: model loops take a while, and other jobs wait behind them.
		budget := r.Budget
		if budget == 0 {
			budget = defaultBudget
		}
		until := time.Now().Add(budget / 2)
		if end, ok := ctx.Value(runEndKey{}).(time.Time); ok && end.Before(until) {
			until = end
		}
		return r.AgentPasses(ctx, *c.hh, until)

	case KindSystem1:
		if r.System1 == nil {
			return "not configured", nil
		}
		// A quarter of the budget: it is catch-up work, and the sync hooks do most of it.
		budget := r.Budget
		if budget == 0 {
			budget = defaultBudget
		}
		until := time.Now().Add(budget / 4)
		if end, ok := ctx.Value(runEndKey{}).(time.Time); ok && end.Before(until) {
			until = end
		}
		return r.System1(ctx, *c.hh, until)

	case KindDigest:
		var n int
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			n, err = capture.Digest(ctx, tx, *c.hh, r.now())
			return
		})
		return map[string]any{"digests": n}, err

	case KindPeople:
		// Transfers first (with brokers and fund houses too), so a transfer is never attributed as
		// spending.
		var paired, attributed, suggested, cardPaid, mailRepeats, undone, openings int
		var funds *invest.FundsResult
		var stmts capture.StatementResult
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			// Mail payments a backfill misdated (migration 360): the SMS of the same payment wins.
			if mailRepeats, err = capture.DropEmailRepeats(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Statement lines next: a statement reading taken back is undone, and every line meets
			// the alerts of its payment (any member's) before anything books those alerts again.
			if undone, err = ingest.ReverseVoided(ctx, tx, *c.hh); err != nil {
				return
			}
			if stmts, err = capture.ReconcileStatements(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if openings, err = ingest.SyncOpenings(ctx, tx, *c.hh); err != nil {
				return
			}
			if funds, err = invest.BookFunds(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Payments into credit cards are transfers waiting for the bank's debit, not income.
			if cardPaid, err = settle.CardPayments(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if paired, err = settle.PairTransfers(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if attributed, err = attrib.Backfill(ctx, tx, *c.hh); err != nil {
				return
			}
			suggested, err = settle.Suggest(ctx, tx, *c.hh)
			return
		})
		return map[string]any{"transfers_paired": paired, "card_payments_filed": cardPaid, "investment_settlements": funds, "entries_attributed": attributed,
			"settle_ups": suggested, "mail_repeats_left_out": mailRepeats, "statement_lines": stmts,
			"statement_lines_undone": undone, "openings": openings}, err

	case KindOblig:
		// Subscriptions detected, entries matched, card bills opened, then escalations.
		var res oblig.RunResult
		var read classify.Result
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			// New messages read once (card notices, bills and deadlines, order emails) so the card
			// bills below open from them too.
			if read, err = classify.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			res, err = oblig.Run(ctx, tx, *c.hh, r.now())
			return
		})
		if err != nil || r.App == nil {
			return map[string]any{"messages": read, "obligations": res}, err
		}
		// Then duplicate, unknown-payee and above-usual charges become cards (no model).
		flags, err := agent.FlagCharges(ctx, r.Sys, r.App, *c.hh, r.now())
		if err != nil {
			return map[string]any{"messages": read, "obligations": res, "flags": flags}, err
		}
		// Subscription creep: trials ending, services maybe unused, paid twice, splits to repeat.
		subs, err := agent.ReviewSubscriptions(ctx, r.Sys, *c.hh, r.now())
		if err != nil {
			return map[string]any{"messages": read, "obligations": res, "flags": flags, "subscriptions": subs}, err
		}
		// Return windows closing, warranties ending, orders paid for that never came.
		buys, err := agent.ReviewPurchases(ctx, r.Sys, *c.hh, r.now())
		if err != nil {
			return map[string]any{"messages": read, "obligations": res, "flags": flags, "subscriptions": subs, "purchases": buys}, err
		}
		// Accounts whose statements stopped coming: a card with a request to the bank.
		stmts, err := agent.ReviewStatements(ctx, r.Sys, *c.hh, r.now())
		if err != nil {
			return map[string]any{"messages": read, "obligations": res, "flags": flags, "subscriptions": subs, "purchases": buys, "statements": stmts}, err
		}
		// Hospital payments to claim, claims to file or stuck on documents, nominees to note.
		med, err := agent.ReviewMedical(ctx, r.Sys, *c.hh, r.now())
		return map[string]any{"messages": read, "obligations": res, "flags": flags, "subscriptions": subs, "purchases": buys, "statements": stmts, "medical": med}, err

	case KindFamily:
		var low int
		var b bills.Result
		var d deadlines.Result
		var f found.Result
		var al allow.Result
		var st staff.Result
		var pl people.Result
		var md medical.Result
		var dc capture.DebitCardResult
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			// Pocket money due, requests paid, pocket-money budgets.
			if al, err = allow.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if low, err = floats.CheckLow(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Bills and deadlines found in new mail, SMS and payments first: they move due dates.
			if f, err = found.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Health-insurance claims in new mail and SMS, hospital payments, the emergency list.
			if md, err = medical.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if b, err = bills.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			if d, err = deadlines.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Debit card payments booked to the bank account they came from, before ATM cash is
			// moved to the wallet.
			if dc, err = capture.DebitCards(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Staff pay found from payments, pay-day and bonus cards, ATM cash to the wallet.
			if st, err = staff.Run(ctx, tx, *c.hh, r.now()); err != nil {
				return
			}
			// Gentle reminders about loans with people, and loans found from money sent and sent back.
			pl, err = people.Run(ctx, tx, *c.hh, r.now())
			return
		})
		return map[string]any{"floats_low": low, "found": f, "bills": b, "deadlines": d, "allowances": al, "staff": st, "people": pl, "medical": md, "debit_cards": dc}, err

	case KindPlan:
		var res plan.Result
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			res, err = plan.Run(ctx, tx, *c.hh, r.now())
			return
		})
		return res, err

	case KindSpending:
		if r.App == nil {
			return nil, nil
		}
		return spending.Run(ctx, r.Sys, r.App, *c.hh, r.now())

	case KindParse:
		return parsers.Fallback(ctx, r.Sys, *c.hh, r.LLM, r.now(), parseBatch)

	case KindLadder:
		var did string
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			did, err = gate.Review(ctx, tx, *c.hh, r.now())
			return
		})
		return map[string]any{"ladder": did}, err

	case KindTax:
		if !features.Tax() {
			return map[string]any{"skipped": "tax features are off"}, nil
		}
		var res *taxplan.RemindResult
		err := db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			res, err = taxplan.Remind(ctx, tx, *c.hh, r.now())
			return
		})
		return res, err

	case KindSettle:
		// Payout emails first (a model may be called: outside any transaction).
		po, err := invest.ReadPayoutEmails(ctx, r.Sys, *c.hh, r.Payouts, r.now(), bookingBatch)
		if err != nil {
			return map[string]any{"payout_emails": po}, err
		}
		var res *invest.FundsResult
		err = db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			res, err = invest.ReconcileFunds(ctx, tx, *c.hh, r.now())
			return
		})
		if err != nil {
			return map[string]any{"payout_emails": po, "funds": res}, err
		}
		// Then SIPs, dividends and IPO money (after the fund-house matches, which take MF lines first).
		var inv invtrack.Result
		err = db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			inv, err = invtrack.Run(ctx, tx, *c.hh, r.now())
			return
		})
		return map[string]any{"payout_emails": po, "funds": res, "sips_dividends_ipos": inv}, err

	case KindPrices:
		client := r.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: time.Minute}
		}
		data, err := invest.FetchAMFI(ctx, client, r.AMFIURL)
		if err != nil {
			return nil, err
		}
		var n int
		err = db.InTx(ctx, r.Sys, func(tx pgx.Tx) (err error) {
			n, err = invest.RecordAMFI(ctx, tx, data)
			return
		})
		return map[string]any{"prices": n}, err

	case KindBackup:
		if r.BackupKey == nil {
			return nil, fmt.Errorf("BACKUP_KEY is not set")
		}
		key, size, err := backup.Run(ctx, r.SysDSN, r.BackupKey, r.Store, r.now())
		return map[string]any{"object_key": key, "bytes": size}, err
	}
	return nil, fmt.Errorf("unknown job kind %q", c.kind)
}

// SplitwiseFromEnv builds each connection's client. A Composio connection reads through the
// deployment's Composio project (composio, from COMPOSIO_API_KEY) and that member's connected
// account; an env connection uses the env vars it names: the REST API with a key, or a legacy MCP
// gateway (URL + key) when it was linked with -mcp-url-env.
func SplitwiseFromEnv(baseURL string, composio *splitwise.Composio) func(c splitwise.Connection) (splitwise.API, error) {
	return func(c splitwise.Connection) (splitwise.API, error) {
		if c.Provider == splitwise.ProviderComposio {
			if composio == nil {
				return nil, splitwise.ErrNotConfigured
			}
			if c.ComposioAccountID == "" {
				return nil, fmt.Errorf("member %d has no linked Splitwise account", c.MemberID)
			}
			return composio.API(c.ComposioUserID, c.ComposioAccountID), nil
		}
		t, err := c.Transport()
		if err != nil {
			return nil, err
		}
		return splitwise.NewAPI(t, c.MemberID, baseURL, os.Getenv)
	}
}

// ErrNoJob: RunNow found no job of that kind for the household (or it is running right now).
var ErrNoJob = errors.New("tick: no such job, or it is running")

// RunNow runs one household's job of a kind at once, for a member checking a fix (Kairav 2026-12-17:
// "create some hooks which you can trigger for rereads ... don't change the frequencies"). Its
// schedule is left as it was: next_run_at is put back after the run, so the regular runs come at
// their usual times. A job the tick (or another hook call) is running right now is refused (ErrNoJob).
func (r *Runner) RunNow(ctx context.Context, hh int64, kind, scope string) (JobResult, error) {
	res := JobResult{Kind: kind, HouseholdID: &hh}
	if err := r.ensureJobs(ctx); err != nil {
		return res, err
	}
	// Claim it only if nobody is running it: claimed_until is set by the tick and by this hook for
	// the length of a run. next_run_at is left alone, so the schedule stays as it was.
	var c claimed
	err := r.Sys.QueryRow(ctx, `WITH j AS (SELECT id FROM job WHERE household_id = $1 AND kind = $2
			AND ($4 = '' OR scope = $4) AND (claimed_until IS NULL OR claimed_until < now())
			ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
		UPDATE job SET claimed_until = now() + $3::interval FROM j WHERE job.id = j.id
		RETURNING job.id, job.kind, job.household_id, job.scope`, hh, kind, lease.String(), scope).
		Scan(&c.id, &c.kind, &c.hh, &c.scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNoJob
	}
	if err != nil {
		return res, err
	}
	res.Scope = c.scope
	if r.Budget == 0 {
		ctx = context.WithValue(ctx, runEndKey{}, time.Now().Add(defaultBudget))
	} else {
		ctx = context.WithValue(ctx, runEndKey{}, time.Now().Add(r.Budget))
	}
	detail, err := r.runOne(ctx, &c)
	res.Detail = detail
	res.OK = err == nil
	var errText *string
	if err != nil {
		res.Error = err.Error()
		errText = &res.Error
	}
	if _, uerr := r.Sys.Exec(context.WithoutCancel(ctx), `UPDATE job SET last_run_at = now(), last_ok = $2, last_error = $3,
		runs = runs + 1, claimed_until = NULL WHERE id = $1`, c.id, res.OK, errText); uerr != nil {
		return res, uerr
	}
	return res, nil
}
