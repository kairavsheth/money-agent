package contacts_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/contacts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// phoneHash is what the phone sends: the SHA-256 of a (synthetic) normalised number.
func phoneHash(n string) string {
	h := sha256.Sum256([]byte(n))
	return hex.EncodeToString(h[:])
}

func i64(v int64) *int64 { return &v }

func TestNameKey(t *testing.T) {
	cases := map[string]string{
		"Priya Shah":       "priya shah",
		"SHAH PRIYA":       "priya shah",
		"Mr. Rohan  Mehta": "mehta rohan",
		"Smt. A.B. Rao":    "a b rao",
		"":                 "",
	}
	for in, want := range cases {
		if got := contacts.NameKey(in); got != want {
			t.Errorf("NameKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestContacts(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var hh, me, other int64
	must(db.InTx(ctx, d.Sys, func(tx pgx.Tx) (err error) {
		if hh, me, err = household.Create(ctx, tx, "Test", "Kairav"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, 'Dad', 'member') RETURNING id`, hh).Scan(&other)
	}))
	sys := func(f func(tx pgx.Tx) error) error { return db.InTx(ctx, d.Sys, f) }

	priya := contacts.Input{Name: " Priya Shah ", PhoneSHA256: strings.ToUpper(phoneHash("+919800000001")),
		VPAs: []string{"Priya.S@OKHDFC"}, SplitwiseUserID: i64(200)}
	rohan := contacts.Input{Name: "Rohan Mehta", PhoneSHA256: phoneHash("+919800000002")}

	// Validation: a raw number, a bad UPI ID or an empty name are refused, and nothing is written.
	for _, bad := range []contacts.Input{
		{Name: "Priya", PhoneSHA256: "+919800000001"},
		{Name: "Priya", PhoneSHA256: "9800000001"},
		{Name: "Priya", PhoneSHA256: phoneHash("x"), VPAs: []string{"priya"}},
		{Name: " ", PhoneSHA256: phoneHash("x")},
	} {
		err := sys(func(tx pgx.Tx) error {
			_, err := contacts.Upsert(ctx, tx, hh, me, []contacts.Input{rohan, bad})
			return err
		})
		if !errors.Is(err, contacts.ErrInvalid) {
			t.Fatalf("%+v: want ErrInvalid, got %v", bad, err)
		}
	}

	var got []contacts.Contact
	must(sys(func(tx pgx.Tx) (err error) {
		got, err = contacts.Upsert(ctx, tx, hh, me, []contacts.Input{priya, rohan})
		return
	}))
	if len(got) != 2 || got[0].Name != "Priya Shah" || got[0].PhoneSHA256 != phoneHash("+919800000001") ||
		*got[0].SplitwiseUserID != 200 || len(got[0].VPAs) != 1 ||
		got[0].VPAs[0] != (contacts.VPA{VPA: "priya.s@okhdfc", LearnedFrom: "manual", Confirmed: true}) || len(got[1].VPAs) != 0 {
		t.Fatalf("upsert: %+v", got)
	}
	// Sending the same contact again (renamed, another UPI ID, no Splitwise id) updates it in place.
	priya2 := contacts.Input{Name: "Priya S", PhoneSHA256: phoneHash("+919800000001"), VPAs: []string{"9800000001@ybl", "priya.s@okhdfc"}}
	must(sys(func(tx pgx.Tx) (err error) {
		got, err = contacts.Upsert(ctx, tx, hh, me, []contacts.Input{priya2})
		return
	}))
	if len(got) != 1 || got[0].Name != "Priya S" || *got[0].SplitwiseUserID != 200 || len(got[0].VPAs) != 2 {
		t.Fatalf("re-upsert: %+v", got)
	}
	// Another member's list is their own.
	must(sys(func(tx pgx.Tx) (err error) {
		got, err = contacts.List(ctx, tx, hh, other)
		return
	}))
	if len(got) != 0 {
		t.Fatalf("other member sees %+v", got)
	}
	// Row-level security agrees: as the other member, none of my contacts are visible.
	var n int
	must(db.AsMember(ctx, d.App, hh, other, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM contact`).Scan(&n)
	}))
	if n != 0 {
		t.Fatalf("RLS: other member sees %d contacts", n)
	}

	// Learning UPI IDs from confirmed debits.
	seq := 0
	proposal := func(member int64, source, status, direction, counterparty, vpa string) int64 {
		t.Helper()
		seq++
		var id int64
		must(sys(func(tx pgx.Tx) error {
			var ev int64
			if err := tx.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
				VALUES ($1, $2, $3, $4, now(), 'VM-SYNBNK', 'Rs.500.00 debited', 'x') RETURNING id`,
				hh, member, source, fmt.Sprintf("ev-%d", seq)).Scan(&ev); err != nil {
				return err
			}
			var cp, mk *string
			if counterparty != "" {
				cp = &counterparty
			}
			if vpa != "" {
				k := "vpa:" + vpa
				mk = &k
			}
			return tx.QueryRow(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on,
				amount_paise, direction, counterparty, merchant_key, confidence, status)
				VALUES ($1, $2, $3, $4, '2026-11-20', 50000, $5, $6, $7, 0.9, $8) RETURNING id`,
				hh, member, ev, fmt.Sprintf("k-%d", seq), direction, cp, mk, status).Scan(&id)
		}))
		return id
	}
	learn := func(pid int64) bool {
		t.Helper()
		var ok bool
		must(sys(func(tx pgx.Tx) (err error) { ok, err = contacts.Learn(ctx, tx, pid); return }))
		return ok
	}
	cases := []struct {
		name string
		pid  int64
		want bool
	}{
		{"pending is not learned", proposal(me, "sms", "pending", "debit", "ROHAN MEHTA", "rohan.m@okicici"), false},
		{"credit is not learned", proposal(me, "sms", "confirmed", "credit", "ROHAN MEHTA", "rohan.m@okicici"), false},
		{"email alert is not learned", proposal(me, "email", "confirmed", "debit", "ROHAN MEHTA", "rohan.m@okicici"), false},
		{"no name", proposal(me, "sms", "confirmed", "debit", "rohan.m@okicici", "rohan.m@okicici"), false},
		{"no contact of that name", proposal(me, "sms", "confirmed", "debit", "SWIGGY", "swiggy@icici"), false},
		{"someone else's contact", proposal(other, "sms", "confirmed", "debit", "ROHAN MEHTA", "rohan.m@okicici"), false},
		{"known UPI ID", proposal(me, "notification", "confirmed", "debit", "Priya S", "priya.s@okhdfc"), false},
		{"learned from SMS", proposal(me, "sms", "confirmed", "debit", "MEHTA ROHAN", "rohan.m@okicici"), true},
		{"again: already known", proposal(me, "sms", "edited", "debit", "Rohan Mehta", "rohan.m@okicici"), false},
		{"learned from a notification", proposal(me, "notification", "edited", "debit", "Mr Rohan Mehta", "rohan@ybl"), true},
	}
	for _, tc := range cases {
		if got := learn(tc.pid); got != tc.want {
			t.Errorf("%s: Learn = %v, want %v", tc.name, got, tc.want)
		}
	}
	if learn(999999) {
		t.Fatal("unknown proposal learned")
	}
	must(sys(func(tx pgx.Tx) (err error) {
		got, err = contacts.List(ctx, tx, hh, me)
		return
	}))
	var r contacts.Contact
	for _, c := range got {
		if c.Name == "Rohan Mehta" {
			r = c
		}
	}
	if len(r.VPAs) != 2 || r.VPAs[0].Confirmed || r.VPAs[0].VPA != "rohan.m@okicici" || r.VPAs[0].LearnedFrom != "sms" ||
		r.VPAs[1].LearnedFrom != "notification" {
		t.Fatalf("learned UPI IDs: %+v", r)
	}
	// The member confirms one by sending it: it stays learned from SMS, now confirmed.
	must(sys(func(tx pgx.Tx) (err error) {
		got, err = contacts.Upsert(ctx, tx, hh, me, []contacts.Input{{Name: "Rohan Mehta", PhoneSHA256: rohan.PhoneSHA256,
			VPAs: []string{"rohan.m@okicici"}}})
		return
	}))
	if v := got[0].VPAs[0]; v.VPA != "rohan.m@okicici" || !v.Confirmed || v.LearnedFrom != "sms" {
		t.Fatalf("confirmed: %+v", got[0].VPAs)
	}
}
