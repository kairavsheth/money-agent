package parsers

import (
	"testing"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// Synthetic, realistically shaped messages (redacted, as the server sees them).
func TestSeeds(t *testing.T) {
	ts := make([]Template, len(Seeds))
	for i, s := range Seeds {
		ts[i] = Template{ID: int64(i + 1), SenderPattern: SenderPattern(s.Sender), DocKind: s.DocKind, Spec: s.Spec}
	}
	for _, tc := range []struct {
		name, sender, text string
		want               capture.Parsed
	}{
		{"card upi, short", "JX-HDFCBK-S", "Txn Rs.116.82\nOn HDFC Bank Card 4250\nAt *bdpg@hdfcbank",
			capture.Parsed{AmountPaise: 11682, Direction: "debit", AccountKind: "card", AccountLast4: "4250", Counterparty: "*bdpg@hdfcbank"}},
		{"card upi, full", "VM-HDFCBK-S", "Txn Rs.800.00\nOn HDFC Bank Card 4250\nAt *4580@hdfcb\nby UPI 533912345678\nOn 03-12\nNot You?\nCall 18002586161/SMS BLOCK CC 4250 to 7308080808",
			capture.Parsed{AmountPaise: 80000, Direction: "debit", AccountKind: "card", AccountLast4: "4250", Counterparty: "*4580@hdfcb", Reference: "533912345678"}},
		{"card upi, one line", "AD-HDFCBK", "Txn Rs.1,250.00 On HDFC Bank Card XX4250 At swiggy@icici by UPI 533900001111 On 04-12 Not You? Call 18002586161",
			capture.Parsed{AmountPaise: 125000, Direction: "debit", AccountKind: "card", AccountLast4: "4250", Counterparty: "swiggy@icici", Reference: "533900001111"}},
		{"card spend, from", "VM-HDFCBK", "Spent Rs.1,299.00 From HDFC Bank Card x4417 At AMAZON PAY INDIA On 2026-12-02:13:05:11\nNot You? Call 18002586161",
			capture.Parsed{AmountPaise: 129900, Direction: "debit", AccountKind: "card", AccountLast4: "4417", Counterparty: "AMAZON PAY INDIA"}},
		{"mandate", "VM-HDFCBK-S", "PAYMENT ALERT!\nINR 5000.00 deducted from HDFC Bank A/C No 9270 towards NJ INDIA INVEST PVT LTD UMRN: HDFCXX5088",
			capture.Parsed{AmountPaise: 500000, Direction: "debit", AccountKind: "bank", AccountLast4: "9270", Counterparty: "NJ INDIA INVEST PVT LTD"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got, ok := MatchAny(ts, tc.sender, tc.text)
			if !ok {
				t.Fatal("no template matched")
			}
			if got != tc.want {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
	if _, _, ok := MatchAny(ts, "VM-ICICIB", "Txn Rs.116.82\nOn HDFC Bank Card 4250\nAt *bdpg@hdfcbank"); ok {
		t.Fatal("a seed matched another bank's sender")
	}
}

func TestNotice(t *testing.T) {
	for text, want := range map[string]bool{
		"Dear Client, Your 1 SIP transaction(s) of Rs. 5000 has been processed on 25.11.26. Pls refer email for details. NJ":                       true,
		"Dear Kairav, we've successfully initiated your airline refund of Rs.3516.0 for booking ID: XX2614 in your source account on 27-Nov-2026.": true,
		"Your refund of Rs 499 will be credited to your source account in 5-7 days":                                                                true,
		"Rs.499.00 credited to HDFC Bank A/c XX7781 on 02-12-26 from VPA refunds.zepto@ybl (UPI 433500008888)":                                     false,
		"Sent Rs.450.00\nFrom HDFC Bank A/C *2210\nTo ZEPTO\nOn 02/12/26\nRef 403011111111":                                                        false,
		"Rs 5000 debited from A/c XX1234 for SIP to ICICI PRU MF on 05-12-26":                                                                      false,
	} {
		if got := Notice(text); got != want {
			t.Errorf("Notice(%q) = %v", text, got)
		}
	}
}
