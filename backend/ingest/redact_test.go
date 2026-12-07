package ingest

import "testing"

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"UPI/402912345678/Swiggy/swiggy@icici":                "UPI/XX5678/Swiggy/swiggy@icici",
		"Card 4111 1111 1111 4417 used at AMAZON":             "Card XX4417 used at AMAZON",
		"A/c XXXXXX2210 debited Rs 500. Avl Bal Rs 12,345.67": "A/c XX2210 debited Rs 500. [BALANCE]",
		"Your OTP is 482913. Do not share":                    "Your OTP is [OTP]. Do not share",
		"OTP for txn of Rs 500 is 9921. Valid 5 mins":         "OTP for txn of Rs 500 is [OTP]. Valid 5 mins",
		"NEFT-HDFC0000123-ACME PAYROLL":                       "NEFT-HDFC0000123-ACME PAYROLL",
		"Available balance: INR 1,00,000.00":                  "[BALANCE]",
		"acct **1234 credited":                                "acct XX1234 credited",
		"Amount 1234.50 at shop":                              "Amount 1234.50 at shop",
		"Bill due on 12-12-2026 for CA 1234-5678-9012":        "Bill due on 12-12-2026 for CA XX9012",
		"Pay by 2026-01-05":                                   "Pay by 2026-01-05",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}
