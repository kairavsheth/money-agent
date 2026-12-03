package contractnote

import "testing"

func TestChargeKinds(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		// Across brokers.
		{"Brokerage", "brokerage"},
		{"Taxable value of Supply (Brokerage) (₹)", "brokerage"},
		{"Securities Transaction Tax", "stt"},
		{"STT", "stt"},
		{"Stamp Duty", "stampDuty"},
		{"Integrated GST", "gstIgst"},
		{"IGST", "gstIgst"},
		{"Central GST", "gstCgst"},
		{"State GST", "gstSgst"},
		{"UTGST", "gstUtgst"},
		{"Exchange Transaction Charges", "exchangeTxn"},
		{"SEBI Turnover Fees", "sebi"},
		{"Clearing Charges", "clearing"},
		{"Other Charges", "other"},
		// NJ wraps each levy as "Taxable Value Of Supply (X)"; the qualifier decides the kind, and
		// Sebitoc/Ipftoc must not be read as "toc".
		{"Taxable Value Of Supply (Demat Chgs)", "demat"},
		{"Taxable Value Of Supply (Toc Nse Exchange)", "exchangeTxn"},
		{"Taxable Value Of Supply (Brokerage)", "brokerage"},
		{"Taxable Value Of Supply (Ipftoc)", "ipft"},
		{"Taxable Value Of Supply (Sebitoc)", "sebi"},
		{"Taxable Value Of Supply (Rounding1)", "other"},
		{"IGST* RATE:18% AMOUNT (RS.)", "gstIgst"},
		{"Securities Transactions Tax (Rs.)", "stt"},
		// Groww's IPFT and UTT.
		{"IPFT Charges", "ipft"},
		{"UTT", "gstUtgst"},
		// A GST label names what it is charged on, yet stays GST.
		{"IGST (18% on Brokerage, SEBI turnover fees and IPFT charges)", "gstIgst"},
	} {
		if got := ChargeKind(c.name); got != c.want {
			t.Errorf("ChargeKind(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTotalsAreNotCharges(t *testing.T) {
	for _, c := range []struct {
		name string
		got  bool
		want bool
	}{
		{"total PAY IN / PAY OUT OBLIGATION", isTotalLabel("PAY IN / PAY OUT OBLIGATION"), true},
		{"total net amount", isTotalLabel("Net amount Receivable by Client / (Payable by Client)"), true},
		{"total taxable value", isTotalLabel("Total Taxable Value Of Supply (3)"), true},
		{"obligation", isObligationLabel("Pay In/Pay Out Obligation"), true},
		{"net is not obligation", isObligationLabel("Net Amount Receivable/Payable By Client"), false},
		{"net label", isNetLabel("Net amount receivable/(payable) by client (₹)"), true},
		{"brokerage is no total", isTotalLabel("Brokerage"), false},
	} {
		if c.got != c.want {
			t.Errorf("%s: got %v", c.name, c.got)
		}
	}
}

func TestChargeDefaults(t *testing.T) {
	if chargeDeductibleDefault("stt") || !chargeDeductibleDefault("brokerage") || !chargeDeductibleDefault("gstIgst") {
		t.Error("only STT is non-deductible by default")
	}
	if chargeSplitDefault("brokerage") != SplitEvenly || chargeSplitDefault("stt") != SplitProportional {
		t.Error("brokerage splits evenly, the rest proportionally")
	}
}
