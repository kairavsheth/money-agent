package gmail_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/backfill"
	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail"
	"github.com/kairavsheth/money-agent/backend/ingest/gmail/gmailtest"
)

// Old mail of an external backfill that the rules can't decide waits for the backfill processor;
// its "keep" brings it back and the next sync stores it. New mail still goes to the model.
func TestBackfillProcessorTriage(t *testing.T) {
	g := gmailtest.New(t, "kairav@gmail.example")
	old := time.Now().AddDate(0, 0, -30)
	g.AddOld("o1", mail("Streaming <billing@stream.example>", "kairav@gmail.example", "Thanks for staying with us", "o1", "Renews for Rs 199."), old)
	g.AddOld("o2", mail("Club <hello@club.example>", "kairav@gmail.example", "See you on Saturday", "o2", "x"), old)
	w := setup(t, g)
	ctx := context.Background()
	mb := w.signIn(w.me, gmail.LinkRequest{Label: "Personal"})
	if _, err := backfill.Start(ctx, w.d.Sys, w.hh, w.me, old.AddDate(0, 0, -5).Format("2006-01-02"), time.Now(), "external"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	g.Add("n1", mail("Gym <billing@gym.example>", "kairav@gmail.example", "Thanks for being a member", "n1", "x"))

	res, err := w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.External != 2 || res.Queued != 0 {
		t.Fatalf("sync: %+v", res)
	}
	if len(w.llm.seen) != 1 || len(w.llm.seen[0]) != 1 || !strings.Contains(w.llm.seen[0][0].From, "gym.example") {
		t.Fatalf("model saw %+v", w.llm.seen)
	}
	items, err := external.Pending(ctx, w.d.Sys, w.hh, external.KindTriage, 10)
	w.must(err)
	if len(items) != 2 {
		t.Fatalf("items %+v", items)
	}
	for _, it := range items {
		keep := strings.Contains(string(it.Input), "stream.example")
		raw := `{"keep": false}`
		if keep {
			raw = `{"keep": true, "kind": "other"}`
		}
		a, err := gmail.CheckTriageAnswer([]byte(raw))
		w.must(err)
		w.must(gmail.ApplyTriage(ctx, w.d.Sys, it, a, time.Now()))
	}
	if _, err := gmail.CheckTriageAnswer([]byte(`{"keep": true, "kind": "bill"}`)); err == nil {
		t.Fatal("a bad kind passed")
	}
	w.llm.seen = nil
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Kept != 1 || res.Why["backfill processor"] != 1 || len(w.llm.seen) != 0 {
		t.Fatalf("second sync: %+v %v", res, w.llm.seen)
	}
	if n := w.count(`SELECT count(*) FROM email_message WHERE gmail_id = 'o1'`); n != 1 {
		t.Fatal("kept mail not stored")
	}
	if n := w.count(`SELECT count(*) FROM email_message WHERE gmail_id = 'o2'`); n != 0 {
		t.Fatal("skipped mail stored")
	}
	if n := w.count(`SELECT count(*) FROM external_item WHERE state = 'applied'`); n != 2 {
		t.Fatalf("applied %d", n)
	}
	// Nothing comes back again.
	res, err = w.sync.Sync(ctx, mb.ID, far())
	w.must(err)
	if res.Checked != 0 {
		t.Fatalf("third sync: %+v", res)
	}
}
