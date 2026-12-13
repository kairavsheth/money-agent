package medical

import (
	"testing"
	"time"
)

// Synthetic, realistically shaped insurer and TPA messages (redacted as the backend sees them).
func TestRead(t *testing.T) {
	sent := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name, from, text string
		ok               bool
		want             Notice
	}{
		{"registered sms", "VM-STARHL", "Dear Customer, your reimbursement claim intimation is registered. Claim No: CLI/2026/481122 for patient Ramesh Shah at Sunrise Multispeciality Hospital. Claimed amount Rs.48,500.00 -Star Health",
			true, Notice{Ref: "CLI2026481122", Event: EvFiled, Insurer: "Star Health", Patient: "Ramesh Shah", Hospital: "Sunrise Multispeciality Hospital", Reimbursement: true, ClaimedPaise: 4850000}},
		{"query email", "claims@mediassist.in", "Claim query: Claim ID XX4471 - additional documents required: original discharge summary and pharmacy bills. Please submit within 15 days.",
			true, Notice{Ref: "XX4471", Event: EvQuery, Insurer: "Medi Assist"}},
		{"approved", "AD-HDFCER", "Your claim no. RR-HEA-55190 has been approved for Rs 41,200. Amount will be credited to your registered bank account. HDFC ERGO Health",
			true, Notice{Ref: "RRHEA55190", Event: EvApproved, Insurer: "HDFC ERGO", ApprovedPaise: 4120000}},
		{"settled", "noreply@nivabupa.com", "Claim settlement: Claim number XX8812 settled. Rs. 39,750 paid via NEFT UTR XX3321 on 18-11-2026. Niva Bupa Health Insurance",
			true, Notice{Ref: "XX8812", Event: EvSettled, Insurer: "Niva Bupa", SettledPaise: 3975000}},
		{"rejected", "TPA-FHPL", "Claim 7731-22 for patient Asha Shah has been repudiated as the condition is excluded under the policy. FHPL",
			true, Notice{Ref: "773122", Event: EvRejected, Insurer: "FHPL", Patient: "Asha Shah"}},
		{"cashless preauth", "VK-ICICIL", "Pre-auth request AL 99821 for cashless hospitalisation at City Care Hospital approved for Rs 1,00,000. ICICI Lombard",
			true, Notice{Ref: "99821", Event: EvApproved, Insurer: "ICICI Lombard", Hospital: "City Care Hospital", Cashless: true, ApprovedPaise: 10000000}},
		{"motor claim", "VM-TATAAI", "Your motor claim no MC-123456 for vehicle MH01AB1234 is registered. Tata AIG", false, Notice{}},
		{"promo", "VM-SHOPPY", "Claim your cashback of Rs 500 now! Health week offers", false, Notice{}},
		{"no number", "VM-STARHL", "Thank you for choosing Star Health. Your policy is active.", false, Notice{}},
	}
	for _, c := range cases {
		n, ok := Read(c.from, c.text, sent)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v (%+v)", c.name, ok, c.ok, n)
			continue
		}
		if !ok {
			continue
		}
		c.want.On = sent
		if n != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, n, c.want)
		}
	}
}

func TestHospitalPayment(t *testing.T) {
	for s, want := range map[string]bool{
		"UPI/SUNRISE MULTISPECIALITY HOSPITAL/Payment": true,
		"POS Metropolis Healthcare Ltd":                true,
		"UPI/NEIGHBOURHOOD CHEMIST":                    false,
		"Swiggy order":                                 false,
	} {
		if HospitalPayment(s) != want {
			t.Errorf("%q: want %v", s, want)
		}
	}
}
