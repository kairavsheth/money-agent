package agent_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/oblig"
)

func (e *env) obligRun() {
	e.t.Helper()
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := oblig.Run(e.ctx, tx, e.hh, e.now)
		return err
	}))
}

func TestIntegrationSubscriptionCards(t *testing.T) {
	e := setup(t)
	e.a.Models = nil // taps need no model
	for _, d := range []string{"2026-09-05", "2026-10-05", "2026-11-05"} {
		e.spend(e.kAcc, e.dining, 649_00, d, "NETFLIX.COM")
	}
	e.obligRun()
	var sub int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM obligation WHERE kind = 'subscription'`).Scan(&sub))

	res, err := agent.ReviewSubscriptions(e.ctx, e.d.Sys, e.hh, e.now)
	if err != nil || res.Cards != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if res, _ := agent.ReviewSubscriptions(e.ctx, e.d.Sys, e.hh, e.now); res.Cards != 0 {
		t.Fatalf("again: %+v", res)
	}
	id, title, opts := e.card("unused:" + itoa(sub) + ":2026-12")
	if title != "Still using NETFLIX.COM?" || len(opts) != 2 || opts[1] != oblig.SubCancel {
		t.Fatalf("%q %v", title, opts)
	}
	var body string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT payload->>'body' FROM inbox_item WHERE id = $1`, id).Scan(&body))
	if !strings.Contains(body, "₹649 a month: ₹1,947 over the last year (3 charges)") {
		t.Fatal(body)
	}

	// Cancel: recorded, logged and undoable; the list shows it.
	ans, err := e.a.Reply(e.ctx, e.hh, e.kairav, id, agent.ReplyRequest{Option: oblig.SubCancel})
	if err != nil || !strings.Contains(ans.Done, "Cancel NETFLIX.COM") {
		t.Fatalf("%+v %v", ans, err)
	}
	if n := e.count(`SELECT count(*) FROM subscription_info WHERE obligation_id = $1 AND verdict = 'cancel'`, sub); n != 1 {
		t.Fatal("verdict not saved")
	}
	var list agent.SubList
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.kairav, func(tx pgx.Tx) (err error) {
		list, err = agent.ListSubscriptions(e.ctx, tx, e.now)
		return
	}))
	if len(list.Subscriptions) != 1 || list.Subscriptions[0].Verdict != "cancel" || list.Subscriptions[0].YearPaise != 1947_00 {
		t.Fatalf("%+v", list)
	}
	// Priya can't see Kairav's subscription.
	e.must(db.AsMember(e.ctx, e.d.App, e.hh, e.priya, func(tx pgx.Tx) (err error) {
		list, err = agent.ListSubscriptions(e.ctx, tx, e.now)
		return
	}))
	if len(list.Subscriptions) != 0 {
		t.Fatalf("priya sees %+v", list)
	}
	var action int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT id FROM agent_log WHERE tool = 'update_subscription' ORDER BY id DESC LIMIT 1`).Scan(&action))
	if _, err := e.a.Undo(e.ctx, e.hh, e.kairav, action); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM subscription_info WHERE obligation_id = $1 AND verdict IS NULL`, sub); n != 1 {
		t.Fatal("undo didn't restore")
	}
}
