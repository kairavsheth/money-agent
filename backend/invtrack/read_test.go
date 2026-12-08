package invtrack

import (
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	sent := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name, from, text string
		kind, nm, folio  string
		acct             string
		paise, gross     int64
		tds              int64
		date, record     string
		dom, shares      int
		per              string
		none             bool
	}{
		{name: "sip paid mail", from: "donotreply@camsonline.com",
			text: "SIP Purchase Confirmation\nDear Investor, your SIP instalment of Rs. 5,000.00 in Axis Bluechip Fund - Direct Growth (Folio 9123456/78) has been processed on 05-12-2026 at NAV 52.1234. Units allotted: 95.926.",
			kind: SIPPaid, nm: "Axis Bluechip Fund - Direct Growth", folio: "3456", paise: 500000, date: "2026-12-05", dom: 5},
		{name: "sip paid sms", from: "VM-PPFASM",
			text: "Your SIP of Rs.5000 in Parag Parikh Flexi Cap Fund Direct Growth Folio No. XX4521 for 10-Dec-2026 has been processed successfully. -PPFAS MF",
			kind: SIPPaid, nm: "Parag Parikh Flexi Cap Fund Direct Growth", folio: "4521", paise: 500000, date: "2026-12-10", dom: 10},
		{name: "sip failed", from: "AX-AXISMF",
			text: "SIP instalment of Rs 5,000 in Axis Bluechip Fund - Direct Growth for 05-12-2026 could not be processed due to insufficient funds in your bank a/c XX2210. -Axis MF",
			kind: SIPFailed, nm: "Axis Bluechip Fund - Direct Growth", acct: "2210", paise: 500000, date: "2026-12-05", dom: 5},
		{name: "sip registered", from: "service@hdfcfund.com",
			text: "Your SIP registration in HDFC Flexi Cap Fund - Direct Plan for Rs 10,000 on 7th of every month is successful. First instalment date: 07-01-2027.",
			kind: SIPRegistered, nm: "HDFC Flexi Cap Fund - Direct Plan", paise: 1000000, date: "2027-01-07", dom: 7},
		{name: "sip cancelled", from: "AX-AXISMF",
			text: "Your SIP in Axis Bluechip Fund (Folio 9123456) has been cancelled as requested. -Axis MF",
			kind: SIPStopped, nm: "Axis Bluechip Fund", folio: "3456"},
		{name: "sip upcoming", from: "JM-CAMSMF",
			text: "Your SIP of Rs 5,000 in Folio XX7781 will be debited on 07-12-2026.",
			kind: SIPUpcoming, folio: "7781", paise: 500000, date: "2026-12-07", dom: 7},
		{name: "sip marketing", from: "VM-GROWW", text: "Start a SIP of just Rs 500 in top funds today! Invest now.", none: true},
		{name: "bank product sip word only", from: "AX-HDFCBK", text: "Rs 5000 debited from A/c XX2210 on 05-12-26 to NACH BSE LIMITED", none: true},

		{name: "dividend registrar mail", from: "einward.ris@kfintech.com",
			text: "Dividend Payment Intimation\nCompany: INFOSYS LIMITED\nFolio/DP ID: IN30XXXX1234\nGross Dividend: 1,370.00\nTDS: 137.00\nNet Amount: 1,233.00\nThe net dividend has been credited to your bank account ending 2210 on 28-10-2026.",
			kind: DividendPaid, nm: "INFOSYS LIMITED", acct: "2210", paise: 123300, gross: 137000, tds: 13700, date: "2026-10-28"},
		{name: "dividend credit sms", from: "AX-HDFCBK",
			text: "Rs 850.00 credited to A/c XX2210 on 12-11-2026 by ACH CR ITC LIMITED DIVIDEND. Avl bal not shown.",
			kind: DividendPaid, nm: "ITC LIMITED", acct: "2210", paise: 85000, gross: 85000, date: "2026-11-12"},
		{name: "dividend declared", from: "investors@tcs.example",
			text: "Tata Consultancy Services Limited has declared an interim dividend of Rs 11 per equity share. Record date: 17-01-2027. The dividend will be paid on 05-02-2027.",
			kind: DividendDeclared, nm: "Tata Consultancy Services Limited", per: "11", record: "2027-01-17", date: "2027-02-05"},
		{name: "dividend no company", from: "AX-HDFCBK", text: "Dividend credited Rs 100", none: true},

		{name: "ipo blocked", from: "AX-HDFCBK",
			text: "UPI mandate of Rs 14,980 for Sunrise Foods Limited IPO has been successfully created. Amount blocked in A/c XX2210 till 12-12-2026.",
			kind: IPOApplied, nm: "Sunrise Foods", acct: "2210", paise: 1498000, date: "2026-12-12"},
		{name: "ipo bid placed", from: "no-reply@zerodha.com",
			text: "Your bid for the IPO of Sunrise Foods Ltd for Rs 14,980.00 has been placed successfully on 03-12-2026.",
			kind: IPOApplied, nm: "Sunrise Foods", paise: 1498000, date: "2026-12-03"},
		{name: "ipo allotted", from: "ipo@kfintech.com",
			text: "Allotment status for IPO of Sunrise Foods Limited: You have been allotted 35 equity shares. Amount Rs 14,980.00 will be debited from your account.",
			kind: IPOAllotted, nm: "Sunrise Foods", shares: 35, paise: 1498000},
		{name: "ipo not allotted", from: "ipo@linkintime.co.in",
			text: "Dear Investor, you have not been allotted shares in the IPO of Bright Cables Limited. The blocked amount will be released.",
			kind: IPONotAllotted, nm: "Bright Cables"},
		{name: "ipo released", from: "AX-HDFCBK",
			text: "UPI mandate for Bright Cables Limited IPO revoked. Rs 15,000 unblocked in A/c XX2210 on 10-12-2026.",
			kind: IPOReleased, nm: "Bright Cables", acct: "2210", paise: 1500000, date: "2026-12-10"},
		{name: "ipo marketing", from: "VM-UPSTOX", text: "Upcoming IPO of Sunrise Foods opens tomorrow. Apply now!", none: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, ok := Read(c.from, c.text, sent)
			if c.none {
				if ok {
					t.Fatalf("want nothing, got %+v", n)
				}
				return
			}
			if !ok {
				t.Fatalf("no notice")
			}
			if n.Kind != c.kind {
				t.Errorf("kind %q, want %q", n.Kind, c.kind)
			}
			if c.nm != "" && Key(n.Name) != Key(c.nm) {
				t.Errorf("name %q, want %q", n.Name, c.nm)
			}
			if n.FolioRef != c.folio {
				t.Errorf("folio %q, want %q", n.FolioRef, c.folio)
			}
			if c.acct != "" && n.AccountRef != c.acct {
				t.Errorf("acct %q, want %q", n.AccountRef, c.acct)
			}
			if n.Paise != c.paise {
				t.Errorf("paise %d, want %d", n.Paise, c.paise)
			}
			if c.gross != 0 && n.GrossPaise != c.gross {
				t.Errorf("gross %d, want %d", n.GrossPaise, c.gross)
			}
			if n.TDSPaise != c.tds {
				t.Errorf("tds %d, want %d", n.TDSPaise, c.tds)
			}
			if c.date != "" && (n.Date == nil || n.Date.Format("2006-01-02") != c.date) {
				t.Errorf("date %v, want %s", n.Date, c.date)
			}
			if c.record != "" && (n.RecordDate == nil || n.RecordDate.Format("2006-01-02") != c.record) {
				t.Errorf("record %v, want %s", n.RecordDate, c.record)
			}
			if c.dom != 0 && n.DayOfMonth != c.dom {
				t.Errorf("day %d, want %d", n.DayOfMonth, c.dom)
			}
			if n.Shares != c.shares {
				t.Errorf("shares %d, want %d", n.Shares, c.shares)
			}
			if n.PerShare != c.per {
				t.Errorf("per share %q, want %q", n.PerShare, c.per)
			}
		})
	}
}

func TestKey(t *testing.T) {
	if Key("INFOSYS LIMITED") != Key("Infosys Ltd.") || Key("Infosys Ltd") != "infosys" {
		t.Fatal(Key("INFOSYS LIMITED"), Key("Infosys Ltd."))
	}
}
