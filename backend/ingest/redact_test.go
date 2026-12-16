package ingest

import (
	"strings"
	"testing"
)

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
		"Payment is due on 20-12-2026. Ref 12-34-5678":        "Payment is due on 20-12-2026. Ref XX5678",
	}
	for in, want := range cases {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestRedactNumbersKeepsBalances(t *testing.T) {
	in := "ISIN INE154A01025 INE0LXG01040 A/c 50100123456789 Card 4111 1111 1111 4417 OTP is 482910\nOpening Balance 50,000.00 Closing Bal: 1,28,300.50 on 20-12-2026 To Date: 2026-06-27"
	got := RedactNumbers(in)
	for _, want := range []string{"XX6789", "XX4417", "[OTP]", "Opening Balance 50,000.00", "Closing Bal: 1,28,300.50", "20-12-2026", "2026-06-27", "INE154A01025", "INE0LXG01040"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, gone := range []string{"50100123456789", "4111 1111", "482910"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q left in %q", gone, got)
		}
	}
}
