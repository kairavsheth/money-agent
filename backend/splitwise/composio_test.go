package splitwise_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/splitwise/composiotest"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// toolFor answers Composio's Splitwise tools from the fake's data as Splitwise user uid, paging
// expenses by limit/offset.
func toolFor(f *fakeSplitwise, uid int64, first string) composiotest.Tool {
	return func(tool string, args map[string]any) (any, error) {
		switch tool {
		case "SPLITWISE_GET_CURRENT_USER":
			return map[string]any{"user": map[string]any{"id": uid, "first_name": first, "last_name": nil}}, nil
		case "SPLITWISE_GET_FRIENDS":
			return map[string]any{"friends": f.friends[f.round]}, nil
		case "SPLITWISE_GET_EXPENSES":
			all := f.expenses[f.round]
			off, _ := args["offset"].(float64)
			lim, ok := args["limit"].(float64)
			if !ok {
				return map[string]any{"expenses": all}, nil
			}
			end := min(int(off)+int(lim), len(all))
			page := []map[string]any{}
			if int(off) < len(all) {
				page = all[int(off):end]
			}
			return map[string]any{"expenses": page}, nil
		}
		return nil, fmt.Errorf("unknown tool %s", tool)
	}
}

func newComposio(srv *composiotest.Server) *splitwise.Composio {
	// A small page so the fixtures' expenses take more than one call.
	return &splitwise.Composio{BaseURL: srv.URL, APIKey: composiotest.Key, AuthConfigID: "ac_splitwise", PageSize: 3}
}

// The sync test's two rounds, read through Composio's tool-execution API: same ledger results.
func TestSyncThroughComposio(t *testing.T) {
	var srv *composiotest.Server
	var accID string
	testSync(t, func(t *testing.T, f *fakeSplitwise) splitwise.API {
		srv = composiotest.New(t)
		c := newComposio(srv)
		acc, err := c.Link(context.Background(), "money-1-1")
		if err != nil {
			t.Fatal(err)
		}
		accID = acc.ID
		srv.Allow(acc.ID, toolFor(f, me, "Kairav"))
		return c.API("money-1-1", acc.ID)
	})
	var after []string
	for _, c := range srv.Calls() {
		if c.AccountID != accID || c.UserID != "money-1-1" {
			t.Fatalf("call for another account: %+v", c)
		}
		if c.Tool == "SPLITWISE_GET_EXPENSES" && c.Args["offset"].(float64) == 0 {
			ua, _ := c.Args["updated_after"].(string)
			after = append(after, ua)
		}
		for k := range c.Args {
			if k != "updated_after" && k != "limit" && k != "offset" {
				t.Fatalf("undeclared argument sent: %+v", c)
			}
		}
	}
	// First sync reads everything; later ones pass the cursor minus the overlap.
	if len(after) < 3 || after[0] != "" || after[2] != "2026-11-20T09:58:00Z" {
		t.Fatalf("updated_after per sync: %q", after)
	}
}

func TestComposioOnlyDeclaredArgs(t *testing.T) {
	srv := composiotest.New(t)
	srv.Schemas = map[string]any{"SPLITWISE_GET_EXPENSES": map[string]any{"group_id": map[string]any{"type": "integer", "required": false}}}
	c := newComposio(srv)
	ctx := context.Background()
	acc, _ := c.Link(ctx, "money-1-1")
	f := &fakeSplitwise{expenses: [][]map[string]any{{{"id": 1, "description": "x", "cost": "10.0", "currency_code": "INR",
		"date": "2026-11-19T15:00:00Z", "updated_at": "2026-11-20T10:00:00Z"}}}}
	srv.Allow(acc.ID, toolFor(f, me, "Kairav"))
	got, err := c.API("money-1-1", acc.ID).Expenses(ctx, time.Now())
	if err != nil || len(got) != 1 {
		t.Fatalf("expenses: %+v %v", got, err)
	}
	if calls := srv.Calls(); len(calls) != 1 || len(calls[0].Args) != 0 {
		t.Fatalf("flat schema without paging or updated_after: %+v", calls)
	}
	// A tool Composio doesn't know.
	c.Tools = splitwise.ComposioTools
	c.Tools.Expenses = "SPLITWISE_LIST_EVERYTHING"
	if _, err := c.API("money-1-1", acc.ID).Expenses(ctx, time.Time{}); err == nil || !strings.Contains(err.Error(), "no tool SPLITWISE_LIST_EVERYTHING") {
		t.Fatalf("unknown tool: %v", err)
	}
	// A failed tool (successful: false) on a working account is a plain error, not a re-link.
	c.Tools = splitwise.ComposioTools
	srv.Allow(acc.ID, func(string, map[string]any) (any, error) { return nil, errors.New("rate limited") })
	if _, err := c.API("money-1-1", acc.ID).Friends(ctx); err == nil || errors.Is(err, splitwise.ErrRelink) || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("tool error: %v", err)
	}
	// An expired account is a re-link.
	srv.SetStatus(acc.ID, "EXPIRED", "refresh token revoked")
	if _, err := c.API("money-1-1", acc.ID).Friends(ctx); !errors.Is(err, splitwise.ErrRelink) {
		t.Fatalf("expired: %v", err)
	}
	// A wrong project key is not.
	c.APIKey = "wrong"
	if _, err := c.API("money-1-1", acc.ID).Friends(ctx); err == nil || errors.Is(err, splitwise.ErrRelink) {
		t.Fatalf("bad key: %v", err)
	}
}

func TestComposioFromEnv(t *testing.T) {
	env := map[string]string{"COMPOSIO_API_KEY": "k"}
	get := func(k string) string { return env[k] }
	if splitwise.ComposioFromEnv(get) != nil {
		t.Fatal("configured without an auth config")
	}
	env["COMPOSIO_SPLITWISE_AUTH_CONFIG_ID"] = "ac_1"
	env["PUBLIC_URL"] = "https://money.example/"
	env["SPLITWISE_MCP_TOOL_FRIENDS"] = "SPLITWISE_LIST_FRIENDS"
	c := splitwise.ComposioFromEnv(get)
	if c == nil || c.APIKey != "k" || c.AuthConfigID != "ac_1" || c.CallbackURL != "https://money.example/splitwise/linked" ||
		c.Tools.Friends != "SPLITWISE_LIST_FRIENDS" || c.Tools.Expenses != "SPLITWISE_GET_EXPENSES" {
		t.Fatalf("from env: %+v", c)
	}
	if splitwise.ComposioUserID(3, 7) != "money-3-7" {
		t.Fatal(splitwise.ComposioUserID(3, 7))
	}
}

// Two members link their own Splitwise; each syncs only their own data; relink, expiry, unlink.
func TestComposioLinking(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, kairav, priyaM int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Priya', 'member') RETURNING id`, hh).Scan(&priyaM)
	}))
	srv := composiotest.New(t)
	c := newComposio(srv)
	l := &splitwise.Linker{Sys: d.Sys, Composio: c}
	newAPI := func(conn splitwise.Connection) (splitwise.API, error) {
		if conn.Provider != splitwise.ProviderComposio {
			return nil, fmt.Errorf("provider %s", conn.Provider)
		}
		return c.API(conn.ComposioUserID, conn.ComposioAccountID), nil
	}
	poll := func(member int64) map[string]any {
		t.Helper()
		out, err := splitwise.Poll(ctx, d.Sys, l, newAPI, member, time.Now())
		must(err)
		return out
	}

	if st, err := l.Check(ctx, kairav); err != nil || st.Status != "none" {
		t.Fatalf("before linking: %+v %v", st, err)
	}
	// Kairav starts a link: a consent URL, nothing synced while it waits.
	st, err := l.StartLink(ctx, hh, kairav)
	must(err)
	if st.URL == "" || !st.Linking || st.Status != splitwise.StatusPending {
		t.Fatalf("start: %+v", st)
	}
	conn, err := splitwise.GetConnection(ctx, d.Sys, kairav)
	must(err)
	if conn.ComposioUserID != fmt.Sprintf("money-%d-%d", hh, kairav) || conn.PendingAccountID == "" {
		t.Fatalf("pending connection: %+v", conn)
	}
	kAcc1 := conn.PendingAccountID
	if out := poll(kairav); out["skipped"] != splitwise.StatusPending {
		t.Fatalf("poll while pending: %v", out)
	}

	// Kairav's and Priya's Splitwise: different users, different expenses.
	kData := &fakeSplitwise{expenses: [][]map[string]any{{{"id": 11, "description": "Dinner", "cost": "900.0", "currency_code": "INR",
		"date": "2026-11-19T15:00:00Z", "updated_at": "2026-11-20T10:00:00Z",
		"users":      []any{u(me, "Kairav", "900.0", "300.0"), u(rohan, "Rohan", "0.0", "600.0")},
		"repayments": []any{rp(rohan, me, "600.0")}}}},
		friends: [][]map[string]any{{{"id": rohan, "first_name": "Rohan", "balance": []any{map[string]any{"currency_code": "INR", "amount": "600.0"}}}}}}
	pData := &fakeSplitwise{expenses: [][]map[string]any{{{"id": 21, "description": "Cab", "cost": "400.0", "currency_code": "INR",
		"date": "2026-11-19T20:00:00Z", "updated_at": "2026-11-20T11:00:00Z",
		"users":      []any{u(priya, "Priya", "400.0", "200.0"), u(rohan, "Rohan", "0.0", "200.0")},
		"repayments": []any{rp(rohan, priya, "200.0")}}}},
		friends: [][]map[string]any{{{"id": rohan, "first_name": "Rohan", "balance": []any{map[string]any{"currency_code": "INR", "amount": "200.0"}}}}}}

	// Kairav allows access; the tick finishes the link and syncs.
	srv.Allow(kAcc1, toolFor(kData, me, "Kairav"))
	out := poll(kairav)
	if res, ok := out["sync"].(splitwise.SyncResult); !ok || res.Posted != 1 {
		t.Fatalf("kairav's first poll: %v", out)
	}
	st, err = l.Check(ctx, kairav)
	must(err)
	if st.Status != splitwise.StatusActive || st.Linking || st.SplitwiseUserID != me || st.SplitwiseUser != "Kairav" || st.Provider != "composio" {
		t.Fatalf("linked: %+v", st)
	}

	// Priya links hers through the app's status check.
	st, err = l.StartLink(ctx, hh, priyaM)
	must(err)
	conn, _ = splitwise.GetConnection(ctx, d.Sys, priyaM)
	pAcc := conn.PendingAccountID
	srv.Allow(pAcc, toolFor(pData, priya, "Priya"))
	must(l.CheckAccount(ctx, pAcc)) // the callback page
	st, err = l.Check(ctx, priyaM)
	must(err)
	if st.Status != splitwise.StatusActive || st.SplitwiseUserID != priya {
		t.Fatalf("priya linked: %+v", st)
	}
	poll(priyaM)
	var bals map[string]int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		bals, err = ledger.Balances(ctx, tx, hh)
		return
	}))
	if bals["Assets:Splitwise:Kairav:Rohan-300"] != 60000 || bals["Assets:Splitwise:Priya:Rohan-300"] != 20000 {
		t.Fatalf("each member's own data: %v", bals)
	}
	for _, call := range srv.Calls() {
		want := map[string]string{kAcc1: fmt.Sprintf("money-%d-%d", hh, kairav), pAcc: fmt.Sprintf("money-%d-%d", hh, priyaM)}[call.AccountID]
		if call.UserID != want {
			t.Fatalf("call with another member's user: %+v", call)
		}
	}
	var links map[int64]int
	links = map[int64]int{}
	rows, _ := d.Sys.Query(ctx, `SELECT member_id, count(*) FROM splitwise_link GROUP BY member_id`)
	var m int64
	var n int
	pgx.ForEachRow(rows, []any{&m, &n}, func() error { links[m] = n; return nil })
	if links[kairav] != 1 || links[priyaM] != 1 {
		t.Fatalf("links per member: %v", links)
	}

	// Kairav re-links: the old account keeps syncing until the new one is allowed, then is deleted.
	_, err = l.StartLink(ctx, hh, kairav)
	must(err)
	conn, _ = splitwise.GetConnection(ctx, d.Sys, kairav)
	kAcc2 := conn.PendingAccountID
	if conn.ComposioAccountID != kAcc1 || kAcc2 == kAcc1 || conn.Status != splitwise.StatusActive {
		t.Fatalf("relink in progress: %+v", conn)
	}
	if out := poll(kairav); out["sync"] == nil {
		t.Fatalf("old account stopped syncing: %v", out)
	}
	srv.Allow(kAcc2, toolFor(kData, me, "Kairav"))
	st, err = l.Check(ctx, kairav)
	must(err)
	conn, _ = splitwise.GetConnection(ctx, d.Sys, kairav)
	if st.Status != splitwise.StatusActive || conn.ComposioAccountID != kAcc2 || conn.PendingAccountID != "" || !srv.Account(kAcc1).Deleted {
		t.Fatalf("relinked: %+v %+v deleted=%v", st, conn, srv.Account(kAcc1).Deleted)
	}

	// The grant expires at Composio: the poll marks the connection expired and opens one item.
	srv.SetStatus(kAcc2, "EXPIRED", "refresh token revoked")
	if out := poll(kairav); out["expired"] == nil {
		t.Fatalf("expired poll: %v", out)
	}
	if out := poll(kairav); out["skipped"] != splitwise.StatusExpired {
		t.Fatalf("poll after expiry: %v", out)
	}
	_, err = l.Check(ctx, kairav)
	must(err)
	relinkItems := func(status string) int {
		var n int
		must(d.Sys.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE member_id = $1 AND kind = 'splitwise_relink' AND status = $2`,
			kairav, status).Scan(&n))
		return n
	}
	if relinkItems("open") != 1 {
		t.Fatalf("relink items: %d", relinkItems("open"))
	}
	st, _ = l.State(ctx, kairav)
	if st.Status != splitwise.StatusExpired || !strings.Contains(st.Reason, "EXPIRED") {
		t.Fatalf("expired state: %+v", st)
	}
	// Priya is unaffected.
	if out := poll(priyaM); out["sync"] == nil {
		t.Fatalf("priya after kairav expired: %v", out)
	}

	// Linking again: the dead account is deleted at once, the item resolved once the new one works.
	_, err = l.StartLink(ctx, hh, kairav)
	must(err)
	if !srv.Account(kAcc2).Deleted {
		t.Fatal("expired account kept")
	}
	conn, _ = splitwise.GetConnection(ctx, d.Sys, kairav)
	kAcc3 := conn.PendingAccountID
	srv.Allow(kAcc3, toolFor(kData, me, "Kairav"))
	st, err = l.Check(ctx, kairav)
	must(err)
	if st.Status != splitwise.StatusActive || relinkItems("open") != 0 || relinkItems("resolved") != 1 {
		t.Fatalf("after relink: %+v open=%d", st, relinkItems("open"))
	}

	// Signing in as someone else is refused: it would mix two people's expenses.
	_, err = l.StartLink(ctx, hh, kairav)
	must(err)
	conn, _ = splitwise.GetConnection(ctx, d.Sys, kairav)
	wrong := conn.PendingAccountID
	srv.Allow(wrong, toolFor(pData, priya, "Priya"))
	st, err = l.Check(ctx, kairav)
	must(err)
	conn, _ = splitwise.GetConnection(ctx, d.Sys, kairav)
	if st.Linking || conn.ComposioAccountID != kAcc3 || !strings.Contains(st.Reason, "linking failed") || !srv.Account(wrong).Deleted {
		t.Fatalf("other user: %+v %+v", st, conn)
	}
	// A link Composio fails is dropped with the reason.
	_, err = l.StartLink(ctx, hh, kairav)
	must(err)
	conn, _ = splitwise.GetConnection(ctx, d.Sys, kairav)
	srv.SetStatus(conn.PendingAccountID, "FAILED", "user denied access")
	st, err = l.Check(ctx, kairav)
	must(err)
	if st.Linking || st.Status != splitwise.StatusActive || !strings.Contains(st.Reason, "user denied access") {
		t.Fatalf("failed link: %+v", st)
	}

	// Unlink: deleted at Composio, sync stops, synced data stays.
	st, err = l.Unlink(ctx, kairav)
	must(err)
	if st.Status != splitwise.StatusRevoked || !srv.Account(kAcc3).Deleted {
		t.Fatalf("unlinked: %+v", st)
	}
	if out := poll(kairav); out["skipped"] != splitwise.StatusRevoked {
		t.Fatalf("poll after unlink: %v", out)
	}
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		bals, err = ledger.Balances(ctx, tx, hh)
		return
	}))
	if bals["Assets:Splitwise:Kairav:Rohan-300"] != 60000 {
		t.Fatalf("synced data after unlink: %v", bals)
	}
	if _, err := l.Unlink(ctx, 99999); !errors.Is(err, splitwise.ErrNotLinked) {
		t.Fatalf("unlink unknown: %v", err)
	}
	// Without Composio configured, starting a link says so.
	if _, err := (&splitwise.Linker{Sys: d.Sys}).StartLink(ctx, hh, kairav); !errors.Is(err, splitwise.ErrNotConfigured) {
		t.Fatalf("not configured: %v", err)
	}
}

// An env (direct API key) connection keeps working next to Composio ones.
func TestEnvConnectionStillActive(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, kairav int64
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, kairav, err = household.Create(ctx, tx, "Sheth", "Kairav"); err != nil {
			return err
		}
		return splitwise.Link(ctx, tx, hh, kairav, me, "SPLITWISE_TOKEN_KAIRAV")
	}); err != nil {
		t.Fatal(err)
	}
	conn, err := splitwise.GetConnection(ctx, d.Sys, kairav)
	if err != nil || conn.Provider != splitwise.ProviderEnv || conn.Status != splitwise.StatusActive || conn.TokenEnv != "SPLITWISE_TOKEN_KAIRAV" {
		t.Fatalf("env connection: %+v %v", conn, err)
	}
	// Unlinking an env connection needs no Composio.
	st, err := (&splitwise.Linker{Sys: d.Sys}).Unlink(ctx, kairav)
	if err != nil || st.Status != splitwise.StatusRevoked {
		t.Fatalf("unlink env: %+v %v", st, err)
	}
}

// TestComposioCreateExpense sends the confirmed split as users (a list), or flattened when the
// tool's schema names users__0__user_id, and reads the new expense's id; Splitwise's errors fail it.
func TestComposioCreateExpense(t *testing.T) {
	x := splitwise.NewExpense{Description: "Toit", CostPaise: 120050, Date: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC), PayerID: me,
		Shares: []splitwise.Share{{UserID: rohan, OwedPaise: 60025}, {UserID: me, OwedPaise: 60025}}}
	for _, flat := range []bool{false, true} {
		srv := composiotest.New(t)
		props := map[string]any{"cost": map[string]any{}, "description": map[string]any{}, "date": map[string]any{},
			"currency_code": map[string]any{}, "group_id": map[string]any{}}
		if flat {
			props["users__0__user_id"] = map[string]any{}
		} else {
			props["users"] = map[string]any{}
			props["split_equally"] = map[string]any{}
		}
		srv.Schemas = map[string]any{"SPLITWISE_CREATE_EXPENSE": map[string]any{"type": "object", "properties": props}}
		c := newComposio(srv)
		ctx := context.Background()
		acc, _ := c.Link(ctx, "money-1-1")
		fail := false
		srv.Allow(acc.ID, func(tool string, args map[string]any) (any, error) {
			if fail {
				return map[string]any{"expenses": []any{}, "errors": map[string]any{"base": []any{"Cost is invalid"}}}, nil
			}
			return map[string]any{"expenses": []any{map[string]any{"id": 777}}, "errors": map[string]any{}}, nil
		})
		id, err := c.API("money-1-1", acc.ID).CreateExpense(ctx, x)
		if err != nil || id != 777 {
			t.Fatalf("flat=%v: %d %v", flat, id, err)
		}
		args := srv.Calls()[0].Args
		if args["cost"] != "1200.50" || args["description"] != "Toit" || args["currency_code"] != "INR" || args["group_id"].(float64) != 0 {
			t.Fatalf("flat=%v args %+v", flat, args)
		}
		if _, ok := args["split_equally"]; ok {
			t.Fatalf("split_equally sent with users: %+v", args)
		}
		if flat {
			if args["users__0__user_id"].(float64) != rohan || args["users__0__owed_share"] != "600.25" ||
				args["users__1__paid_share"] != "1200.50" || args["users"] != nil {
				t.Fatalf("flattened: %+v", args)
			}
		} else {
			us := args["users"].([]any)
			first := us[0].(map[string]any)
			if len(us) != 2 || first["user_id"].(float64) != rohan || first["paid_share"] != "0.00" || first["owed_share"] != "600.25" {
				t.Fatalf("users: %+v", us)
			}
		}
		fail = true
		if _, err := c.API("money-1-1", acc.ID).CreateExpense(ctx, x); err == nil || !strings.Contains(err.Error(), "Cost is invalid") {
			t.Fatalf("refused: %v", err)
		}
	}
}
