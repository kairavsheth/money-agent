package contexts_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/booking"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t             *testing.T
	d             *testdb.DB
	ctx           context.Context
	hh            int64
	dad           int64
	kairav, priya int64
	kDev, pDev    int64
	bankAcct      int64 // Kairav's bank ledger account
	priyaAcct     int64
	uncat         int64
	places        map[string]int64
	seq           int
	now           time.Time
}

func key(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i) + seed
	}
	return b
}

func str(s string) *string { return &s }

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background(), places: map[string]int64{},
		now: time.Date(2026, 12, 20, 10, 0, 0, 0, contexts.IST)}
	e.sys(func(tx pgx.Tx) error {
		var err error
		if e.hh, e.dad, err = household.Create(e.ctx, tx, "Test", "Dad"); err != nil {
			return err
		}
		for i, name := range []string{"Kairav", "Priya"} {
			code, err := household.CreateInvite(e.ctx, tx, e.hh, &e.dad, household.InviteRequest{DisplayName: name})
			if err != nil {
				return err
			}
			dev, err := household.RegisterDevice(e.ctx, tx, code, key(byte(i*50+1)), "phone", nil)
			if err != nil {
				return err
			}
			if i == 0 {
				e.kairav, e.kDev = dev.MemberID, dev.DeviceID
			} else {
				e.priya, e.pDev = dev.MemberID, dev.DeviceID
			}
		}
		for _, c := range []string{"Pune", "Goa", "Jaipur", "Mumbai"} {
			var id int64
			if err := tx.QueryRow(e.ctx, `INSERT INTO place (household_id, label, city, center_lat, center_lon, radius_m)
				VALUES ($1, $2, $2, 18.5, 73.8, 500) RETURNING id`, e.hh, c).Scan(&id); err != nil {
				return err
			}
			e.places[c] = id
		}
		e.uncat, err = ledger.SystemAccount(e.ctx, tx, e.hh, ledger.KeyUncategorizedExpense)
		return err
	})
	for _, m := range []struct {
		member int64
		last4  string
		into   *int64
	}{{e.kairav, "2210", &e.bankAcct}, {e.priya, "3301", &e.priyaAcct}} {
		var a household.Account
		e.must(db.AsMember(e.ctx, d.App, e.hh, m.member, func(tx pgx.Tx) (err error) {
			a, err = household.CreateAccount(e.ctx, tx, e.hh, m.member,
				household.Account{Kind: "bank", Institution: "Synthetic Bank", Last4: str(m.last4)})
			return
		}))
		e.sys(func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `SELECT account_id FROM account_registry WHERE id = $1`, a.ID).Scan(m.into)
		})
	}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sys(f func(tx pgx.Tx) error) {
	e.t.Helper()
	e.must(db.InTx(e.ctx, e.d.Sys, f))
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	e.must(e.d.Sys.QueryRow(e.ctx, q, args...).Scan(&n))
	return n
}

func date(s string) time.Time {
	t, _ := time.Parse("2006-01-02", s)
	return t
}

// captured is a debit the phone saw (with the place it was at), answered so it is posted.
func (e *env) captured(member int64, day string, paise int64, payee, city string, ctxID *int64) int64 {
	e.t.Helper()
	return e.capturedAs(member, day, paise, payee, city, ctxID, "Expenses:Travel:Misc")
}

// capturedAs is captured, answered with a category.
func (e *env) capturedAs(member int64, day string, paise int64, payee, city string, ctxID *int64, category string) int64 {
	e.t.Helper()
	e.seq++
	at := time.Date(date(day).Year(), date(day).Month(), date(day).Day(), 13, 0, 0, 0, capture.IST)
	last4, dev := "2210", e.kDev
	if member == e.priya {
		last4, dev = "3301", e.pDev
	}
	p := capture.Parsed{AmountPaise: paise, Direction: "debit", AccountLast4: last4, AccountKind: "bank",
		Reference: fmt.Sprintf("4029%08d", e.seq), Counterparty: payee, OccurredAt: &at}
	ev := capture.Event{ClientID: fmt.Sprintf("c%d", e.seq), Source: "sms", Sender: "VM-SYNBNK",
		TextRedacted: "debited", Parsed: &p, ReceivedAt: at, ContextID: ctxID}
	if city != "" {
		pl := e.places[city]
		ev.PlaceID = &pl
	}
	c := capture.Caller{HouseholdID: e.hh, MemberID: member, DeviceID: dev}
	var entry int64
	e.sys(func(tx pgx.Tx) error {
		res, err := capture.Ingest(e.ctx, tx, c, []capture.Event{ev})
		if err != nil {
			return err
		}
		if res[0].ProposalID == nil {
			return fmt.Errorf("no proposal: %+v", res[0])
		}
		ans, err := capture.Apply(e.ctx, tx, c, capture.Answer{ProposalID: *res[0].ProposalID, Action: "change",
			Category: category}, at.Add(time.Hour))
		if err != nil {
			return err
		}
		entry = *ans.EntryID
		return nil
	})
	return entry
}

// statement is a debit known only from a statement line (no place).
func (e *env) statement(acct int64, day string, paise int64, narration string) int64 {
	e.t.Helper()
	var id int64
	e.sys(func(tx pgx.Tx) (err error) {
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: date(day), Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acct, Paise: -paise}, {AccountID: e.uncat, Paise: paise}}})
		return
	})
	return id
}

func (e *env) tagOf(entry int64) (ctxID int64, setBy string) {
	e.t.Helper()
	err := e.d.Sys.QueryRow(e.ctx, `SELECT context_id, set_by FROM txn_context WHERE entry_id = $1`, entry).Scan(&ctxID, &setBy)
	if err == pgx.ErrNoRows {
		return 0, ""
	}
	e.must(err)
	return
}

func (e *env) create(n contexts.New) int64 {
	e.t.Helper()
	var id int64
	e.sys(func(tx pgx.Tx) (err error) {
		id, _, err = contexts.Create(e.ctx, tx, e.hh, n)
		return
	})
	return id
}

func dp(s string) *time.Time { t := date(s); return &t }

// A synthetic Goa trip: every way a trip spend can show up, and home spends that must stay untagged.
func TestTripTagging(t *testing.T) {
	e := setup(t)
	group := int64(7701)
	trip := e.create(contexts.New{Name: "Goa trip", StartsOn: dp("2026-12-12"), EndsOn: dp("2026-12-17"),
		MemberIDs: []int64{e.kairav}, Places: []string{"Goa"}, SplitwiseGroupID: &group, Status: "active", ProposedFrom: "manual"})

	var tripSpends, homeSpends []int64
	// Home, before and after the trip.
	for i, d := range []string{"2026-12-05", "2026-12-08", "2026-12-10", "2026-12-18", "2026-12-19"} {
		homeSpends = append(homeSpends, e.captured(e.kairav, d, int64(20000+i*100), "Corner Store", "Pune", nil))
	}
	homeSpends = append(homeSpends, e.statement(e.bankAcct, "2026-12-09", 150000, "NEFT RENT DEC"))
	// On the first morning, still at home.
	homeSpends = append(homeSpends, e.captured(e.kairav, "2026-12-12", 30000, "Airport Cab Co", "Pune", nil))
	// Priya stayed home: her spends are never part of Kairav's trip.
	homeSpends = append(homeSpends, e.captured(e.priya, "2026-12-14", 52000, "Corner Store", "Pune", nil))
	homeSpends = append(homeSpends, e.statement(e.priyaAcct, "2026-12-15", 99900, "POS BEACH CAFE GOA IN"))

	// In Goa: the phone knew where it was.
	for i, d := range []string{"2026-12-12", "2026-12-13", "2026-12-14", "2026-12-15", "2026-12-16", "2026-12-17"} {
		tripSpends = append(tripSpends, e.captured(e.kairav, d, int64(45000+i*1000), "Shack Number Nine", "Goa", nil))
	}
	// Card swipes known from the statement, whose narration names the city.
	tripSpends = append(tripSpends, e.statement(e.bankAcct, "2026-12-13", 230000, "POS SEA SHACK GOA IN"))
	tripSpends = append(tripSpends, e.statement(e.bankAcct, "2026-12-15", 87000, "POS SCOOTER RENTAL GOA"))
	// The villa, paid by Kairav and split on Splitwise in the trip's group.
	villa := e.statement(e.bankAcct, "2026-12-14", 1200000, "UPI VILLA HOST")
	tripSpends = append(tripSpends, villa)
	e.sys(func(tx pgx.Tx) error {
		var link int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO splitwise_link (household_id, member_id, splitwise_expense_id, group_id, total_paise,
			my_share_paise, remote_updated_at, paid_share_paise, description, expense_date)
			VALUES ($1, $2, 901, $3, 1200000, 300000, now(), 1200000, 'Villa', '2026-12-14') RETURNING id`, e.hh, e.kairav, group).Scan(&link); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO splitwise_match (link_id, household_id, bank_entry_id, score, method)
			VALUES ($1, $2, $3, 0.95, 'auto')`, link, e.hh, villa)
		return err
	})
	// No location signal at all: only the date fits. Asked, not tagged.
	unsure := e.statement(e.bankAcct, "2026-12-16", 64000, "UPI FOODAPP ORDER")
	tripSpends = append(tripSpends, unsure)
	subscription := e.statement(e.bankAcct, "2026-12-15", 19900, "ACH STREAMING SUB")
	homeSpends = append(homeSpends, subscription)

	var res contexts.Tagged
	e.sys(func(tx pgx.Tx) (err error) {
		res, err = contexts.TagActive(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	tagged := 0
	for _, id := range tripSpends {
		if c, by := e.tagOf(id); c == trip && by == "agent" {
			tagged++
		}
	}
	if tagged*100 < 90*len(tripSpends) {
		t.Errorf("tagged %d of %d trip spends, want at least 90%%", tagged, len(tripSpends))
	}
	for _, id := range homeSpends {
		if c, _ := e.tagOf(id); c != 0 {
			t.Errorf("home spend %d tagged to %d", id, c)
		}
	}
	if c, _ := e.tagOf(unsure); c != 0 {
		t.Errorf("a spend with no location signal was tagged")
	}
	t.Logf("tagged %d of %d trip spends; %+v", tagged, len(tripSpends), res)

	// One batched question for Kairav, listing the two date-only debits.
	var payload []byte
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT payload::text FROM inbox_item WHERE kind = 'context_question' AND member_id = $1 AND status = 'open'`,
		e.kairav).Scan(&payload))
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_question'`); n != 1 {
		t.Fatalf("%d question items, want 1", n)
	}
	if e.count(`SELECT jsonb_array_length(payload->'entries') FROM inbox_item WHERE kind = 'context_question'`) != 2 {
		t.Errorf("question payload: %s", payload)
	}

	// The member answers: the food order was the trip, the subscription wasn't.
	e.sys(func(tx pgx.Tx) error {
		if err := contexts.TagEntries(e.ctx, tx, e.hh, e.kairav, trip, []int64{unsure}, e.now); err != nil {
			return err
		}
		return contexts.UntagEntries(e.ctx, tx, e.hh, e.kairav, trip, []int64{subscription}, e.now)
	})
	if c, by := e.tagOf(unsure); c != trip || by != "user" {
		t.Errorf("user tag: %d %s", c, by)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_question' AND status = 'open'`) != 0 {
		t.Error("answered question still open")
	}
	// The member removes an agent tag: the agent never puts it back, and never asks again.
	shack := tripSpends[6]
	e.sys(func(tx pgx.Tx) error {
		return contexts.UntagEntries(e.ctx, tx, e.hh, e.kairav, trip, []int64{shack}, e.now)
	})
	e.sys(func(tx pgx.Tx) (err error) {
		_, err = contexts.TagActive(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	if c, _ := e.tagOf(shack); c != 0 {
		t.Error("agent re-tagged an entry the member removed")
	}
	if c, by := e.tagOf(unsure); c != trip || by != "user" {
		t.Errorf("user tag changed by the agent: %d %s", c, by)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_question' AND status = 'open'`) != 0 {
		t.Error("asked again")
	}

	// Priya can't change Kairav's trip, nor tag his entries to it.
	e.sys(func(tx pgx.Tx) error {
		if err := contexts.TagEntries(e.ctx, tx, e.hh, e.priya, trip, []int64{unsure}, e.now); err != contexts.ErrForbidden {
			return fmt.Errorf("priya tagging: %v", err)
		}
		return nil
	})
	// Spending is what the member may see: Kairav sees his trip; Priya sees none of his private account.
	e.sys(func(tx pgx.Tx) error {
		k, err := contexts.Get(e.ctx, tx, e.hh, e.kairav, trip, contexts.Today(e.now))
		if err != nil {
			return err
		}
		p, err := contexts.Get(e.ctx, tx, e.hh, e.priya, trip, contexts.Today(e.now))
		if err != nil {
			return err
		}
		if k.SpentPaise == 0 || p.SpentPaise != 0 || len(p.Entries) != 0 {
			return fmt.Errorf("spent: kairav %d, priya %d (%d entries)", k.SpentPaise, p.SpentPaise, len(p.Entries))
		}
		return nil
	})
}

func TestProposeFromBookings(t *testing.T) {
	e := setup(t)
	raw := func(ref string) int64 {
		var id int64
		e.sys(func(tx pgx.Tx) error {
			return tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, body_redacted, content_sha256)
				VALUES ($1, $2, 'email', $3, now(), 'x', 'x') RETURNING id`, e.hh, e.kairav, ref).Scan(&id)
		})
		return id
	}
	save := func(x booking.Extracted) int64 {
		var s booking.Saved
		e.sys(func(tx pgx.Tx) (err error) {
			s, err = booking.Save(e.ctx, tx, e.hh, e.kairav, raw(x.PNR), e.now, &x, "template")
			return
		})
		return s.BookingID
	}
	amt := int64(984000)
	flight := save(booking.Extracted{Kind: booking.Flight, Provider: "Skyline Air", PNR: "K7QX2M", StartsOn: dp("2026-12-22"),
		EndsOn: dp("2026-12-27"), Origin: "Pune", Destination: "Goa", AmountPaise: &amt})
	hotel := save(booking.Extracted{Kind: booking.Hotel, Provider: "StayLoop", PNR: "SL4410982", StartsOn: dp("2026-12-22"),
		EndsOn: dp("2026-12-27"), Destination: "Panaji"})
	// A separate journey later on: its own trip.
	bus := save(booking.Extracted{Kind: booking.Bus, Provider: "Busboard", PNR: "BB-310077", StartsOn: dp("2027-01-15"),
		Origin: "Pune", Destination: "Hyderabad"})

	var p contexts.Proposed
	e.sys(func(tx pgx.Tx) (err error) {
		p, err = contexts.Propose(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	if p.FromBookings != 2 {
		t.Fatalf("proposed %+v, want 2 trips from bookings", p)
	}
	var goa, ctxHotel, ctxBus int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT context_id FROM booking WHERE id = $1`, flight).Scan(&goa))
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT context_id FROM booking WHERE id = $1`, hotel).Scan(&ctxHotel))
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT context_id FROM booking WHERE id = $1`, bus).Scan(&ctxBus))
	if goa != ctxHotel || goa == ctxBus {
		t.Fatalf("overlapping bookings not merged: flight %d hotel %d bus %d", goa, ctxHotel, ctxBus)
	}
	var c contexts.Context
	e.sys(func(tx pgx.Tx) (err error) {
		c, err = contexts.Get(e.ctx, tx, e.hh, e.kairav, goa, contexts.Today(e.now))
		return
	})
	if c.Name != "Trip to Goa" || c.Status != "proposed" || *c.StartsOn != "2026-12-22" || *c.EndsOn != "2026-12-27" ||
		len(c.Places) != 2 || *c.ProposedFrom != "booking" {
		t.Errorf("trip: %+v places %v", c, c.Places)
	}
	for _, pl := range c.Places {
		if pl == "Pune" {
			t.Error("home city became a trip place")
		}
	}
	// A one-way journey has no end yet.
	var busEnd *time.Time
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT ends_on FROM context WHERE id = $1`, ctxBus).Scan(&busEnd))
	if busEnd != nil {
		t.Errorf("one-way trip ends %v", busEnd)
	}
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_proposed' AND member_id = $1 AND status = 'open'`, e.kairav); n != 2 {
		t.Errorf("%d proposal items, want 2", n)
	}
	// Running again proposes nothing new.
	e.sys(func(tx pgx.Tx) (err error) {
		p, err = contexts.Propose(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	if p.FromBookings+p.FromSplitwise+p.FromLocation != 0 {
		t.Errorf("second run proposed %+v", p)
	}
	// Priya may not confirm Kairav's trip; Kairav confirms one and rejects the other.
	e.sys(func(tx pgx.Tx) error {
		if err := contexts.Confirm(e.ctx, tx, e.hh, e.priya, goa, e.now); err != contexts.ErrForbidden {
			return fmt.Errorf("priya confirming: %v", err)
		}
		if err := contexts.Confirm(e.ctx, tx, e.hh, e.kairav, goa, e.now); err != nil {
			return err
		}
		return contexts.Reject(e.ctx, tx, e.hh, e.kairav, ctxBus)
	})
	if n := e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_proposed' AND status = 'open'`); n != 0 {
		t.Errorf("%d proposal items still open", n)
	}
	if n := e.count(`SELECT count(*) FROM context WHERE status = 'active'`); n != 1 {
		t.Errorf("%d active", n)
	}
	// A rejected trip's booking is not proposed again.
	e.sys(func(tx pgx.Tx) (err error) {
		p, err = contexts.Propose(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	if p.FromBookings != 0 {
		t.Errorf("re-proposed after reject: %+v", p)
	}
	// A new Splitwise group over the trip's dates joins the trip instead of making another.
	e.sys(func(tx pgx.Tx) error {
		_, err := tx.Exec(e.ctx, `INSERT INTO splitwise_link (household_id, member_id, splitwise_expense_id, group_id, total_paise,
			my_share_paise, remote_updated_at, description, expense_date)
			VALUES ($1, $2, 1001, 555, 400000, 100000, now(), 'Dinner', '2026-12-23'),
			       ($1, $3, 1002, 556, 300000, 100000, now(), 'Movie', '2026-12-10')`, e.hh, e.kairav, e.priya)
		return err
	})
	e.sys(func(tx pgx.Tx) (err error) {
		p, err = contexts.Propose(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	if p.Attached != 1 || p.FromSplitwise != 1 {
		t.Errorf("splitwise: %+v", p)
	}
	if e.count(`SELECT count(*) FROM context WHERE id = $1 AND splitwise_group_id = 555`, goa) != 1 {
		t.Error("group not linked to the trip")
	}
	if e.count(`SELECT count(*) FROM context c JOIN context_member m ON m.context_id = c.id
		WHERE c.splitwise_group_id = 556 AND c.proposed_from = 'splitwise_group' AND m.member_id = $1`, e.priya) != 1 {
		t.Error("new group not proposed for its member")
	}
}

func TestProposeFromLocation(t *testing.T) {
	e := setup(t)
	// Home is Pune: most debits over 60 days.
	for _, d := range []string{"2026-11-01", "2026-11-04", "2026-11-09", "2026-11-15", "2026-11-22", "2026-11-28", "2026-12-02"} {
		e.captured(e.kairav, d, 30000, "Corner Store", "Pune", nil)
	}
	// Three days in Jaipur.
	for _, d := range []string{"2026-12-05", "2026-12-06", "2026-12-06", "2026-12-07"} {
		e.captured(e.kairav, d, 50000, "Palace Cafe", "Jaipur", nil)
	}
	// A day trip to Mumbai is not a trip.
	e.captured(e.kairav, "2026-12-11", 70000, "Sea Face Diner", "Mumbai", nil)
	// Priya's pattern is her own: one Jaipur day for her proposes nothing.
	e.captured(e.priya, "2026-12-06", 10000, "Palace Cafe", "Jaipur", nil)

	var p contexts.Proposed
	e.sys(func(tx pgx.Tx) (err error) {
		p, err = contexts.Propose(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	if p.FromLocation != 1 {
		t.Fatalf("proposed %+v, want 1 from location", p)
	}
	var name, start, end string
	var member int64
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT c.name, c.starts_on::text, c.ends_on::text, m.member_id FROM context c
		JOIN context_member m ON m.context_id = c.id WHERE c.proposed_from = 'location'`).Scan(&name, &start, &end, &member))
	if name != "Trip to Jaipur" || start != "2026-12-05" || end != "2026-12-07" || member != e.kairav {
		t.Errorf("got %s %s..%s for %d", name, start, end, member)
	}
	// Rejected: not proposed again.
	e.sys(func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(e.ctx, `SELECT id FROM context WHERE proposed_from = 'location'`).Scan(&id); err != nil {
			return err
		}
		if err := contexts.Reject(e.ctx, tx, e.hh, e.kairav, id); err != nil {
			return err
		}
		p, err := contexts.Propose(e.ctx, tx, e.hh, contexts.Today(e.now))
		if p.FromLocation != 0 {
			return fmt.Errorf("re-proposed: %+v", p)
		}
		return err
	})
}

func TestAwayRuns(t *testing.T) {
	days := map[string][]time.Time{
		"pune":   {date("2026-12-01"), date("2026-12-02")},
		"goa":    {date("2026-12-12"), date("2026-12-14"), date("2026-12-13")},
		"mumbai": {date("2026-12-03"), date("2026-12-05")},
	}
	runs := contexts.AwayRuns("pune", days, map[string]string{"goa": "Goa", "mumbai": "Mumbai", "pune": "Pune"})
	if len(runs) != 1 || runs[0].City != "Goa" || !runs[0].Start.Equal(date("2026-12-12")) || !runs[0].End.Equal(date("2026-12-14")) {
		t.Errorf("runs: %+v", runs)
	}
}

func TestBudgetAndReimbursement(t *testing.T) {
	e := setup(t)
	budget := int64(1000000) // ₹10,000
	club := e.create(contexts.New{Kind: "club", Name: "Robotics meet", StartsOn: dp("2026-12-15"), EndsOn: dp("2026-12-23"),
		MemberIDs: []int64{e.kairav}, BudgetPaise: &budget, Reimbursable: true, ReimbursedBy: "Campus Robotics Club",
		Status: "active", ProposedFrom: "manual"})
	tag := func(paise int64, day string) {
		id := e.statement(e.bankAcct, day, paise, "UPI PARTS SHOP")
		e.sys(func(tx pgx.Tx) error { return contexts.TagEntries(e.ctx, tx, e.hh, e.kairav, club, []int64{id}, e.now) })
	}
	check := func() int {
		var n int
		e.sys(func(tx pgx.Tx) (err error) {
			n, err = contexts.CheckBudgets(e.ctx, tx, e.hh, contexts.Today(e.now))
			return
		})
		return n
	}
	tag(500000, "2026-12-16")
	if n := check(); n != 0 {
		t.Errorf("alert at 50%%: %d", n)
	}
	tag(350000, "2026-12-17")
	if n := check(); n != 1 {
		t.Errorf("crossing 80%%: %d alerts", n)
	}
	if n := check(); n != 0 {
		t.Errorf("80%% alert repeated: %d", n)
	}
	var title string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT title FROM inbox_item WHERE dedupe_key = $1`,
		fmt.Sprintf("context_budget:%d:%d:80", club, e.kairav)).Scan(&title))
	if title != "Robotics meet: 85% spent, 3 days left (budget ₹10,000)" {
		t.Errorf("title %q", title)
	}
	tag(200000, "2026-12-18")
	if n := check(); n != 1 {
		t.Errorf("crossing 100%%: %d alerts", n)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_budget' AND status = 'open'`) != 1 {
		t.Error("the 80% alert should be superseded by the 100% one")
	}
	var c contexts.Context
	e.sys(func(tx pgx.Tx) (err error) {
		c, err = contexts.Get(e.ctx, tx, e.hh, e.kairav, club, contexts.Today(e.now))
		return
	})
	if c.SpentPaise != 1050000 || c.PctSpent == nil || *c.PctSpent != 105 || c.DaysLeft == nil || *c.DaysLeft != 3 ||
		c.Summary != "105% spent, 3 days left" {
		t.Errorf("burn: %+v", c)
	}

	// Closing a reimbursable context opens the reimbursement, once.
	var oid *int64
	e.sys(func(tx pgx.Tx) (err error) {
		oid, err = contexts.Close(e.ctx, tx, e.hh, e.kairav, club, e.now)
		return
	})
	if oid == nil {
		t.Fatal("no reimbursement obligation")
	}
	var kind, dedupe string
	var expected int64
	var matcher []byte
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT kind, expected_paise, dedupe_key, matcher::text FROM obligation WHERE id = $1`, *oid).
		Scan(&kind, &expected, &dedupe, &matcher))
	if kind != "reimbursement" || expected != 1050000 || dedupe != fmt.Sprintf("reimb:context:%d", club) {
		t.Errorf("obligation %s %d %s %s", kind, expected, dedupe, matcher)
	}
	if e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_budget' AND status = 'open'`) != 0 {
		t.Error("budget alert left open after closing")
	}
	e.sys(func(tx pgx.Tx) error {
		if _, err := contexts.Close(e.ctx, tx, e.hh, e.kairav, club, e.now); err == nil {
			return fmt.Errorf("closed twice")
		}
		return nil
	})
}

func TestCaptureContext(t *testing.T) {
	e := setup(t)
	trip := e.create(contexts.New{Name: "Goa trip", StartsOn: dp("2026-12-12"), MemberIDs: []int64{e.kairav},
		Places: []string{"Goa"}, Status: "active", ProposedFrom: "manual"})
	proposed := e.create(contexts.New{Name: "Maybe", StartsOn: dp("2026-12-12"), MemberIDs: []int64{e.kairav}, ProposedFrom: "manual"})
	// The phone had the trip on: tagged when posted, even with no location.
	id := e.captured(e.kairav, "2026-12-13", 40000, "Ferry Tickets", "", &trip)
	if c, by := e.tagOf(id); c != trip || by != "user" {
		t.Errorf("capture tag: %d %s", c, by)
	}
	// A context that isn't active (or isn't the household's) is ignored.
	id2 := e.captured(e.kairav, "2026-12-13", 41000, "Ferry Tickets", "", &proposed)
	if c, _ := e.tagOf(id2); c != 0 {
		t.Errorf("tagged to a proposal: %d", c)
	}
	bogus := int64(999999)
	id3 := e.captured(e.kairav, "2026-12-13", 42000, "Ferry Tickets", "", &bogus)
	if c, _ := e.tagOf(id3); c != 0 {
		t.Errorf("tagged to an unknown context: %d", c)
	}
}
