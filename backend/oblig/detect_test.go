package oblig

import (
	"testing"
	"time"
)

func TestDetect(t *testing.T) {
	d := func(y int, m time.Month, day int) *time.Time {
		v := time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
		return &v
	}
	cases := []struct {
		name string
		text string
		want *Signal // nil: no signal
	}{
		{"UPI failed, will be reversed",
			"Your UPI txn of Rs.500.00 to ACME STORES failed. If amount is debited from a/c XX2210, it will be reversed within 3-5 days. UPI Ref 412345678901",
			&Signal{Kind: SignalFailed, AmountPaise: 50000, Counterparty: "ACME STORES", Reference: "412345678901"}},
		{"card declined after debit",
			"Transaction of INR 1,299.00 on card XX4417 at SHOPKART declined. Amount debited will be refunded.",
			&Signal{Kind: SignalFailed, AmountPaise: 129900, Counterparty: "SHOPKART"}},
		{"unsuccessful with reference",
			"Payment of Rs 800 to CITY GAS was unsuccessful. Amount of Rs 800 debited will be credited back within 7 working days. Ref no: ABC1234567",
			&Signal{Kind: SignalFailed, AmountPaise: 80000, Counterparty: "CITY GAS", Reference: "ABC1234567"}},
		{"declined, nothing debited",
			"Txn of Rs 250 at CAFE declined due to insufficient balance.", nil},
		{"refund initiated by merchant",
			"Refund of Rs 1,499.00 for your order from SHOPKART has been initiated. It will reflect in 5-7 working days.",
			&Signal{Kind: SignalRefund, AmountPaise: 149900, Counterparty: "SHOPKART"}},
		{"travel site initiated a refund",
			"Dear Kairav, we've successfully initiated your airline refund of Rs.3516.0 for booking ID: XX2614 in your source account on 27-Nov-2026.",
			&Signal{Kind: SignalRefund, AmountPaise: 351600}},
		{"reversal initiated",
			"Reversal of Rs 300.00 initiated for failed txn to METRO RAIL",
			&Signal{Kind: SignalRefund, AmountPaise: 30000, Counterparty: "METRO RAIL"}},
		{"refund already credited",
			"Rs 1,499.00 has been credited to your a/c XX2210 towards refund from SHOPKART", nil},
		{"e-mandate registered",
			"Your e-mandate for Rs 649.00 towards STREAMFLIX has been successfully registered. Frequency: Monthly. Next debit on 05-12-2026",
			&Signal{Kind: SignalMandate, AmountPaise: 64900, Counterparty: "STREAMFLIX", Recurrence: "monthly", NextDate: d(2026, 12, 5)}},
		{"autopay charge, yearly",
			"Rs 1,999 debited via UPI AutoPay for CLOUDBOX yearly plan. UPI Ref 512345678901",
			&Signal{Kind: SignalMandate, AmountPaise: 199900, Counterparty: "CLOUDBOX", Recurrence: "yearly", Reference: "512345678901"}},
		{"standing instruction",
			"Standing instruction set up on your card XX4417 for INR 299.00 towards GYMPASS starting 01 Jan 2027",
			&Signal{Kind: SignalMandate, AmountPaise: 29900, Counterparty: "GYMPASS", Recurrence: "monthly", NextDate: d(2027, 1, 1)}},
		{"mandate revoked",
			"UPI AutoPay mandate for Rs 199 to MUSICO has been revoked", nil},
		{"plain debit", "Rs 450 debited from a/c XX2210 to VPA swiggy@icici", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := Detect(c.text)
			if c.want == nil {
				if ok {
					t.Fatalf("want no signal, got %+v", got)
				}
				return
			}
			if !ok {
				t.Fatal("no signal")
			}
			w := *c.want
			if got.Kind != w.Kind || got.AmountPaise != w.AmountPaise || got.Counterparty != w.Counterparty ||
				got.Reference != w.Reference || got.Recurrence != w.Recurrence {
				t.Fatalf("got %+v, want %+v", got, w)
			}
			if (got.NextDate == nil) != (w.NextDate == nil) || (w.NextDate != nil && !got.NextDate.Equal(*w.NextDate)) {
				t.Fatalf("next date %v, want %v", got.NextDate, w.NextDate)
			}
		})
	}
}

func TestAddWorkingDays(t *testing.T) {
	// Thursday 3 Dec 2026 + 7 working days: Fri 4, Mon 7 .. Fri 11, Mon 14.
	got := AddWorkingDays(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC), 7)
	if !got.Equal(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)) {
		t.Fatal(got)
	}
}
