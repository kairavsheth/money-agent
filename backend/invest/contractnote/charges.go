package contractnote

import "strings"

// Charge-label normalization: brokers print the same levies under many names; the normalized kind
// keeps the breakdown comparable across brokers. The raw label is always preserved on Charge.Name.

// ChargeKind normalizes a printed charge label to a stable kind: brokerage, stt, stampDuty,
// gstIgst, gstCgst, gstSgst, gstUtgst, exchangeTxn, sebi, ipft, clearing, demat or other.
//
// Order matters for two reasons. A GST label enumerates what GST is charged on ("IGST (18% on
// Brokerage, ... SEBI turnover fees and IPFT charges)"), so it contains "brokerage", "sebi" and
// "ipft" as substrings; it always contains "gst" (or is "UTT") and no non-GST charge does, so GST
// is tested first. And NJ wraps every levy as "Taxable Value Of Supply (X)", whose "Sebitoc" and
// "Ipftoc" qualifiers both contain "toc", so the more specific sebi and ipft are tested before the
// exchange "toc" catch-all.
func ChargeKind(name string) string {
	l := strings.ToLower(name)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(l, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("igst", "integrated gst"):
		return "gstIgst"
	case has("cgst", "central gst"):
		return "gstCgst"
	case has("sgst", "state gst"):
		return "gstSgst"
	case has("utgst", "utt", "union territory"):
		return "gstUtgst"
	case has("gst"):
		return "gstIgst"
	case has("stt", "securities transaction"):
		return "stt"
	case has("stamp"):
		return "stampDuty"
	case has("demat", "dp charge", "dp chgs"):
		return "demat"
	case has("sebi"):
		return "sebi"
	case has("ipft", "ipf ", "(ipf"):
		return "ipft"
	case has("clearing"):
		return "clearing"
	case has("exchange transaction", "transaction charge", "turnover charge", "toc"):
		return "exchangeTxn"
	case has("brokerage"):
		return "brokerage"
	}
	return "other"
}

// isTotalLabel reports whether a label is a total, not a levy; it must not become a charge row.
// The pay-in/pay-out obligation is the net trade value and the net amount is kept as the note's
// NetObligation.
func isTotalLabel(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "pay in") && strings.Contains(l, "obligation") ||
		strings.Contains(l, "pay in/pay out") ||
		strings.Contains(l, "net amount receivable") ||
		strings.Contains(l, "net amount payable") ||
		// NJ prints per-line "Taxable Value Of Supply (X)" charges and then a
		// "Total Taxable Value Of Supply (3)" that sums them; exclude the sum.
		strings.Contains(l, "total taxable value of supply")
}

// isObligationLabel is the pay-in/pay-out obligation line (the net trade value before levies),
// kept for the reconciliation check but not emitted as a charge.
func isObligationLabel(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "pay in") && strings.Contains(l, "obligation") || strings.Contains(l, "pay in/pay out")
}

// isNetLabel is the label carrying the net receivable/(payable) figure.
func isNetLabel(name string) bool {
	l := strings.ToLower(name)
	return strings.Contains(l, "net amount receivable") || strings.Contains(l, "net amount payable")
}

// newCharge builds a charge with the per-kind defaults for deductibility and splitting.
func newCharge(name string, paise int64) Charge {
	kind := ChargeKind(name)
	return Charge{
		Kind:       kind,
		Name:       name,
		Paise:      paise,
		Deductible: chargeDeductibleDefault(kind),
		Split:      chargeSplitDefault(kind),
	}
}

// chargeDeductibleDefault: every charge is deductible from capital gains except STT, which the tax
// law never allows as a deduction.
func chargeDeductibleDefault(kind string) bool { return kind != "stt" }

// chargeSplitDefault is the default way a charge is spread across a note's scrips: brokerage
// evenly per scrip, every other charge proportionally to trade value.
func chargeSplitDefault(kind string) string {
	if kind == "brokerage" {
		return SplitEvenly
	}
	return SplitProportional
}
