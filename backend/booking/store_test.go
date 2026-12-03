package booking_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/booking"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/router"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

type env struct {
	t      *testing.T
	d      *testdb.DB
	ctx    context.Context
	hh, me int64
	seq    int
}

func setup(t *testing.T) *env {
	d := testdb.New(t)
	e := &env{t: t, d: d, ctx: context.Background()}
	if err := db.InTx(e.ctx, d.Sys, func(tx pgx.Tx) (err error) {
		e.hh, e.me, err = household.Create(e.ctx, tx, "Test", "Kairav")
		return
	}); err != nil {
		t.Fatal(err)
	}
	return e
}

// mail stores an email the way intake does: redacted text on raw_event, the pointer on email_message.
func (e *env) mail(from, text, kind string, sent time.Time) int64 {
	e.t.Helper()
	e.seq++
	var id int64
	if err := db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender,
			body_redacted, content_sha256) VALUES ($1, $2, 'email', $3, $4, $5, $6, 'x') RETURNING id`,
			e.hh, e.me, fmt.Sprintf("msgid:%d", e.seq), sent, from, ingest.Redact(text)).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO email_message (raw_event_id, household_id, member_id, envelope_from, envelope_to,
			header_from, subject, sent_at, object_key, size_bytes, kind)
			VALUES ($1, $2, $3, 'fwd@example.com', 'me@example.com', $4, '', $5, 'mail/raw/x', 100, $6)`,
			id, e.hh, e.me, from, sent, kind)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.d.Sys.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) process(llm booking.LLM) booking.Stats {
	e.t.Helper()
	st, err := booking.Process(e.ctx, e.d.Sys, e.hh, llm, 50)
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

var sent = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func TestProcessAndRefund(t *testing.T) {
	e := setup(t)
	e.mail(`"Skyline Air" <noreply@skylineair.example>`, `Your booking is confirmed

PNR: K7QX2M
From: Pune (PNQ)
To: Goa (GOI)
Departure: Sat, 12 Dec 2026, 06:15
Return: Thu, 17 Dec 2026, 19:40
Total fare: ₹9,840.00
Flight: SK 512, Terminal 1`, "alert", sent)
	e.mail(`"RoadOwl Travels" <tickets@roadowl.example>`, `Your bus ticket

Ticket No: RO5521
Boarding point: Pune
Dropping point: Panaji
Date of journey: 11 Dec 2026
Seat no: L4
Total amount: ₹2,400.00`, "alert", sent)
	e.mail("alerts@bank.example", "Rs.450.00 debited from a/c XX2210 on 02 Dec 2026.", "alert", sent)

	st := e.process(nil)
	if st.Checked != 3 || st.Bookings != 2 {
		t.Fatalf("stats %+v", st)
	}
	if st := e.process(nil); st.Checked != 0 {
		t.Fatalf("emails read twice: %+v", st)
	}
	// The same confirmation again (a reminder) is the same booking.
	e.mail(`"Skyline Air" <noreply@skylineair.example>`, "Reminder\n\nPNR: K7QX2M\nDeparture: 12 Dec 2026\nFlight: SK 512", "alert", sent)
	e.process(nil)
	if n := e.count(`SELECT count(*) FROM booking`); n != 2 {
		t.Fatalf("%d bookings", n)
	}

	// Cancellations: the flight states a refund and a timeline; the bus states neither.
	cancelAt := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	e.mail(`"Skyline Air" <noreply@skylineair.example>`, `Your booking K7QX2M has been cancelled

PNR: K7QX2M
Refund amount: ₹6,840.00
The refund will be credited within 7 working days.`, "alert", cancelAt)
	e.mail(`"RoadOwl Travels" <tickets@roadowl.example>`, "Ticket cancelled\n\nTicket No: RO5521\nYour ticket cancelled successfully.", "other", cancelAt)
	st = e.process(nil)
	if st.Cancelled != 2 {
		t.Fatalf("stats %+v", st)
	}
	type ob struct {
		Expected int64
		DueBy    string
		Matcher  map[string]any
		Kind     string
		Member   int64
	}
	get := func(pnr string) ob {
		var o ob
		var m []byte
		if err := e.d.Sys.QueryRow(e.ctx, `SELECT o.expected_paise, o.due_by::text, o.matcher, o.kind, o.member_id FROM booking b
			JOIN obligation o ON o.id = b.obligation_id WHERE b.pnr = $1 AND b.status = 'cancelled'
			  AND o.dedupe_key = 'refund:booking:' || b.id`, pnr).Scan(&o.Expected, &o.DueBy, &m, &o.Kind, &o.Member); err != nil {
			t.Fatalf("%s: %v", pnr, err)
		}
		json.Unmarshal(m, &o.Matcher)
		return o
	}
	fl := get("K7QX2M")
	if fl.Kind != "refund" || fl.Expected != 684000 || fl.DueBy != "2026-12-16" || fl.Member != e.me ||
		fl.Matcher["direction"] != "credit" || fl.Matcher["amount_paise"].(float64) != 684000 {
		t.Errorf("flight refund %+v", fl)
	}
	if w, _ := json.Marshal(fl.Matcher["counterparty_words"]); string(w) != `["air","skyline"]` {
		t.Errorf("words %s", w)
	}
	bus := get("RO5521")
	if bus.Expected != 240000 || bus.DueBy != "2026-12-12" {
		t.Errorf("bus refund %+v (want the booking amount, due in 7 days)", bus)
	}
	// Reading the cancellation again opens nothing new.
	e.mail(`"Skyline Air" <noreply@skylineair.example>`, "Booking cancelled\n\nPNR: K7QX2M\nYour booking has been cancelled.", "alert", cancelAt)
	e.process(nil)
	if n := e.count(`SELECT count(*) FROM obligation`); n != 2 {
		t.Errorf("%d obligations", n)
	}
}

type fakeLLM struct {
	calls int
	out   *booking.Extracted
	err   error
}

func (f *fakeLLM) ExtractBooking(context.Context, int64, int64, string, string) (*booking.Extracted, error) {
	f.calls++
	return f.out, f.err
}

func TestModelFallback(t *testing.T) {
	e := setup(t)
	// Free-form wording no template reads, about a reservation.
	e.mail(`"Quiet Pines" <hello@quietpines.example>`, "We look forward to hosting you! Your reservation QP-7781 for the cottage "+
		"starts 9 January 2027 and you stay until 11 January 2027. You paid Rs 8,200.", "other", sent)
	// A bank alert that says nothing about bookings never reaches the model.
	e.mail("alerts@bank.example", "Rs.450.00 debited from a/c XX2210 on 02 Dec 2026.", "alert", sent)
	start := time.Date(2027, 1, 9, 0, 0, 0, 0, time.UTC)
	amt := int64(820000)
	f := &fakeLLM{out: &booking.Extracted{Kind: booking.Hotel, Provider: "Quiet Pines", PNR: "QP-7781", StartsOn: &start, AmountPaise: &amt}}
	st := e.process(f)
	if f.calls != 1 || st.ByModel != 1 || st.Bookings != 1 {
		t.Fatalf("calls %d stats %+v", f.calls, st)
	}
	if n := e.count(`SELECT count(*) FROM booking WHERE read_by = 'model' AND pnr = 'QP-7781'`); n != 1 {
		t.Error("model booking not stored")
	}
	// A transient failure is retried next tick; a failure that asked the owner is not.
	e.mail(`"Quiet Pines" <hello@quietpines.example>`, "Your reservation QP-9 is noted, see you soon.", "other", sent)
	f2 := &fakeLLM{err: errors.New("timeout")}
	if st := e.process(f2); st.Waiting != 1 {
		t.Errorf("stats %+v", st)
	}
	f3 := &fakeLLM{err: fmt.Errorf("wrapped: %w", router.ErrNeedsOwner)}
	if st := e.process(f3); st.Checked != 1 {
		t.Errorf("stats %+v", st)
	}
	if st := e.process(f3); st.Checked != 0 || f3.calls != 1 {
		t.Errorf("asked again: %+v calls %d", st, f3.calls)
	}
}

type provider struct{ answer string }

func (p provider) Call(context.Context, router.Request) (router.Response, error) {
	return router.Response{Output: json.RawMessage(p.answer), TokensIn: 500, TokensOut: 100}, nil
}

// The email_extract schema runs through the real router: every value is checked against the email.
func TestRouterLLM(t *testing.T) {
	e := setup(t)
	cfg, err := router.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	text := "Your reservation QP-7781 for the cottage starts 9 January 2027 and you stay until 11 January 2027 in Coorg. You paid Rs 8,200."
	answer := func(amount string) string {
		return `{"is_booking": true, "is_cancellation": false, "kind": "hotel", "reference": "QP-7781", "provider": null,
		"start_date": "9 January 2027", "end_date": "11 January 2027", "origin": null, "destination": "Coorg",
		"amount": "` + amount + `", "refund_amount": null, "refund_by": null, "refund_within_days": null,
		"cancellation_terms": null, "confidence": 0.93}`
	}
	r := &router.Router{Cfg: cfg, Sys: e.d.Sys, Providers: map[string]router.Provider{"anthropic": provider{answer("8,200")}},
		Rand: func() float64 { return 1 }}
	x, err := (&booking.RouterLLM{R: r}).ExtractBooking(e.ctx, e.hh, 1, `"Quiet Pines" <hello@quietpines.example>`, text)
	if err != nil {
		t.Fatal(err)
	}
	if x == nil || x.Kind != "hotel" || x.PNR != "QP-7781" || *x.AmountPaise != 820000 || x.Destination != "Coorg" ||
		x.StartsOn.Format("2006-01-02") != "2027-01-09" || x.EndsOn.Format("2006-01-02") != "2027-01-11" || x.Provider != "Quiet Pines" {
		t.Fatalf("got %+v", x)
	}
	// An amount the email doesn't contain fails validation on every model: the owner is asked.
	r.Providers = map[string]router.Provider{"anthropic": provider{answer("9,200")}}
	if _, err := (&booking.RouterLLM{R: r}).ExtractBooking(e.ctx, e.hh, 2, "", text); !errors.Is(err, router.ErrNeedsOwner) {
		t.Fatalf("invented amount: %v", err)
	}
}

func TestFromOutputRejectsUnwrittenAmount(t *testing.T) {
	a := "1,234"
	k := "flight"
	ref := "AB12CD"
	if _, err := booking.FromOutput(booking.Output{IsBooking: true, Kind: &k, Reference: &ref, Amount: &a}, "", "fare Rs 1,235"); err == nil {
		t.Error("an amount not in the text was accepted")
	}
	x, err := booking.FromOutput(booking.Output{IsBooking: true, Kind: &k, Reference: &ref, Amount: &a}, "", "fare Rs 1,234")
	if err != nil || x == nil || *x.AmountPaise != 123400 {
		t.Errorf("%+v %v", x, err)
	}
}
