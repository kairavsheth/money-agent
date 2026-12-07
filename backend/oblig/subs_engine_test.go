package oblig_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/oblig"
)

func (e *env) mandates() []map[string]any {
	e.t.Helper()
	rows, err := e.d.Sys.Query(e.ctx, `SELECT json_build_object('payee', payee, 'kind', kind, 'status', status, 'amount', amount_paise,
		'charges', charges, 'obligation_id', obligation_id, 'registry_id', registry_id) FROM mandate WHERE household_id = $1 ORDER BY id`, e.hh)
	e.must(err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[map[string]any])
	e.must(err)
	return out
}

func TestMandateListFromSMSAndLedgerThenRevoked(t *testing.T) {
	e := setup(t)
	e.sms("UPI AutoPay mandate of Rs 199.00 towards MUSICO created successfully. Frequency: Monthly", at(2026, 10, 1))
	e.sms("Rs 199.00 debited via UPI AutoPay for MUSICO. UPI Ref 512345678901", at(2026, 11, 1))
	// An insurance premium paid by NACH only shows on the statement.
	e.post(e.bankAcc, day(2026, 6, 10), -1250000, "ACH D- TP ACH ICICIPRULIFE-123456")
	e.post(e.bankAcc, day(2026, 7, 10), -1250000, "ACH D- TP ACH ICICIPRULIFE-123457")
	res := e.run(at(2026, 11, 2))
	e.run(at(2026, 11, 3)) // idempotent
	ms := e.mandates()
	if res.MandateCharges != 2 || len(ms) != 2 {
		t.Fatalf("%+v %+v", res, ms)
	}
	mu, ins := ms[0], ms[1]
	if mu["payee"] != "MUSICO" || mu["kind"] != "upi_autopay" || mu["status"] != "active" || mu["charges"].(float64) != 1 ||
		mu["obligation_id"] == nil || mu["amount"].(float64) != 19900 {
		t.Fatalf("musico %+v", mu)
	}
	if ins["payee"] != "ICICIPRULIFE" || ins["kind"] != "emandate" || ins["charges"].(float64) != 2 || ins["amount"].(float64) != 1250000 {
		t.Fatalf("insurance %+v", ins)
	}
	// Revoked: the mandate shows it and its subscription stops expecting charges.
	e.sms("Your UPI AutoPay mandate for Rs 199 to MUSICO has been revoked", at(2026, 11, 10))
	ms = e.mandates()
	if ms[0]["status"] != "revoked" || len(e.mandates()) != 2 {
		t.Fatalf("%+v", ms)
	}
	if os := e.obligations(oblig.Subscription); len(os) != 1 || os[0].status != "cancelled" {
		t.Fatalf("%+v", os)
	}
}

func (e *env) notice(text, from string) {
	e.t.Helper()
	e.seq++
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		var raw int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, body_redacted, content_sha256)
			VALUES ($1, $2, 'email', $3, now(), $4, md5($3)) RETURNING id`, e.hh, e.kairav, fmt.Sprintf("t:%d", e.seq), text).Scan(&raw); err != nil {
			return err
		}
		_, err := oblig.FromNotice(e.ctx, tx, oblig.Message{HouseholdID: e.hh, MemberID: e.kairav, RawEventID: raw, Text: text,
			ReceivedAt: at(2026, 12, 7)}, from)
		return err
	}))
}

func TestTrialAndPriceNotices(t *testing.T) {
	e := setup(t)
	e.notice("Your free trial ends on 14 Dec 2026. After that you'll be charged ₹649/month.", "StreamFlix")
	e.notice("Your free trial ends on 14 Dec 2026. After that you'll be charged ₹649/month.", "StreamFlix") // again: one
	os := e.obligations(oblig.Subscription)
	if len(os) != 1 || !os[0].dueBy.Equal(day(2026, 12, 14)) || *os[0].expected != 64900 {
		t.Fatalf("%+v", os)
	}
	cards := e.inbox("agent_question")
	if len(cards) != 1 || cards[0]["_title"] != "StreamFlix free trial ends 14 Dec" {
		t.Fatalf("%+v", cards)
	}
	// It converts: the trial date clears.
	e.post(e.bankAcc, day(2026, 12, 14), -64900, "POS STREAMFLIX COM")
	if res := e.run(at(2026, 12, 15)); res.Match.Charged != 1 {
		t.Fatalf("%+v", res)
	}
	if n := e.count(`SELECT count(*) FROM subscription_info WHERE trial_ends_on IS NULL AND obligation_id = $1`, os[0].id); n != 1 {
		t.Fatal("trial not cleared")
	}
	// A price rise announced for it.
	e.notice("Your plan price will change from ₹649 to ₹799 a month from 14 Jan 2027.", "StreamFlix")
	cards = e.inbox("agent_question")
	if len(cards) != 2 || cards[1]["_title"] != "StreamFlix is going up to ₹799" {
		t.Fatalf("%+v", cards)
	}
	// A notice for a service the household doesn't pay is ignored.
	e.notice("Your plan price will change from ₹99 to ₹149 a month.", "Gadgetly")
	if len(e.inbox("agent_question")) != 2 {
		t.Fatal("card for an unknown service")
	}
}

func TestSharedSubscriptionSplitsAndCancelledStops(t *testing.T) {
	e := setup(t)
	e.post(e.bankAcc, day(2026, 9, 20), -64900, "POS STREAMFLIX COM")
	e.post(e.bankAcc, day(2026, 10, 20), -64900, "POS STREAMFLIX COM")
	e.post(e.bankAcc, day(2026, 11, 20), -64900, "POS STREAMFLIX COM")
	e.run(at(2026, 11, 21))
	os := e.obligations(oblig.Subscription)
	if len(os) != 1 {
		t.Fatalf("%+v", os)
	}
	names := []string{"Rohan", "Meera"}
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := oblig.SetSubscription(e.ctx, tx, e.hh, os[0].id, oblig.SubUpdate{SplitWith: &names})
		return err
	}))
	// December's charge arrives with its proposal: it is marked to split.
	dec := e.post(e.bankAcc, day(2026, 12, 20), -64900, "POS STREAMFLIX COM")
	var raw int64
	e.q(`INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, body_redacted, content_sha256)
		VALUES ($1, $2, 'sms', 't-dec', now(), 'x', 'x') RETURNING id`, []any{e.hh, e.kairav}, &raw)
	e.exec(`INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, amount_paise, direction,
		confidence, status, entry_id) VALUES ($1, $2, $3, 'test-dec', '2026-12-20', 64900, 'debit', 0.9, 'confirmed', $4)`,
		e.hh, e.kairav, raw, dec)
	e.run(at(2026, 12, 21))
	if n := e.count(`SELECT count(*) FROM txn_proposal WHERE entry_id = $1 AND split_with = ARRAY['Rohan','Meera']`, dec); n != 1 {
		t.Fatal("charge not split")
	}
	// The member says they'll cancel; no January charge: cancelled, not missed.
	v := "cancel"
	e.must(db.InTx(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
		_, err := oblig.SetSubscription(e.ctx, tx, e.hh, os[0].id, oblig.SubUpdate{Verdict: &v})
		return err
	}))
	e.run(at(2027, 1, 27))
	if os = e.obligations(oblig.Subscription); os[0].status != "cancelled" || len(e.inbox(oblig.KindSubscriptionAlert)) != 0 {
		t.Fatalf("%+v %+v", os, e.inbox(oblig.KindSubscriptionAlert))
	}
}
