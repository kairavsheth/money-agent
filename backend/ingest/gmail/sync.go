package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ingest/email"
	"github.com/kairavsheth/money-agent/backend/secrets"
)

const (
	// batch is how many messages are triaged together (one model call for the undecided ones).
	batch = 25
	// refillBelow: new ids are looked for only when the queue is shorter than this.
	refillBelow = 500
)

// Syncer reads linked mailboxes. One Sync call handles one mailbox and stops at the deadline;
// whatever is left stays queued (as Gmail ids only) for the next /tick.
type Syncer struct {
	Sys    *pgxpool.Pool
	Google *Google
	Key    []byte
	Intake *email.Intake
	LLM    Triager // nil: what the rules leave undecided is skipped
	Now    func() time.Time
	Log    *slog.Logger
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// SyncResult is what one run did.
type SyncResult struct {
	Found   int `json:"found"`   // new ids queued
	Checked int `json:"checked"` // triaged
	Kept    int `json:"kept"`    // stored as email
	Skipped int `json:"skipped"` // not money mail; nothing kept
	Queued  int `json:"queued"`  // left for the next run
	// Deferred: undecided by the rules and the triage model failed; queued for a later run.
	Deferred int `json:"deferred,omitempty"`
	// External: old mail of a backfill the rules can't decide, set aside for the backfill processor.
	External int    `json:"external,omitempty"`
	Status   string `json:"status,omitempty"`
	// More: mail is still queued or a look back still has pages, so the job should run again soon.
	More bool           `json:"more,omitempty"`
	Why  map[string]int `json:"why,omitempty"` // triage reasons, counted
	// Moved / Dropped: stored mail moved to another member, or set aside as sent to an alias not
	// read, after the mailbox's aliases changed.
	Moved   int `json:"moved,omitempty"`
	Dropped int `json:"dropped,omitempty"`
}

type conn struct {
	id, household, linkedBy int64
	address, status         string
	member                  *int64
	shared                  bool
	sealed                  []byte
	historyID               *string
	queue                   []string
	backfillAfter           *time.Time
	backfillPage            *string
	backfillDone            bool
	backfillBefore          *time.Time
	backfillListed          int
	coveredFrom             *time.Time
	reattribute             bool
	lastSynced              *time.Time
	linkedAt                time.Time
}

func (s *Syncer) load(ctx context.Context, id int64) (conn, error) {
	var c conn
	err := s.Sys.QueryRow(ctx, `SELECT id, household_id, linked_by, address, status, member_id, shared, refresh_token_sealed,
			history_id, queue, backfill_after, backfill_page, backfill_done, last_synced_at, linked_at, backfill_before, backfill_listed,
			covered_from, reattribute
		FROM gmail_connection WHERE id = $1`, id).Scan(&c.id, &c.household, &c.linkedBy, &c.address, &c.status, &c.member,
		&c.shared, &c.sealed, &c.historyID, &c.queue, &c.backfillAfter, &c.backfillPage, &c.backfillDone, &c.lastSynced, &c.linkedAt,
		&c.backfillBefore, &c.backfillListed, &c.coveredFrom, &c.reattribute)
	return c, err
}

// Sync reads one mailbox: finds new message ids, then triages and stores what it can before the
// deadline. A grant Google refuses marks the mailbox expired and asks for a new sign-in (once);
// that is not an error.
func (s *Syncer) Sync(ctx context.Context, id int64, deadline time.Time) (res SyncResult, err error) {
	defer func() {
		if err != nil {
			// The app shows why a mailbox isn't being read, not "waiting for the first read" forever.
			if _, uerr := s.Sys.Exec(context.WithoutCancel(ctx), `UPDATE gmail_connection SET status_reason = $2
				WHERE id = $1 AND status = 'active'`, id, clipReason(err.Error())); uerr != nil {
				s.log().Warn("gmail: record sync error", "connection", id, "err", uerr)
			}
			s.log().Warn("gmail sync failed", "connection", id, "err", err)
		}
	}()
	res = SyncResult{Why: map[string]int{}}
	c, err := s.load(ctx, id)
	if err != nil {
		return res, err
	}
	if c.status != "active" {
		res.Status = c.status
		return res, nil
	}
	if s.Google == nil || len(s.Key) != 32 || s.Intake == nil {
		return res, ErrNotConfigured
	}
	if c.reattribute {
		if res.Moved, res.Dropped, err = s.Reattribute(ctx, c.id); err != nil {
			return res, err
		}
	}
	if err := s.fillSentTo(ctx, c); err != nil {
		return res, err
	}
	tok, err := secrets.OpenBytes(s.Key, tokenLabel(c.id), c.sealed)
	if err != nil {
		return res, err
	}
	access, err := s.Google.Access(ctx, string(tok))
	if errors.Is(err, ErrGrantRevoked) {
		res.Status = "expired"
		return res, s.expire(ctx, c, err.Error())
	}
	if err != nil {
		return res, err
	}
	mb := s.Google.Session(access)

	if len(c.queue) < refillBelow {
		n, err := s.refill(ctx, mb, &c)
		res.Found = n
		if errors.Is(err, ErrGrantRevoked) {
			res.Status = "expired"
			return res, s.expire(ctx, c, err.Error())
		}
		if err != nil {
			return res, err
		}
	}

	// Mail the backfill processor answered (or handed back) comes back to the front of the queue.
	if back, err := s.externalBack(ctx, c); err != nil {
		return res, err
	} else if len(back) > 0 {
		c.queue = append(back, c.queue...)
	}
	lane, err := external.Open(ctx, s.Sys, c.household)
	if err != nil {
		return res, err
	}

	rules, err := s.rules(ctx, c.household)
	if err != nil {
		return res, err
	}
	aliases, err := s.aliases(ctx, c.id)
	if err != nil {
		return res, err
	}
	var runErr error
	// When the triage model fails, the mail the rules decided is still read; only the undecided
	// messages wait, at the back of the queue, for the model on a later run. pending counts the ids
	// this run started with, so the deferred ones are not cycled through again in the same run.
	var model modelState
	pending := len(c.queue)
	for pending > 0 && s.now().Before(deadline) && time.Now().Before(deadline) {
		n := min(batch, pending)
		deferred, err := s.process(ctx, mb, c, rules, aliases, c.queue[:n], &res, &model, lane)
		if err != nil {
			if errors.Is(err, ErrGrantRevoked) {
				res.Status = "expired"
				runErr = s.expire(ctx, c, err.Error())
			} else {
				runErr = err
			}
			break
		}
		pending -= n
		c.queue = append(slices.Clone(c.queue[n:]), deferred...)
		res.Deferred += len(deferred)
		if _, err := s.Sys.Exec(ctx, `UPDATE gmail_connection SET queue = $2 WHERE id = $1`, c.id, c.queue); err != nil {
			return res, err
		}
	}
	res.Queued = len(c.queue)
	// Only undecided mail left behind a failing model: the next tick tries again, not this one.
	res.More = res.Queued > res.Deferred || (!c.backfillDone && c.backfillAfter != nil)
	if runErr == nil {
		var reason *string
		if model.err != nil {
			r := clipReason(fmt.Sprintf("%d emails wait for the email sorting model: %v", res.Deferred, model.err))
			reason = &r
			s.log().Warn("gmail: email triage model failed; undecided mail deferred", "connection", c.id,
				"deferred", res.Deferred, "err", model.err)
		}
		_, runErr = s.Sys.Exec(ctx, `UPDATE gmail_connection SET last_synced_at = $2, status_reason = $3 WHERE id = $1 AND status = 'active'`,
			c.id, s.now(), reason)
	}
	return res, runErr
}

// modelState remembers, for one run, that the triage model failed, so it is not called again
// for every batch.
type modelState struct{ err error }

func clipReason(s string) string {
	if r := []rune(s); len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return s
}

// refill queues the ids Gmail's history lists since the cursor, then one page of the look back.
func (s *Syncer) refill(ctx context.Context, mb *Session, c *conn) (int, error) {
	seen := map[string]bool{}
	for _, id := range c.queue {
		seen[id] = true
	}
	var found []string
	add := func(ids []string) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				found = append(found, id)
			}
		}
	}
	history := ""
	if c.historyID != nil {
		history = *c.historyID
	}
	if history == "" {
		p, err := mb.Profile(ctx)
		if err != nil {
			return 0, err
		}
		history = p.HistoryID
	} else {
		page, latest := "", history
		for {
			ids, next, hid, err := mb.History(ctx, history, page)
			if errors.Is(err, ErrHistoryGone) {
				// The cursor is older than Gmail keeps (about a week): read by date from the last sync.
				p, perr := mb.Profile(ctx)
				if perr != nil {
					return 0, perr
				}
				since := c.linkedAt
				if c.lastSynced != nil {
					since = *c.lastSynced
				}
				since = since.Add(-24 * time.Hour)
				if !c.backfillDone && c.backfillAfter != nil && c.backfillAfter.Before(since) {
					// A look back to an older date is running: widen it to now rather than lose it.
					since = *c.backfillAfter
				}
				c.backfillAfter, c.backfillPage, c.backfillDone, c.backfillBefore = &since, nil, false, nil
				latest, found = p.HistoryID, nil
				break
			}
			if err != nil {
				return 0, err
			}
			add(ids)
			if hid != "" {
				latest = hid
			}
			if next == "" {
				break
			}
			page = next
		}
		history = latest
	}
	if !c.backfillDone && c.backfillAfter != nil {
		page := ""
		if c.backfillPage != nil {
			page = *c.backfillPage
		}
		ids, next, err := mb.List(ctx, LookBackQuery(*c.backfillAfter, c.backfillBefore), page)
		if err != nil {
			return 0, err
		}
		before := len(found)
		add(ids)
		c.backfillListed += len(found) - before
		if next == "" {
			c.backfillDone, c.backfillPage, c.backfillBefore = true, nil, nil
			if c.coveredFrom == nil || c.backfillAfter.Before(*c.coveredFrom) {
				c.coveredFrom = c.backfillAfter
			}
		} else {
			c.backfillPage = &next
		}
	} else if c.backfillAfter == nil {
		c.backfillDone = true
	}
	c.queue = append(c.queue, found...)
	c.historyID = &history
	_, err := s.Sys.Exec(ctx, `UPDATE gmail_connection SET queue = $2, history_id = $3, backfill_after = $4, backfill_page = $5,
		backfill_done = $6, backfill_before = $7, backfill_listed = $8, covered_from = $9 WHERE id = $1`,
		c.id, c.queue, history, c.backfillAfter, c.backfillPage, c.backfillDone, c.backfillBefore, c.backfillListed, c.coveredFrom)
	return len(found), err
}

// LookBackQuery is the Gmail search for a look back: mail after the date, and before what an earlier
// look back already read (with a day of overlap; stored messages are not fetched again).
func LookBackQuery(after time.Time, before *time.Time) string {
	q := fmt.Sprintf("after:%d", after.Unix())
	if before != nil {
		q += fmt.Sprintf(" before:%d", before.Add(24*time.Hour).Unix())
	}
	return q
}

func (s *Syncer) rules(ctx context.Context, household int64) (Rules, error) {
	var r Rules
	rows, err := s.Sys.Query(ctx, `SELECT pattern, action FROM email_sender_rule WHERE household_id = $1`, household)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var p, a string
		if err := rows.Scan(&p, &a); err != nil {
			return r, err
		}
		if a == "always" {
			r.Always = append(r.Always, p)
		} else {
			r.Never = append(r.Never, p)
		}
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	// Registry senders that look like addresses or domains (the rest are SMS ids and app packages).
	rows, err = s.Sys.Query(ctx, `SELECT DISTINCT unnest(sender_ids) FROM account_registry WHERE household_id = $1`, household)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return r, err
		}
		p = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(p), "@"))
		if strings.Contains(p, "@") || (strings.Count(p, ".") >= 1 && !strings.HasPrefix(p, "com.") && !strings.HasPrefix(p, "in.")) {
			r.Registry = append(r.Registry, p)
		}
	}
	return r, rows.Err()
}

func (s *Syncer) aliases(ctx context.Context, connID int64) (map[string]int64, error) {
	rows, err := s.Sys.Query(ctx, `SELECT address, CASE WHEN skip THEN 0 ELSE member_id END FROM gmail_alias WHERE connection_id = $1`, connID)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for rows.Next() {
		var a string
		var m int64
		if err := rows.Scan(&a, &m); err != nil {
			return nil, err
		}
		out[a] = m
	}
	return out, rows.Err()
}

// unplus drops a plus tag: kairav+hdfc@x.in -> kairav@x.in.
func unplus(addr string) string {
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return addr
	}
	if p := strings.Index(addr[:at], "+"); p >= 0 {
		return addr[:p] + addr[at:]
	}
	return addr
}

// Recipient decides whose an email is: the first alias it was addressed to, else the mailbox's
// member; a shared mailbox's mail that no alias claims is the household's (filed under the member
// who linked it, unless the mailbox names one). Member 0: the first alias is one not to read.
func Recipient(aliases map[string]int64, to []string, owner *int64, shared bool, linkedBy int64) (member int64, householdShared bool) {
	for _, a := range Addresses(to) {
		if m, ok := aliases[a]; ok {
			return m, false
		}
		if m, ok := aliases[unplus(a)]; ok {
			return m, false
		}
	}
	switch {
	case owner != nil:
		return *owner, shared
	default:
		return linkedBy, true
	}
}

// SentTo is the address a message was sent to, as a card shows it: the alias that decided whose it
// is, else the first address it names (To, Cc, Delivered-To), else the mailbox's own.
func SentTo(aliases map[string]int64, to []string, mailbox string) string {
	addrs := Addresses(to)
	for _, a := range addrs {
		if _, ok := aliases[a]; ok {
			return a
		}
		if _, ok := aliases[unplus(a)]; ok {
			return unplus(a)
		}
	}
	if len(addrs) > 0 {
		return addrs[0]
	}
	return strings.ToLower(mailbox)
}

// process triages and reads one batch. It returns the ids left undecided because the triage
// model failed (they go back on the queue); everything else in the batch is done.
func (s *Syncer) process(ctx context.Context, mb *Session, c conn, rules Rules, aliases map[string]int64, ids []string, res *SyncResult, model *modelState, lane *external.Lane) ([]string, error) {
	// Messages stored before (a second run over the same ids) are not fetched again.
	var known []string
	rows, err := s.Sys.Query(ctx, `SELECT gmail_id FROM email_message WHERE gmail_connection_id = $1 AND gmail_id = ANY($2)`, c.id, ids)
	if err != nil {
		return nil, err
	}
	if known, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, err
	}
	subjects := make([]string, len(ids))
	for i, id := range ids {
		subjects[i] = ExternalSubject(c.id, id)
	}
	ext, err := s.externalItems(ctx, c.household, subjects)
	if err != nil {
		return nil, err
	}
	var heads []Header
	var verdicts []Verdict
	var open []int // positions the model decides
	var deferred []string
	var answered []int64 // external items used in this batch
	var handedBack []int64
	for _, id := range ids {
		it, hasExt := ext[ExternalSubject(c.id, id)]
		if slices.Contains(known, id) {
			if hasExt {
				answered = append(answered, it.ID)
			}
			continue
		}
		h, err := mb.Metadata(ctx, id)
		if err != nil {
			if strings.Contains(err.Error(), ": 404 ") {
				continue // deleted since it was listed
			}
			return nil, err
		}
		if m, _ := Recipient(aliases, h.To, c.member, c.shared, c.linkedBy); m == 0 {
			// Sent to an alias the household doesn't read: dropped before anything is fetched.
			res.Checked++
			res.Skipped++
			res.Why["alias not read"]++
			if hasExt {
				handedBack = append(handedBack, it.ID)
			}
			continue
		}
		if hasExt && it.State == external.StatePending {
			continue // still waiting for the backfill processor (listed again by Gmail)
		}
		if hasExt && (it.State == external.StateAnswered || it.State == external.StateApplied) && it.Answer != nil {
			// The backfill processor read this one's sender and subject.
			var a TriageAnswer
			_ = json.Unmarshal(it.Answer, &a)
			heads = append(heads, h)
			verdicts = append(verdicts, Verdict{Keep: a.Keep, Kind: a.Kind, Why: "backfill processor"})
			if it.State == external.StateAnswered {
				answered = append(answered, it.ID)
			}
			continue
		}
		v, ok := FirstPass(h, rules)
		if !ok && lane.Takes(h.Date) && !hasExt {
			// Old mail of a backfill the rules can't decide: set aside for the backfill processor.
			item := RedactedItem(h)
			if err := external.Enqueue(ctx, s.Sys, c.household, lane, external.KindTriage, ExternalSubject(c.id, id),
				TriageItemOut{From: item.From, Subject: item.Subject, Date: h.Date, Mailbox: c.address}, ""); err != nil {
				return nil, err
			}
			res.External++
			continue
		}
		if hasExt && it.State == external.StateReleased {
			handedBack = append(handedBack, it.ID)
		}
		heads = append(heads, h)
		verdicts = append(verdicts, v)
		if !ok {
			open = append(open, len(heads)-1)
		}
	}
	wait := make([]bool, len(heads)) // undecided, the model failed: back on the queue
	if len(open) > 0 {
		if s.LLM == nil {
			for _, i := range open {
				verdicts[i] = Verdict{Why: "undecided, no model"}
			}
		} else {
			items := make([]TriageItem, len(open))
			for j, i := range open {
				items[j] = RedactedItem(heads[i])
			}
			var got []Verdict
			err := model.err
			if err == nil {
				if got, err = s.LLM.Triage(ctx, c.household, items); err != nil {
					model.err = err
				}
			}
			if err != nil {
				for _, i := range open {
					wait[i] = true
					deferred = append(deferred, heads[i].ID)
				}
			} else {
				for j, i := range open {
					if j < len(got) {
						verdicts[i] = got[j]
						verdicts[i].Why = "model"
					}
				}
			}
		}
	}
	for i, h := range heads {
		if wait[i] {
			continue
		}
		v := verdicts[i]
		res.Checked++
		res.Why[v.Why]++
		if !v.Keep {
			res.Skipped++
			continue
		}
		raw, err := mb.Raw(ctx, h.ID)
		if err != nil {
			return nil, err
		}
		member, shared := Recipient(aliases, h.To, c.member, c.shared, c.linkedBy)
		_, err = s.Intake.Receive(ctx, email.Envelope{HouseholdID: c.household, MemberID: member, From: Address(h.From),
			To: c.address, SentTo: SentTo(aliases, h.To, c.address), Kind: v.Kind, GmailConnectionID: c.id, GmailID: h.ID, Shared: shared, ReceivedAt: h.Date}, raw)
		if errors.Is(err, email.ErrNotEmail) {
			s.log().Warn("gmail message is not readable mail", "connection", c.id, "gmail_id", h.ID)
			continue
		}
		if err != nil {
			return nil, err
		}
		res.Kept++
	}
	now := s.now()
	for _, id := range answered {
		if err := external.SetState(ctx, s.Sys, id, external.StateApplied, nil, "", now); err != nil {
			return nil, err
		}
	}
	for _, id := range handedBack {
		if err := external.SetState(ctx, s.Sys, id, external.StateDropped, nil, "", now); err != nil {
			return nil, err
		}
	}
	return deferred, nil
}

// expire marks the mailbox as needing a new sign-in and asks for one.
func (s *Syncer) expire(ctx context.Context, c conn, reason string) error {
	return db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE gmail_connection SET status = 'expired', status_reason = $2 WHERE id = $1`, c.id, reason); err != nil {
			return err
		}
		who := c.linkedBy
		if c.member != nil {
			who = *c.member
		}
		_, err := inbox.Open(ctx, tx, inbox.Item{HouseholdID: c.household, MemberID: &who, Kind: "gmail_relink",
			DedupeKey: fmt.Sprintf("gmail_relink:%d:%d", c.id, s.now().Unix()),
			Title:     "Sign in to " + c.address + " again so its mail keeps being read",
			Payload:   map[string]any{"connection_id": c.id, "address": c.address, "reason": reason}})
		return err
	})
}

// Active lists the mailboxes to sync, for /tick.
func Active(ctx context.Context, q db.Q) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT id FROM gmail_connection WHERE status = 'active' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}
