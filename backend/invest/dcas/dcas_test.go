package dcas

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

const nsdlText = `
                         NSDL
              National Securities Depository Limited
         Consolidated Account Statement
 Statement for the period from 01-Nov-2026 to 30-Nov-2026
 Name : ASHA TESTER
 PAN : ABCDE1234F

 NSDL Demat Account
 DP Id : IN300123   Client Id : 12345678
 DP Name : TESTBROKER SECURITIES LIMITED
 ISIN          ISIN Description                        Balance   Price   Value
 INE000Z01017  TEST ALPHA INDUSTRIES LIMITED           1,250     500.00  6,25,000.00
 INF000Z01AB1  TEST BETA GOLD EXCHANGE TRADED          12.500    55.00   687.50
               FUND - GROWTH PLAN
 Sub Total                                                               6,25,687.50

 CDSL Demat Account
 BO ID : 1208 1600 12345678
 DP Name : ZERODHA BROKING LIMITED
 INE000Z01025  TEST GAMMA LTD    40   100.00   4,000.00
 Total                                         4,000.00

 Mutual Fund Folios
 Folio No : 1234567/89   PAN: ABCDE1234F
 INF000Z01CD9  TEST FUND - DIRECT GROWTH   100.000   25.00   2,500.00
`

func TestNSDL(t *testing.T) {
	st, err := Parse([]byte(nsdlText))
	if err != nil {
		t.Fatal(err)
	}
	if st.Depository != "NSDL" || st.PAN != "ABCDE1234F" || st.InvestorName != "ASHA TESTER" {
		t.Fatalf("header: %+v", st)
	}
	if !st.AsOf.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) || !st.PeriodFrom.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("dates: %v %v", st.PeriodFrom, st.AsOf)
	}
	if len(st.Accounts) != 2 {
		t.Fatalf("accounts: %+v", st.Accounts)
	}
	a := st.Accounts[0]
	if a.Depository != "NSDL" || a.DPID != "IN300123" || a.ClientID != "12345678" || a.BOID != "IN30012312345678" ||
		a.DPName != "TESTBROKER SECURITIES LIMITED" || a.Last4() != "5678" {
		t.Fatalf("acct0: %+v", a)
	}
	if len(a.Holdings) != 2 {
		t.Fatalf("holdings: %+v", a.Holdings)
	}
	if h := a.Holdings[0]; h.ISIN != "INE000Z01017" || h.Name != "TEST ALPHA INDUSTRIES LIMITED" || h.Qty != "1250" || h.ValuePaise != 62500000 {
		t.Fatalf("h0: %+v", h)
	}
	if h := a.Holdings[1]; h.ISIN != "INF000Z01AB1" || h.Name != "TEST BETA GOLD EXCHANGE TRADED FUND - GROWTH PLAN" || h.Qty != "12.5" || h.ValuePaise != 68750 {
		t.Fatalf("h1: %+v", h)
	}
	c := st.Accounts[1]
	if c.Depository != "CDSL" || c.DPID != "12081600" || c.ClientID != "12345678" || c.BOID != "1208160012345678" || c.DPName != "ZERODHA BROKING LIMITED" {
		t.Fatalf("acct1: %+v", c)
	}
	if len(c.Holdings) != 1 || c.Holdings[0].ISIN != "INE000Z01025" || c.Holdings[0].Qty != "40" || c.Holdings[0].ValuePaise != 400000 {
		t.Fatalf("cdsl holdings: %+v", c.Holdings)
	}
}

// A CDSL "_TXN" statement lists each ISIN in its transaction part too: those rows are not holdings
// (prod 2026-12-16: summing them gave HDFC Bank 6,76,262 units).
func TestCDSLTransactionPartIgnored(t *testing.T) {
	txt := `
 CDSL
 Central Depository Services (India) Limited
 CONSOLIDATED ACCOUNT STATEMENT (CAS) FOR THE PERIOD FROM 01-10-2026 TO 31-10-2026
 PAN : ABCDE1234F

 STATEMENT OF TRANSACTIONS FOR THE PERIOD FROM 01-10-2026 TO 31-10-2026
 BO ID : 1208 1600 12345678
 DP Name : ZERODHA BROKING LIMITED
 INE040A01034  HDFC BANK LTD
 Opening Balance                                     20
 08-10-2026  676242  BY CDSL SETTLEMENT     10        30
 09-10-2026  INE040A01034  711057 TO CDSL   10        20
 Closing Balance                                     20

 HOLDING STATEMENT AS ON 31-10-2026
 BO ID : 1208 1600 12345678
 INE040A01034  HDFC BANK LTD   20   0   0   20   1,650.00   33,000.00
 Total                                                    33,000.00
`
	st, err := Parse([]byte(txt))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Accounts) != 1 || len(st.Accounts[0].Holdings) != 1 {
		t.Fatalf("accounts: %+v", st.Accounts)
	}
	if h := st.Accounts[0].Holdings[0]; h.ISIN != "INE040A01034" || h.Qty != "20" || h.ValuePaise != 3300000 {
		t.Fatalf("holding: %+v", h)
	}
}

func TestCDSLEmptyAccount(t *testing.T) {
	txt := `
 CDSL
 Central Depository Services (India) Limited
 Statement for the period 01-11-2026 to 30-11-2026
 BO ID : 1208160099999999
 DP Name : TESTBROKER SECURITIES LIMITED
 No holdings
`
	st, err := Parse([]byte(txt))
	if err != nil {
		t.Fatal(err)
	}
	if st.Depository != "CDSL" || len(st.Accounts) != 1 || len(st.Accounts[0].Holdings) != 0 {
		t.Fatalf("%+v", st)
	}
	if st.Accounts[0].ClientID != "99999999" || st.Accounts[0].DPName != "TESTBROKER SECURITIES LIMITED" {
		t.Fatalf("%+v", st.Accounts[0])
	}
	if st.PAN != "" {
		t.Fatalf("pan %q", st.PAN)
	}
}

func TestNotDepositoryCAS(t *testing.T) {
	txt := `
 CAMS Consolidated Account Statement
 For the period 01-Nov-2026 to 30-Nov-2026
 Folio No: 1234567 / 89
 TEST FUND - DIRECT GROWTH  ISIN: INF000Z01CD9
 Closing Unit Balance: 100.000
`
	if _, err := Parse([]byte(txt)); !errors.Is(err, ErrNotDepositoryCAS) {
		t.Fatalf("got %v", err)
	}
	if _, err := Parse([]byte("hello world")); !errors.Is(err, ErrNotDepositoryCAS) {
		t.Fatalf("got %v", err)
	}
}

func TestDuplicateISIN(t *testing.T) {
	txt := `NSDL
 as on 30-Nov-2026
 DP ID:IN300123 Client ID:12345678
 INE000Z01017 TEST ALPHA LTD (FREE)  100  10.00  1,000.00
 INE000Z01017 TEST ALPHA LTD (PLEDGED)  50  10.00  500.00
`
	st, err := Parse([]byte(txt))
	if err != nil {
		t.Fatal(err)
	}
	hs := st.Accounts[0].Holdings
	if len(hs) != 1 || hs[0].Qty != "150" || hs[0].ValuePaise != 150000 {
		t.Fatalf("%+v", hs)
	}
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "INE000Z01017") {
		t.Fatalf("warnings %v", st.Warnings)
	}
}

func TestDates(t *testing.T) {
	want := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	for _, d := range []string{
		"for the period from 01-Nov-2026 to 30-Nov-2026",
		"Statement for the period 01-11-2026 to 30-11-2026",
		"as on 30-Nov-2026",
		"As on 30/11/2026",
		"As on 30 Nov 2026",
		"Period: 01/11/2026 to 30/11/2026",
	} {
		st, err := Parse([]byte("NSDL\n" + d + "\nDP Id : IN300123  Client Id : 12345678\nNil holding\n"))
		if err != nil {
			t.Fatalf("%q: %v", d, err)
		}
		if !st.AsOf.Equal(want) {
			t.Fatalf("%q: %v", d, st.AsOf)
		}
	}
	if _, err := Parse([]byte("NSDL\nDP Id : IN300123  Client Id : 12345678\n")); err == nil || errors.Is(err, ErrNotDepositoryCAS) {
		t.Fatalf("want plain date error, got %v", err)
	}
}

func TestRead(t *testing.T) {
	st, pw, err := Read(context.Background(), []byte(nsdlText), nil, statement.PDFTools{})
	if err != nil || pw != "" || len(st.Accounts) != 2 {
		t.Fatalf("%v %q %+v", err, pw, st)
	}
}

func TestFractionalShareQtyRejected(t *testing.T) {
	txt := `NSDL
 as on 31-Oct-2026
 DP ID:IN300123 Client ID:12345678
 INE000Z01017 TEST ALPHA LTD  1431.2  1.00  1,431.20
 INE000Z01025 TEST GAMMA LTD  40  100.00  4,000.00
`
	st, err := Parse([]byte(txt))
	if err != nil {
		t.Fatal(err)
	}
	hs := st.Accounts[0].Holdings
	if len(hs) != 1 || hs[0].ISIN != "INE000Z01025" {
		t.Fatalf("a fractional share quantity should not be read: %+v", hs)
	}
}
