package parsers

import (
	"testing"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// Synthetic, redacted samples only.
func TestDeriveReadsOtherMessagesOfTheSameShape(t *testing.T) {
	cases := []struct {
		name, text, other string
		p                 capture.Parsed
		want              capture.Parsed
	}{
		{
			name:  "card spend",
			text:  "Rs.1,250.00 spent on your Card XX4321 at SWIGGY on 02-12-26. Avl Lmt Rs.48,750.00. Not you? Call 1800-000-0000",
			other: "Rs.75,000.50 spent on your Card XX9876 at AMAZON PAY on 01-12-26. Avl Lmt Rs.12.00. Not you? Call 1800-000-0000",
			p:     capture.Parsed{AmountPaise: 125000, Direction: "debit", AccountLast4: "4321", AccountKind: "card", Counterparty: "SWIGGY"},
			want:  capture.Parsed{AmountPaise: 7500050, Direction: "debit", AccountLast4: "9876", AccountKind: "card", Counterparty: "AMAZON PAY"},
		},
		{
			name:  "upi debit",
			text:  "Sent Rs.450 from A/c XX1111 to shop.owner@okaxis on 03-12-26. UPI Ref 412345678901. Not you? SMS BLOCK",
			other: "Sent Rs.12 from A/c XX2222 to someone-else@ybl on 04-12-26. UPI Ref 498765432109. Not you? SMS BLOCK",
			p:     capture.Parsed{AmountPaise: 45000, Direction: "debit", AccountLast4: "1111", VPA: "shop.owner@okaxis", Reference: "412345678901"},
			want:  capture.Parsed{AmountPaise: 1200, Direction: "debit", AccountLast4: "2222", VPA: "someone-else@ybl", Reference: "498765432109"},
		},
		{
			name:  "credit with lakh grouping",
			text:  "INR 1,23,456.70 credited to a/c XX5555 on 03-Dec-26 by NEFT. Bal INR 2,00,000.00",
			other: "INR 9.10 credited to a/c XX6666 on 04-Dec-26 by NEFT. Bal INR 10.00",
			p:     capture.Parsed{AmountPaise: 12345670, Direction: "credit", AccountLast4: "5555"},
			want:  capture.Parsed{AmountPaise: 910, Direction: "credit", AccountLast4: "6666"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec, err := Derive(c.text, c.p)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := spec.Match(c.text)
			if !ok || got.AmountPaise != c.p.AmountPaise || got.AccountLast4 != c.p.AccountLast4 {
				t.Fatalf("own text: %+v %v (pattern %s)", got, ok, spec.Pattern)
			}
			got, ok = spec.Match(c.other)
			if !ok {
				t.Fatalf("other text didn't match %s", spec.Pattern)
			}
			if got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
			if _, ok := spec.Match("Your OTP is 123456. Do not share."); ok {
				t.Fatal("matched an unrelated message")
			}
		})
	}
}

func TestDeriveRefusesWhenAmountIsAbsent(t *testing.T) {
	if _, err := Derive("Payment received, thank you", capture.Parsed{AmountPaise: 100, Direction: "credit"}); err != ErrNoTemplate {
		t.Fatalf("got %v", err)
	}
}

func TestParseRupees(t *testing.T) {
	for in, want := range map[string]int64{"1,23,456.7": 12345670, "450": 45000, "0.05": 5, "12.50": 1250} {
		if got, ok := parseRupees(in); !ok || got != want {
			t.Errorf("%s: %d %v", in, got, ok)
		}
	}
	if _, ok := parseRupees("1.234"); ok {
		t.Error("three decimals accepted")
	}
}
