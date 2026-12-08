package found

import (
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	sent := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name, from, text                 string
		what, kind, key, ref, due, recur string
		paise                            int64
		none                             bool
	}{
		{name: "tata power email", from: "Tata Power <billing@tatapower.com>",
			text: "Your electricity bill for December\nConsumer No: XX4417\nBill Amount: Rs. 2,340.00\nDue Date: 12/12/2026",
			what: "bill", kind: "electricity", key: "tata_power", ref: "4417", due: "2026-12-12", paise: 234000},
		{name: "bescom sms dashes", from: "VM-BESCOM",
			text: "Dear Customer, bill of Rs 1,820 for A/c XX2210 is due on 15-12-2026. Pay via BBPS.",
			what: "bill", kind: "electricity", key: "bescom", ref: "2210", due: "2026-12-15", paise: 182000},
		{name: "mgl sms", from: "AD-MGLTD",
			text: "Mahanagar Gas: Amount due Rs.640 for BP No 1234567 pay by 20 Dec 2026",
			what: "bill", kind: "gas", key: "mgl", ref: "4567", due: "2026-12-20", paise: 64000},
		{name: "act broadband", from: "ACT Fibernet <noreply@actcorp.in>",
			text: "Your ACT Fibernet invoice is ready. Total Amount Due: ₹1,179. Due on Dec 10, 2026",
			what: "bill", kind: "broadband", key: "act_fibernet", due: "2026-12-10", paise: 117900},
		{name: "society maintenance via mygate", from: "MyGate <noreply@mygate.com>",
			text: "Maintenance bill for Flat A-1203 generated. Amount payable Rs 4,500 before 05/12/2026",
			what: "bill", kind: "maintenance", key: "mygate", ref: "1203", due: "2026-12-05", paise: 450000},
		{name: "unknown electricity biller", from: "billing@somepower.in",
			text: "Your electricity bill of Rs 900 is due on 18/12/2026",
			what: "bill", kind: "electricity", key: "electricity:somepower", due: "2026-12-18", paise: 90000},
		{name: "lic premium", from: "LIC of India <noreply@licindia.com>",
			text: "Premium due for Policy No XX5521. Premium Amount Rs 12,450 due date 15-Jan-2027. Pay before lapse.",
			what: "deadline", kind: "insurance_premium", key: "insurance_premium:lic", ref: "5521", due: "2027-01-15", recur: "yearly", paise: 1245000},
		{name: "car insurance renewal", from: "ICICI Lombard <care@icicilombard.com>",
			text: "Your private car policy XX8812 expires on 09/01/2027. Renew now.",
			what: "deadline", kind: "vehicle_insurance", key: "vehicle_insurance:icici_lombard", ref: "8812", due: "2027-01-09", recur: "yearly"},
		{name: "health policy renewal", from: "Star Health <noreply@starhealth.in>",
			text: "Your health insurance policy is due for renewal on 22 Feb 2027. Renewal premium Rs 18,000",
			what: "deadline", kind: "insurance_renewal", key: "insurance_renewal:star_health", due: "2027-02-22", recur: "yearly", paise: 1800000},
		{name: "fd maturity", from: "HDFC Bank <alerts@hdfcbank.net>",
			text: "Your Fixed Deposit XX3301 will mature on 03/03/2027. Maturity amount Rs 1,05,000.",
			what: "deadline", kind: "fd_maturity", key: "fd_maturity:hdfcbank", ref: "3301", due: "2027-03-03", recur: "none", paise: 10500000},
		{name: "property tax", from: "MCGM <ptax@mcgm.gov.in>",
			text: "Property tax for 2026-27 of Rs 8,200 is due. Last date for payment 31/12/2026.",
			what: "deadline", kind: "property_tax", key: "property_tax:mcgm", due: "2026-12-31", recur: "yearly", paise: 820000},
		{name: "school fees", from: "accounts@dpsschool.edu.in",
			text: "Term fees of Rs 45,000 for Q4. Last date 10.01.2027",
			what: "deadline", kind: "fee", key: "fee:dpsschool", due: "2027-01-10", recur: "none", paise: 4500000},
		{name: "sip upcoming", from: "JM-CAMSMF",
			text: "Your SIP of Rs 5,000 in Folio XX7781 will be debited on 07-12-2026.",
			what: "deadline", kind: "sip", key: "sip:camsmf", ref: "7781", due: "2026-12-07", recur: "monthly", paise: 500000},
		{name: "puc", from: "VK-PARIVH",
			text: "PUC certificate for vehicle MH01XX1234 is valid till 14/12/2026. Renew before expiry.",
			what: "deadline", kind: "puc", key: "puc:parivh", due: "2026-12-14", recur: "none"},
		{name: "credit card due is cardstmt's", from: "HDFC Bank",
			text: "Credit card XX4417 statement: Total amount due Rs 12,000, min due Rs 600, due date 15/12/2026", none: true},
		{name: "payment receipt", from: "Tata Power",
			text: "Thank you for your payment of Rs 2,340 towards your electricity bill", none: true},
		{name: "sip processed", from: "JM-CAMSMF",
			text: "Your SIP of Rs 5,000 has been processed on 07-12-2026. Units allotted.", none: true},
		{name: "plain promo", from: "Airtel", text: "Get 5G now at Rs 299", none: true},
	}
	for _, c := range cases {
		n, ok := Read(c.from, c.text, sent)
		if c.none {
			if ok {
				t.Errorf("%s: read %+v", c.name, n)
			}
			continue
		}
		if !ok {
			t.Errorf("%s: not read", c.name)
			continue
		}
		due := ""
		if n.DueOn != nil {
			due = n.DueOn.Format("2006-01-02")
		}
		if n.What != c.what || n.Kind != c.kind || n.Key != c.key || n.AccountRef != c.ref || due != c.due || n.AmountPaise != c.paise ||
			(c.recur != "" && n.Recurrence != c.recur) {
			t.Errorf("%s: got %s %s %s ref=%q due=%s %d %s (%s)", c.name, n.What, n.Kind, n.Key, n.AccountRef, due, n.AmountPaise, n.Recurrence, n.Label)
		}
	}
}

func TestParseDate(t *testing.T) {
	for in, want := range map[string]string{
		"12/12/2026": "2026-12-12", "5-1-27": "2027-01-05", "15 Jan 2027": "2027-01-15", "15-Jan-2027": "2027-01-15",
		"Dec 10, 2026": "2026-12-10", "2026-12-31": "2026-12-31", "3rd March 2027": "2027-03-03", "31/02/2027": "",
	} {
		got := ""
		if d, ok := ParseDate(in); ok {
			got = d.Format("2006-01-02")
		}
		if got != want {
			t.Errorf("ParseDate(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPaidBiller(t *testing.T) {
	if k, _, kind, ok := PaidBiller("UPI/BESCOM BILLPAY/bescom@axis"); !ok || k != "bescom" || kind != "electricity" {
		t.Fatalf("bescom: %s %v", k, ok)
	}
	if _, _, _, ok := PaidBiller("Electricity bill paid"); ok {
		t.Fatal("generic words matched a biller")
	}
}
