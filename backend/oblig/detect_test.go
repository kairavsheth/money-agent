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
		// "If debited" owes nothing by itself: FromMessage opens the refund only with the debit on
		// record (failedOnly, debitBefore). Prod 2026-12-16: Swiggy and Razorpay notices with no debit.
		{"UPI failed, will be reversed if debited",
			"Your UPI txn of Rs.500.00 to ACME STORES failed. If amount is debited from a/c XX2210, it will be reversed within 3-5 days. UPI Ref 412345678901",
			nil},
		{"Swiggy not completed, if debited",
			"Payment Alert : Your payment for Swiggy order #XX6803 was not completed. Any amount if debited will be refunded in 4-7 days.", nil},
		{"bank: reversal initiated to the card",
			"A transaction reversal of Rs. 728.00 has been initiated to your HDFC Bank Credit Card ending 8605 From Merchant: NOOK AND KETTLE", nil},
		{"bank: refund initiated on the card",
			"Refund initiated: Amt: Rs.899.00 on HDFC Bank Credit Card 5774.To receive your Refund,please update your Bank details", nil},
		{"concierge: refund still awaited",
			"Re: Refund Details Requested from Airline – Update Awaited. Dear Mr. Sheth, the refund of Rs. 4970 is yet to be initiated", nil},
		{"concierge: subject says awaited, body says processed",
			"Re: Refund Details Requested from Airline – Update Awaited. Please find below the response from our travel partner: a refund of INR 4970/- has been successfully processed from our end on 26-Nov-26.",
			&Signal{Kind: SignalRefund, AmountPaise: 497000, Counterparty: "Airline"}},
		{"autopay disabled",
			"AutoPay Disabled! For BESTMumbai Bill XX0398 on HDFC Bank SmartPay. Kindly pay future bills manually.", nil},
		{"FASTag top-up by standing instruction",
			"Alert! Rs.1000.0 added to your HDFC Bank NETC FASTag via standing instruction on CARDS. Balance now: Rs.1441.0.", nil},
		{"standing instruction to an account",
			"Alert! You've successfully set Standing Instruction for Money Transfer to A/c XX8782 from A/c XX9253 via HDFC Bank Online Banking.", nil},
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
