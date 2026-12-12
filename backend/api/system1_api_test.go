package api_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/system1"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// s1Fake answers every payment question with the first answer at 0.9 and "alike", and orders cards
// by position (the last card first).
type s1Fake struct {
	mu    sync.Mutex
	tasks []string
	fail  bool
}

func (f *s1Fake) Run(_ context.Context, c router.Call) (*router.Result, error) {
	f.mu.Lock()
	f.tasks = append(f.tasks, c.Task)
	f.mu.Unlock()
	if f.fail {
		return nil, router.ErrNoAnswer
	}
	if c.Task == "embed_text" {
		return &router.Result{Model: "emb", Embedding: []float32{1, 0}}, nil
	}
	d := map[string]map[string]float64{}
	for i, q := range c.Questions {
		switch q.Type {
		case router.QuestionNoul:
			d[q.Name] = map[string]float64{"yes": 0.9}
		case router.QuestionChoice:
			d[q.Name] = map[string]float64{q.Options[0].ID: 0.9, q.Options[1].ID: 0.1}
		case router.QuestionScore:
			lvl := min(i, len(q.Options)-1)
			d[q.Name] = map[string]float64{q.Options[lvl].ID: 1}
		}
	}
	return &router.Result{Model: "clef", Decision: d}, nil
}

func TestSystem1LookAlikesOneTap(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, dadID int64
	var adminCode, memberCode string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		var err error
		if hh, dadID, err = household.Create(ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		if adminCode, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dadID}); err != nil {
			return err
		}
		memberCode, err = household.CreateInvite(ctx, tx, hh, &dadID, household.InviteRequest{DisplayName: "Kairav"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fake := &s1Fake{}
	s := &api.Server{Sys: d.Sys, App: d.App, Scheduler: okScheduler{}, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		System1: &system1.Engine{Sys: d.Sys, Models: fake}}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	register(t, srv, adminCode)
	kairav := register(t, srv, memberCode)

	n := int64(0)
	pay := func(id, cp string) int64 {
		n++
		at := time.Now().Add(-time.Duration(n) * time.Hour).UTC().Truncate(time.Second)
		ev := map[string]any{"client_id": id, "source": "sms", "sender": "AD-ICICIB-S", "received_at": at,
			"text_redacted": "Rs 6000 debited " + id,
			"parsed": map[string]any{"amount_paise": 600000 + n*100, "direction": "debit", "account_last4": "1111", "account_kind": "bank",
				"counterparty": cp, "reference": "R" + id}}
		st, out := kairav.json("POST", "/events", map[string]any{"events": []any{ev}})
		if st != 200 {
			t.Fatalf("events: %d %v", st, out)
		}
		return int64(out["results"].([]any)[0].(map[string]any)["proposal_id"].(float64))
	}
	for i := 0; i < 2; i++ {
		pid := pay(fmt.Sprintf("h%d", i), "SWIGGY")
		if st, out := kairav.json("POST", "/answers", map[string]any{"proposal_id": pid, "action": "change",
			"category": "Expenses:Food:Dining", "spent_for": "family"}); st != 200 {
			t.Fatalf("file: %d %v", st, out)
		}
	}
	a := pay("n1", "SWIGGY")
	b := pay("n2", "SWIGGY")
	// The sync decided them (a again once b arrived as its look-alike).
	var decided int
	if err := d.Sys.QueryRow(ctx, `SELECT count(DISTINCT subject) FROM s1_decision WHERE model = 'clef'`).Scan(&decided); err != nil || decided < 2 {
		t.Fatalf("decided %d %v (%v)", decided, err, fake.tasks)
	}

	_, out := kairav.json("GET", "/home", nil)
	ids := []int64{min(a, b), max(a, b)}
	gid := fmt.Sprintf("g:%d-%d", ids[0], ids[1])
	card := cardByID(out, gid)
	if card == nil {
		t.Fatalf("no look-alike card %s: %v", gid, out["cards"])
	}
	if card["kind"] != "payment_group" || !strings.HasPrefix(card["title"].(string), "2 payments at") {
		t.Fatalf("card %v", card)
	}
	if cardByID(out, fmt.Sprintf("p:%d", a)) != nil {
		t.Fatal("grouped payment also shown alone")
	}
	acts := card["actions"].([]any)
	yes := acts[0].(map[string]any)
	if !strings.HasPrefix(yes["label"].(string), "Yes, all Dining") {
		t.Fatalf("action %v", yes)
	}
	st, res := kairav.json("POST", "/proposals/group/file", yes["body"])
	if st != 200 || res["filed"] != true {
		t.Fatalf("file group: %d %v", st, res)
	}
	var left int
	if err := d.Sys.QueryRow(ctx, `SELECT count(*) FROM txn_proposal WHERE id = ANY($1) AND status = 'pending'`, ids).Scan(&left); err != nil || left != 0 {
		t.Fatalf("still pending: %d %v", left, err)
	}
	var cat string
	if err := d.Sys.QueryRow(ctx, `SELECT a.name FROM txn_proposal t JOIN account a ON a.id = t.category_account_id WHERE t.id = $1`, b).Scan(&cat); err != nil || cat != "Expenses:Food:Dining" {
		t.Fatalf("filed as %q %v", cat, err)
	}

	// "One at a time" splits a group back into single cards.
	c := pay("n3", "SWIGGY")
	e := pay("n4", "SWIGGY")
	_, out = kairav.json("GET", "/home", nil)
	gid = fmt.Sprintf("g:%d-%d", min(c, e), max(c, e))
	card = cardByID(out, gid)
	if card == nil {
		t.Fatalf("no second group: %v", out["cards"])
	}
	split := card["actions"].([]any)[1].(map[string]any)
	if st, res := kairav.json("POST", "/proposals/group/split", split["body"]); st != 200 {
		t.Fatalf("split: %d %v", st, res)
	}
	_, out = kairav.json("GET", "/home", nil)
	if cardByID(out, gid) != nil || cardByID(out, fmt.Sprintf("p:%d", c)) == nil {
		t.Fatalf("after split: %v", out["cards"])
	}
	// The single card shows System 1's chip, and the reply box is still there.
	single := cardByID(out, fmt.Sprintf("p:%d", c))
	ask, _ := cardTxn(single)["ask"].(map[string]any)
	if ask["by"] != "system1" || single["reply"] == nil {
		t.Fatalf("single card %v", single)
	}

	// Every model failing: Home still works on the rules.
	fake.fail = true
	pay("n5", "SOMEWHERE NEW")
	if st, _ := kairav.json("GET", "/home", nil); st != 200 {
		t.Fatalf("home with no model: %d", st)
	}
	if n, err := s.RunSystem1(ctx, hh, time.Now().Add(10*time.Second)); err != nil {
		t.Fatalf("tick: %v %v", n, err)
	}
}
