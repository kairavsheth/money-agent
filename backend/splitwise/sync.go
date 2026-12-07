package splitwise

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Connection is one member's linked Splitwise account.
type Connection struct {
	ID              int64
	HouseholdID     int64
	MemberID        int64
	MemberName      string
	SplitwiseUserID int64  // 0 until the first link completes
	TokenEnv        string // provider env: Transport.String(), which env vars hold the secrets
	Provider        string // ProviderEnv or ProviderComposio
	Status          string // StatusPending, StatusActive, StatusExpired or StatusRevoked
	// Composio: the member's Composio user, the connected account sync reads, and a link still
	// waiting for the member in the browser.
	ComposioUserID    string
	ComposioAccountID string
	PendingAccountID  string
}

const (
	ProviderEnv      = "env"
	ProviderComposio = "composio"

	StatusPending = "pending" // never linked yet
	StatusActive  = "active"
	StatusExpired = "expired" // the grant stopped working: link again
	StatusRevoked = "revoked" // unlinked
)

// Transport is how an env connection reaches Splitwise.
func (c Connection) Transport() (Transport, error) { return ParseTransport(c.TokenEnv) }

// Link records a member's Splitwise identity reached through env vars. The secrets (a REST API key,
// or an MCP gateway's URL and key) live in secrets exposed to the service as environment variables;
// tokenEnv names them (Transport.String) and is all that is stored. It replaces a Composio link;
// the caller deletes that connected account at Composio.
func Link(ctx context.Context, q db.Q, householdID, memberID, splitwiseUserID int64, tokenEnv string) error {
	_, err := q.Exec(ctx, `INSERT INTO splitwise_connection (household_id, member_id, splitwise_user_id, token_env,
			provider, status, linked_at)
		VALUES ($1, $2, $3, $4, 'env', 'active', now()) ON CONFLICT (member_id) DO UPDATE
		SET splitwise_user_id = EXCLUDED.splitwise_user_id, token_env = EXCLUDED.token_env, provider = 'env',
			status = 'active', status_reason = NULL, composio_account_id = NULL, pending_account_id = NULL,
			linked_at = now(), unlinked_at = NULL`,
		householdID, memberID, splitwiseUserID, tokenEnv)
	return err
}

const connectionCols = `c.id, c.household_id, c.member_id, m.display_name, COALESCE(c.splitwise_user_id, 0),
	COALESCE(c.token_env, ''), c.provider, c.status, COALESCE(c.composio_user_id, ''),
	COALESCE(c.composio_account_id, ''), COALESCE(c.pending_account_id, '')`

func Connections(ctx context.Context, q db.Q) ([]Connection, error) {
	rows, err := q.Query(ctx, `SELECT `+connectionCols+`
		FROM splitwise_connection c JOIN member m ON m.id = c.member_id ORDER BY c.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Connection])
}

func GetConnection(ctx context.Context, q db.Q, memberID int64) (Connection, error) {
	rows, err := q.Query(ctx, `SELECT `+connectionCols+`
		FROM splitwise_connection c JOIN member m ON m.id = c.member_id WHERE c.member_id = $1`, memberID)
	if err != nil {
		return Connection{}, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Connection])
}

// Expire marks a connection whose grant stopped working and asks the member, once per connected
// account, to link Splitwise again. Sync skips it until they do; synced data stays.
func Expire(ctx context.Context, q db.Q, c Connection, reason string) error {
	if _, err := q.Exec(ctx, `UPDATE splitwise_connection SET status = 'expired', status_reason = $2
		WHERE id = $1 AND status = 'active'`, c.ID, truncate(reason, 500)); err != nil {
		return err
	}
	ref := c.ComposioAccountID
	if ref == "" {
		ref = c.Provider
	}
	_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &c.MemberID, Kind: "splitwise_relink",
		DedupeKey: fmt.Sprintf("sw-relink:%d:%s", c.MemberID, ref),
		Title:     "Splitwise stopped syncing: link your Splitwise again",
		Payload:   map[string]any{"reason": truncate(reason, 300)}})
	return err
}

// resolveRelink closes the member's open "link again" items once a link works.
func resolveRelink(ctx context.Context, q db.Q, memberID int64) error {
	_, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE member_id = $1 AND kind = 'splitwise_relink' AND status = 'open'`, memberID)
	return err
}

type SyncResult struct {
	Fetched  int `json:"fetched"`
	Posted   int `json:"posted"`
	Reversed int `json:"reversed"`
	Skipped  int `json:"skipped"`
}

// Overlap re-reads a little before the cursor; already-seen versions are skipped.
const overlap = 2 * time.Minute

// Sync pulls expenses updated since the member's cursor and keeps the ledger in step:
//
//   - For each person the member shares an expense with, Assets:Splitwise:<Member>:<Person> moves by what
//     that person owes the member (+) or the member owes them (-), taken from the expense's repayments.
//   - Ordinary expenses balance against Expenses:Splitwise:Uncategorized, which reclassifies the part of a
//     bank-statement debit that others owe back (or adds the member's share of something someone else paid).
//   - Settle-up payments balance against Assets:Clearing:Splitwise-Settlements until P3 pairs them with
//     the bank transfer.
//   - An edited expense reverses its previous entry and posts the new version; a deleted one is reversed.
//
// It runs as the system.
func Sync(ctx context.Context, tx pgx.Tx, c Connection, api API, now time.Time) (SyncResult, error) {
	var res SyncResult
	scope := fmt.Sprintf("member:%d", c.MemberID)
	var cursor time.Time
	var cs string
	err := tx.QueryRow(ctx, `SELECT cursor FROM sync_cursor WHERE source = 'splitwise' AND scope = $1`, scope).Scan(&cs)
	if err == nil {
		cursor, _ = time.Parse(time.RFC3339Nano, cs)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return res, err
	}
	since := cursor
	if !since.IsZero() {
		since = since.Add(-overlap)
	}
	exps, err := api.Expenses(ctx, since)
	if err != nil {
		return res, err
	}
	res.Fetched = len(exps)
	maxSeen := cursor
	for _, e := range exps {
		if e.UpdatedAt.After(maxSeen) {
			maxSeen = e.UpdatedAt
		}
		changed, err := applyExpense(ctx, tx, c, e, now, &res)
		if err != nil {
			return res, fmt.Errorf("expense %d: %w", e.ID, err)
		}
		if !changed {
			res.Skipped++
		}
	}
	if !maxSeen.IsZero() {
		if _, err := tx.Exec(ctx, `INSERT INTO sync_cursor (source, scope, household_id, cursor, updated_at)
			VALUES ('splitwise', $1, $2, $3, now()) ON CONFLICT (source, scope) DO UPDATE SET cursor = EXCLUDED.cursor, updated_at = now()`,
			scope, c.HouseholdID, maxSeen.UTC().Format(time.RFC3339Nano)); err != nil {
			return res, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE splitwise_connection SET last_synced_at = $2 WHERE id = $1`, c.ID, now)
	return res, err
}

func applyExpense(ctx context.Context, tx pgx.Tx, c Connection, e Expense, now time.Time, res *SyncResult) (bool, error) {
	var linkID int64
	var prevEntry *int64
	var prevUpdated time.Time
	var prevDeleted bool
	var prevRaw *int64
	err := tx.QueryRow(ctx, `SELECT id, entry_id, remote_updated_at, remote_deleted, raw_event_id FROM splitwise_link
		WHERE member_id = $1 AND splitwise_expense_id = $2 FOR UPDATE`, c.MemberID, e.ID).
		Scan(&linkID, &prevEntry, &prevUpdated, &prevDeleted, &prevRaw)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if found && !e.UpdatedAt.After(prevUpdated) {
		return false, nil
	}
	deleted := e.DeletedAt != nil
	if !found && deleted {
		return false, nil // never seen, already gone
	}

	// Raw event for this version of the expense.
	desc := e.Description
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s|%v", e.ID, e.UpdatedAt.Format(time.RFC3339Nano), e.Cost, desc, deleted)))
	ref := fmt.Sprintf("%d:%d:%s", c.MemberID, e.ID, e.UpdatedAt.UTC().Format(time.RFC3339Nano))
	var evID int64
	err = tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'splitwise', $3, $4, 'splitwise', $5, $6) ON CONFLICT DO NOTHING RETURNING id`,
		c.HouseholdID, c.MemberID, ref, now, desc, hex.EncodeToString(sum[:])).Scan(&evID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT id FROM raw_event WHERE household_id = $1 AND source = 'splitwise' AND source_ref = $2`,
			c.HouseholdID, ref).Scan(&evID)
	}
	if err != nil {
		return false, err
	}

	day := e.Date.In(ist)
	day = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	cur := e.CurrencyCode
	if found {
		// The bank entry matched to the previous version doesn't necessarily explain this one: undo
		// its reclass and let the matcher pair the new version afresh.
		if err := unmatch(ctx, tx, c.HouseholdID, linkID, deleted); err != nil {
			return false, err
		}
	}
	if prevEntry != nil {
		// The member's category for it goes with the old version and is made again on the new one.
		if prevRaw != nil {
			if err := undoMoves(ctx, tx, c.HouseholdID, *prevRaw, *prevEntry, day); err != nil {
				return false, err
			}
		}
		if _, err := ledger.Reverse(ctx, tx, c.HouseholdID, *prevEntry, day,
			fmt.Sprintf("Splitwise %d changed: reverse previous version", e.ID), "system"); err != nil {
			return false, err
		}
		res.Reversed++
	}

	var paid *int64
	if p, _, err := memberShares(e, c.SplitwiseUserID); err == nil {
		paid = &p
	} else if !deleted && cur == "INR" {
		return false, err
	}
	var newEntry *int64
	var total, share int64
	if !deleted {
		if cur != "INR" {
			_, err := inbox.Open(ctx, tx, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &c.MemberID, Kind: "unsupported_currency",
				DedupeKey: fmt.Sprintf("sw-cur:%d:%d", c.MemberID, e.ID),
				Title:     fmt.Sprintf("Splitwise expense %q is in %s, which isn't supported yet", desc, cur),
				Payload:   map[string]any{"splitwise_expense_id": e.ID, "currency": cur}})
			if err != nil {
				return false, err
			}
		} else {
			id, t, s, err := postExpense(ctx, tx, c, e, day, evID)
			if err != nil {
				return false, err
			}
			newEntry, total, share = id, t, s
			if id != nil {
				res.Posted++
			}
		}
	}
	if found {
		_, err = tx.Exec(ctx, `UPDATE splitwise_link SET entry_id = $2, group_id = $3, total_paise = $4, my_share_paise = $5,
			remote_updated_at = $6, remote_deleted = $7, last_synced_at = now(), raw_event_id = $8, currency = $9,
			paid_share_paise = $10, is_payment = $11, description = $12, expense_date = $13 WHERE id = $1`,
			linkID, newEntry, e.GroupID, total, share, e.UpdatedAt, deleted, evID, cur, paid, e.Payment, desc, day)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO splitwise_link (household_id, member_id, entry_id, splitwise_expense_id, group_id,
			total_paise, my_share_paise, remote_updated_at, remote_deleted, raw_event_id, currency,
			paid_share_paise, is_payment, description, expense_date)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			c.HouseholdID, c.MemberID, newEntry, e.ID, e.GroupID, total, share, e.UpdatedAt, deleted, evID, cur,
			paid, e.Payment, desc, day)
	}
	if err != nil || !found || newEntry == nil {
		return true, err
	}
	// Comments on the old version stay with the expense.
	if prevRaw != nil {
		if _, err := tx.Exec(ctx, `UPDATE txn_comment SET entry_id = $2 WHERE household_id = $3 AND entry_id IN
			(SELECT id FROM journal_entry WHERE raw_event_id = $1)`, *prevRaw, *newEntry, c.HouseholdID); err != nil {
			return true, err
		}
	}
	return true, refile(ctx, tx, c.HouseholdID, linkID, desc)
}

var ist = time.FixedZone("IST", 5*3600+1800)

// memberShares is what the member paid and what their share was on an expense (on a settle-up:
// what they paid and what they received).
func memberShares(e Expense, uid int64) (paid, owed int64, err error) {
	for _, u := range e.Users {
		id := u.UserID
		if id == 0 {
			id = u.User.ID
		}
		if id != uid {
			continue
		}
		if paid, err = money.ParsePaise(orZero(u.PaidShare)); err != nil {
			return 0, 0, err
		}
		if owed, err = money.ParsePaise(orZero(u.OwedShare)); err != nil {
			return 0, 0, err
		}
		return paid, owed, nil
	}
	return 0, 0, nil
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// postExpense writes the member's side of one INR expense. It returns a nil entry when the member
// owes and is owed nothing on it.
func postExpense(ctx context.Context, tx pgx.Tx, c Connection, e Expense, day time.Time, evID int64) (*int64, int64, int64, error) {
	total, err := money.ParsePaise(e.Cost)
	if err != nil {
		return nil, 0, 0, err
	}
	var share int64
	names := map[int64]string{}
	for _, u := range e.Users {
		uid := u.UserID
		if uid == 0 {
			uid = u.User.ID
		}
		names[uid] = u.User.Name()
		if uid == c.SplitwiseUserID {
			if share, err = money.ParsePaise(u.OwedShare); err != nil {
				return nil, 0, 0, err
			}
		}
	}
	delta := map[int64]int64{} // other person -> what they owe the member (+) on this expense
	for _, r := range e.Repayments {
		amt, err := money.ParsePaise(r.Amount)
		if err != nil {
			return nil, 0, 0, err
		}
		switch c.SplitwiseUserID {
		case r.To:
			delta[r.From] += amt
		case r.From:
			delta[r.To] -= amt
		}
	}
	var ps []ledger.Posting
	var net int64
	ids := sortedKeys(delta)
	for _, uid := range ids {
		d := delta[uid]
		if d == 0 {
			continue
		}
		acc, err := personAccount(ctx, tx, c, uid, names[uid])
		if err != nil {
			return nil, 0, 0, err
		}
		ps = append(ps, ledger.Posting{AccountID: acc, Paise: d})
		net += d
	}
	if len(ps) == 0 {
		return nil, total, share, nil
	}
	key := ledger.KeySplitwiseExpense
	if e.Payment {
		key = ledger.KeySplitwiseClearing
	}
	counter, err := ledger.SystemAccount(ctx, tx, c.HouseholdID, key)
	if err != nil {
		return nil, 0, 0, err
	}
	ps = append(ps, ledger.Posting{AccountID: counter, Paise: -net})
	narr := "Splitwise: " + e.Description
	if e.Payment {
		narr = "Splitwise settle-up: " + e.Description
	}
	id, err := ledger.Post(ctx, tx, ledger.Entry{HouseholdID: c.HouseholdID, Date: day, Narration: narr,
		RawEventID: &evID, CreatedBy: "system", Postings: ps})
	if err != nil {
		return nil, 0, 0, err
	}
	return &id, total, share, nil
}

func sortedKeys(m map[int64]int64) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// personAccount returns the member's receivable/payable account with one Splitwise user.
func personAccount(ctx context.Context, tx pgx.Tx, c Connection, uid int64, name string) (int64, error) {
	var acc int64
	err := tx.QueryRow(ctx, `SELECT account_id FROM splitwise_person WHERE member_id = $1 AND splitwise_user_id = $2`,
		c.MemberID, uid).Scan(&acc)
	if err == nil {
		return acc, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if name == "" {
		name = "User"
	}
	acctName := fmt.Sprintf("Assets:Splitwise:%s:%s-%d", ledger.Component(c.MemberName), ledger.Component(name), uid)
	owner := c.MemberID
	acc, err = ledger.EnsureAccount(ctx, tx, c.HouseholdID, acctName, "asset", &owner)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO splitwise_person (household_id, member_id, splitwise_user_id, name, account_id)
		VALUES ($1, $2, $3, $4, $5)`, c.HouseholdID, c.MemberID, uid, name, acc)
	return acc, err
}

// Mismatch is a friend whose Splitwise balance differs from the ledger.
type Mismatch struct {
	SplitwiseUserID int64  `json:"splitwise_user_id"`
	Name            string `json:"name"`
	Splitwise       int64  `json:"splitwise_paise"`
	Ledger          int64  `json:"ledger_paise"`
}

// CheckBalances compares Splitwise's INR balance with each friend against the ledger and opens an
// inbox item for the member for every difference. This is the P0 exit check for Splitwise.
func CheckBalances(ctx context.Context, tx pgx.Tx, c Connection, api API) ([]Mismatch, error) {
	friends, err := api.Friends(ctx)
	if err != nil {
		return nil, err
	}
	ledgerBal := map[int64]int64{}
	names := map[int64]string{}
	rows, err := tx.Query(ctx, `SELECT sp.splitwise_user_id, sp.name, COALESCE(SUM(p.amount_paise), 0)
		FROM splitwise_person sp LEFT JOIN posting p ON p.account_id = sp.account_id
		WHERE sp.member_id = $1 GROUP BY sp.splitwise_user_id, sp.name`, c.MemberID)
	if err != nil {
		return nil, err
	}
	var uid, b int64
	var name string
	if _, err := pgx.ForEachRow(rows, []any{&uid, &name, &b}, func() error {
		ledgerBal[uid], names[uid] = b, name
		return nil
	}); err != nil {
		return nil, err
	}
	remote := map[int64]int64{}
	for _, f := range friends {
		names[f.ID] = User{FirstName: f.FirstName, LastName: f.LastName}.Name()
		for _, bal := range f.Balance {
			if bal.CurrencyCode != "INR" {
				continue
			}
			v, err := money.ParsePaise(bal.Amount)
			if err != nil {
				return nil, err
			}
			remote[f.ID] += v
		}
	}
	all := map[int64]int64{}
	for k := range ledgerBal {
		all[k] = 0
	}
	for k := range remote {
		all[k] = 0
	}
	var out []Mismatch
	for _, id := range sortedKeys(all) {
		if remote[id] == ledgerBal[id] {
			continue
		}
		m := Mismatch{id, names[id], remote[id], ledgerBal[id]}
		out = append(out, m)
		if _, err := inbox.Open(ctx, tx, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &c.MemberID, Kind: "splitwise_mismatch",
			DedupeKey: fmt.Sprintf("sw-bal:%d:%d:%d:%d", c.MemberID, id, m.Splitwise, m.Ledger),
			Title: fmt.Sprintf("Splitwise says %s is %s, the ledger says %s", m.Name,
				money.Format(m.Splitwise), money.Format(m.Ledger)),
			Payload: m}); err != nil {
			return nil, err
		}
	}
	return out, nil
}
