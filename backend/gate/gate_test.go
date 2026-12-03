package gate_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/gate"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestDecide(t *testing.T) {
	pol := gate.Policy{MinConfidence: 0.97, MinConfirmations: 3, MaxAmountPaise: 5_000_00, Enabled: true}
	ok := gate.Facts{Confidence: 1, AmountPaise: 450_00, MerchantKey: "vpa:shop@bank", HasSuggestion: true, Confirmations: 3}
	cases := []struct {
		name   string
		mutP   func(*gate.Policy)
		mutF   func(*gate.Facts)
		want   bool
		reason string
	}{
		{"allowed", nil, nil, true, "merchant confirmed 3 times"},
		{"allowed at exactly the cap and thresholds", nil, func(f *gate.Facts) { f.AmountPaise = 5_000_00; f.Confidence = 0.97 }, true, ""},
		{"disabled", func(p *gate.Policy) { p.Enabled = false }, nil, false, "switched off"},
		{"new merchant: no key", nil, func(f *gate.Facts) { f.MerchantKey = "" }, false, "new merchant"},
		{"new merchant: no suggestion", nil, func(f *gate.Facts) { f.HasSuggestion = false }, false, "new merchant"},
		{"low confidence", nil, func(f *gate.Facts) { f.Confidence = 0.9 }, false, "confidence"},
		{"too few confirmations", nil, func(f *gate.Facts) { f.Confirmations = 2 }, false, "2 of 3"},
		{"above cap", nil, func(f *gate.Facts) { f.AmountPaise = 5_000_01 }, false, "cap"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, f := pol, ok
			if c.mutP != nil {
				c.mutP(&p)
			}
			if c.mutF != nil {
				c.mutF(&f)
			}
			got, reason := gate.Decide(p, f)
			if got != c.want {
				t.Fatalf("Decide = %v (%s), want %v", got, reason, c.want)
			}
			if reason == "" || !contains(reason, c.reason) {
				t.Fatalf("reason %q should contain %q", reason, c.reason)
			}
		})
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func TestPolicyForPrecedence(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		g, err := gate.PolicyFor(ctx, tx, "name:shop", "upi")
		if err != nil {
			return err
		}
		if g.Scope != "global" || g.MinConfidence != 0.97 || g.MinConfirmations != 3 || g.MaxAmountPaise != 5_000_00 || !g.Enabled {
			t.Fatalf("seeded global policy: %+v", g)
		}
		ins := func(scope, key string, maxPaise int64, enabled bool) {
			t.Helper()
			if _, err := tx.Exec(ctx, `INSERT INTO gate_policy (scope, scope_key, min_confidence, min_confirmations, max_amount_paise, enabled)
				VALUES ($1, $2, 0.9, 1, $3, $4)`, scope, key, maxPaise, enabled); err != nil {
				t.Fatal(err)
			}
		}
		ins("doc_kind", "upi", 111, true)
		if p, _ := gate.PolicyFor(ctx, tx, "name:shop", "upi"); p.Scope != "doc_kind" || p.MaxAmountPaise != 111 {
			t.Fatalf("doc_kind should beat global: %+v", p)
		}
		if p, _ := gate.PolicyFor(ctx, tx, "name:shop", "bank_txn"); p.Scope != "global" {
			t.Fatalf("other doc kind falls to global: %+v", p)
		}
		ins("merchant", "name:shop", 222, true)
		if p, _ := gate.PolicyFor(ctx, tx, "name:shop", "upi"); p.Scope != "merchant" || p.MaxAmountPaise != 222 {
			t.Fatalf("merchant should beat doc_kind: %+v", p)
		}
		if p, _ := gate.PolicyFor(ctx, tx, "name:other", "upi"); p.Scope != "doc_kind" {
			t.Fatalf("another merchant keeps doc_kind: %+v", p)
		}
		// A disabled merchant policy wins over the enabled global one.
		if _, err := tx.Exec(ctx, `UPDATE gate_policy SET enabled = false WHERE scope = 'merchant'`); err != nil {
			t.Fatal(err)
		}
		p, _ := gate.PolicyFor(ctx, tx, "name:shop", "upi")
		if p.Scope != "merchant" || p.Enabled {
			t.Fatalf("disabled merchant policy must win: %+v", p)
		}
		if ok, _ := gate.Decide(p, gate.Facts{Confidence: 1, MerchantKey: "name:shop", HasSuggestion: true, Confirmations: 9, AmountPaise: 1}); ok {
			t.Fatal("excluded merchant must not auto-post")
		}
		// No policy at all: never auto-post.
		if _, err := tx.Exec(ctx, `DELETE FROM gate_policy`); err != nil {
			t.Fatal(err)
		}
		if p, err := gate.PolicyFor(ctx, tx, "", ""); err != nil || p.Enabled {
			t.Fatalf("no policy: %+v %v", p, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
