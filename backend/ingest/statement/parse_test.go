package statement

import (
	"strings"
	"testing"
	"time"
)

// Fixtures are synthetic and follow the shapes of real exports; they mirror the tests of the
// tally-integration parser this package was ported from.

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func amounts(st *Statement) []int64 {
	var out []int64
	for _, t := range st.Transactions {
		out = append(out, t.Paise)
	}
	return out
}

func eq(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mustParse(t *testing.T, s string) *Statement {
	t.Helper()
	st, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func ptr(v int64) *int64 { return &v }

func same(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

const bankCSV = `HDFC BANK LTD.
Statement of account
Account No : 50100123456789
Statement Period : 01/01/2026 to 31/01/2026

Date,Narration,Chq/Ref No,Withdrawal Amt,Deposit Amt,Closing Balance
01/01/26,ATM WITHDRAWAL MUMBAI,REF001,500.00,,9500.00
02/01/26,SALARY JAN ACME CORP,NEFT123,,50000.00,59500.00
03/01/26,UPI/AMAZON/PAYMENT,UPI456,1234.56,,58265.44

Closing Balance,,,,,58265.44
STATEMENT DISCLAIMER: This is a system generated report
`

func TestCommaCSVWithMetadataAndFooter(t *testing.T) {
	st := mustParse(t, bankCSV)
	if st.Layout != "," || st.Entity != "50100123456789" || len(st.Transactions) != 3 {
		t.Fatalf("%+v", st)
	}
	if !st.Transactions[0].Date.Equal(day(2026, 1, 1)) || !eq(amounts(st), []int64{-50000, 5000000, -123456}) {
		t.Fatalf("%+v", st.Transactions)
	}
	if st.Transactions[1].Particulars != "SALARY JAN ACME CORP" || st.Transactions[1].Reference != "NEFT123" ||
		*st.Transactions[2].Balance != 5826544 {
		t.Fatalf("%+v", st.Transactions[1])
	}
	if st.PeriodFrom == nil || !st.PeriodFrom.Equal(day(2026, 1, 1)) || !st.PeriodTo.Equal(day(2026, 1, 31)) {
		t.Fatalf("period %v %v", st.PeriodFrom, st.PeriodTo)
	}
	if st.SkippedLeading < 5 || st.SkippedTrailing < 2 {
		t.Fatalf("skipped %d %d", st.SkippedLeading, st.SkippedTrailing)
	}
}

func TestMultiCharDelimiterWithDrCrColumn(t *testing.T) {
	st := mustParse(t, `AXIS SECURITIES - TRANSACTION REPORT
Client ID~|~XD4459921
Generated~|~05-02-2026 11:00
TXN DATE~|~PARTICULARS~|~DR/CR~|~AMOUNT(INR)
01-01-2026~|~UPI/AMAZON PAY~|~DR~|~500.00
02-01-2026~|~NEFT ACME SUPPLIES~|~CR~|~1,500.50
03-01-2026~|~CARD ANNUAL FEE~|~DR~|~118.00
TOTAL~|~~|~~|~2,118.50
`)
	if st.Layout != "~|~" || st.Entity != "XD4459921" || !eq(amounts(st), []int64{-50000, 150050, -11800}) {
		t.Fatalf("%+v", st)
	}
}

func TestPageBreaksAndRepeatedHeaders(t *testing.T) {
	st := mustParse(t, `ICICI BANK CREDIT CARD STATEMENT
Card No: 4111XXXXXXXX1111

DATE|||PARTICULARS|||DEBIT|||CREDIT
01-01-2026|||POS AMAZON RETAIL|||999.00|||
02-01-2026|||REFUND AMAZON||||||999.00

DATE|||PARTICULARS|||DEBIT|||CREDIT
03-01-2026|||UPI SWIGGY|||250.50|||
Total||||||1249.50|||
`)
	if st.Layout != "|||" || st.Entity != "4111XXXXXXXX1111" || !eq(amounts(st), []int64{-99900, 99900, -25050}) {
		t.Fatalf("%+v", st)
	}
}

func TestCardStatementWithOneSidedIndicator(t *testing.T) {
	st := mustParse(t, `Name~|~SAMPLE CUSTOMER
Payment Due Date~|~05/06/2026
Total Amount Due~|~1,10,900.00

Account Summary
Opening Bal~|~-~|~Payment / Credit~|~+~|~Purchases / Debits~|~+~|~Finance Charges~|~=~|~Total Dues
48,043.87~|~-~|~80,958.13~|~+~|~1,43,814.58~|~+~|~0.00~|~=~|~1,10,900.00

Card No: 4375 46XX XXXX 5774

Domestic / International Transactions
Transaction type~|~Primary / Addon Customer Name~|~DATE~|~Description~|~AMT~|~Debit /Credit~|~REWARDS
Domestic~|~MR SAMPLE ~|~16/04/2026 13:49:56~|~COFFEE SHOP BANGALORE ~|~866.00~|~~|~+ 25
Domestic~|~MR SAMPLE ~|~24/04/2026 00:00:00~|~INSURANCE REFUND ~|~32,884.00~|~Cr~|~
International~|~MR SAMPLE ~|~06/05/2026 09:05:44~|~CREDIT CARD PAYMENT Net Banking (Ref# 0000506015097831)~|~6,335.72~|~Cr~|~
Domestic~|~MR SAMPLE ~|~08/05/2026 22:04:11~|~RESTO MUMBAI ~|~1,223.00~|~~|~+ 40

Reward Points Summary
Opening Balance~|~Earned~|~Disbursed~|~Adjusted/Lapsed~|~Closing Balance~|~Expiring in 30 days~|~Expiring in 60 days
24,637~|~4,765~|~3,298~|~1,095~|~25,009~|~0~|~0
`)
	if st.Layout != "~|~" || st.Entity != "4375 46XX XXXX 5774" || Last4(st.Entity) != "5774" {
		t.Fatalf("%+v", st)
	}
	if !eq(amounts(st), []int64{-86600, 3288400, 633572, -122300}) || !st.Transactions[0].Date.Equal(day(2026, 4, 16)) {
		t.Fatalf("%+v", st.Transactions)
	}
	if st.Transactions[0].Particulars != "COFFEE SHOP BANGALORE" || st.Transactions[0].CardHolder != "MR SAMPLE" {
		t.Fatalf("%+v", st.Transactions[0])
	}
	if !same(st.Balances.Opening, ptr(4804387)) || !same(st.Balances.Closing, ptr(11090000)) {
		t.Fatalf("balances %+v", st.Balances)
	}
	found := false
	for _, w := range st.Warnings {
		found = found || (strings.Contains(w, "blank") && strings.Contains(w, "Dr"))
	}
	if !found {
		t.Fatalf("warnings %v", st.Warnings)
	}
}

// Column-aligned, two pages: a dash ruler defines the columns, narration wraps, the header block
// repeats per page, a "**Continue**" marker sits between pages and the summary is on the last page.
const multipage = `HDFC BANK Ltd.                Page No.: 1
Account No     : xxxxxxxx9270   Imperia
Statement From : 01/05/2026  To: 02/05/2026
--------  ----------------------  ------------  ------------  --------------
Date      Narration               Withdrawal    Deposit       Closing Balance
--------  ----------------------  ------------  ------------  --------------

01/05/26  NET BANKING SI PPFCO    1,500.00                    -1,462.16
          NTRIBUTION
                              **Continue**


HDFC BANK Ltd.                Page No.: 2
Account No     : xxxxxxxx9270   Imperia
Statement From : 01/05/2026  To: 02/05/2026
--------  ----------------------  ------------  ------------  --------------
Date      Narration               Withdrawal    Deposit       Closing Balance
--------  ----------------------  ------------  ------------  --------------

02/05/26  SWEEP-IN CREDIT                       1,463.00      -749,998.16

         STATEMENT SUMMARY  :-
           Opening Balance         Closing Bal
                 37.84             251.84
`

func TestMultipageFixedWidth(t *testing.T) {
	st := mustParse(t, multipage)
	if st.Layout != "fixed-width" || st.Entity != "xxxxxxxx9270" || Last4(st.Entity) != "9270" {
		t.Fatalf("%+v", st)
	}
	if !eq(amounts(st), []int64{-150000, 146300}) {
		t.Fatalf("%+v", st.Transactions)
	}
	if st.Transactions[0].Particulars != "NET BANKING SI PPFCONTRIBUTION" {
		t.Fatalf("narration %q", st.Transactions[0].Particulars)
	}
	if !same(st.Balances.Opening, ptr(3784)) || !same(st.Balances.Closing, ptr(25184)) {
		t.Fatalf("balances %+v", st.Balances)
	}
	if st.PeriodTo == nil || !st.PeriodTo.Equal(day(2026, 5, 2)) {
		t.Fatalf("period %v", st.PeriodTo)
	}
}

func TestCardStatementAsTabSeparatedSheet(t *testing.T) {
	row := func(cells map[int]string) string {
		r := make([]string, 24)
		for i, v := range cells {
			r[i] = v
		}
		return strings.Join(r, "\t")
	}
	txn := func(holder, date, desc, pts, amt string, cr bool) string {
		ind := ""
		if cr {
			ind = "Cr"
		}
		return row(map[int]string{0: "Domestic", 4: holder, 9: date, 12: desc, 18: pts, 20: amt, 23: ind})
	}
	lines := []string{
		row(map[int]string{0: "Name", 4: "TEST PRIMARY HOLDER"}),
		row(map[int]string{0: "Address", 13: "Credit Card No.: 999999XXXXXX4321"}),
		row(map[int]string{0: "Statement Date", 4: "18 Sep, 2026"}),
		"",
		row(map[int]string{0: "Opening Bal", 4: "-", 5: "Payment / Credit", 9: "+", 10: "Purchase / Debits", 14: "+", 15: "Finance Charges", 19: "=", 20: "Total Dues"}),
		row(map[int]string{0: "1,000.00", 5: "600.00", 10: "350.50", 15: "0.00", 20: "751.00"}),
		"",
		row(map[int]string{0: "Transaction type", 4: "Primary / Addon Customer Name", 9: "Date & Time", 12: "Description", 18: "REWARDS", 20: "AMT", 23: "Debit / Credit"}),
		txn("TEST PRIMARY HOLDER", "20/08/2026 / 10:15", "GROCERY STORE MUMBAI", "+ 12", "200.50", false),
		txn("TEST ADDON HOLDER [Card No : 4567XXXXXX5678 ]", "21/08/2026 / 18:30", "FUEL STATION PUNE", "+ 3", "150.00", false),
		txn("TEST PRIMARY HOLDER", "05/09/2026 / 09:00", "CREDIT CARD PAYMENT (Ref# 123456)", "", "600.00", true),
		"",
		row(map[int]string{0: "Reward Points Summary"}),
		row(map[int]string{0: "Opening Balance", 4: "Earned", 7: "Redeemed"}),
		row(map[int]string{0: "12,345", 4: "15", 7: "0"}),
	}
	st := mustParse(t, strings.Join(lines, "\n"))
	if !eq(amounts(st), []int64{-20050, -15000, 60000}) || !st.Transactions[1].Date.Equal(day(2026, 8, 21)) {
		t.Fatalf("%+v", st.Transactions)
	}
	if st.Transactions[1].CardHolder != "TEST ADDON HOLDER" || st.Transactions[1].CardHolderCard != "4567XXXXXX5678" ||
		st.Transactions[0].CardHolderCard != "" {
		t.Fatalf("%+v", st.Transactions)
	}
	if Last4(st.Entity) != "4321" {
		t.Fatalf("entity %q", st.Entity)
	}
	b := st.Balances
	if !same(b.Opening, ptr(100000)) || !same(b.TotalCredits, ptr(60000)) || !same(b.TotalDebits, ptr(35050)) || !same(b.Closing, ptr(75100)) {
		t.Fatalf("balances %+v", b)
	}
}

func TestNewestFirstKeepsSameDayOrder(t *testing.T) {
	st := mustParse(t, `Date,Description,Debit,Credit,Balance
03/11/2026,C,100.00,,700.00
02/11/2026,B2,100.00,,800.00
02/11/2026,B1,100.00,,900.00
01/11/2026,A,,1000.00,1000.00
`)
	var got []string
	for _, tx := range st.Transactions {
		got = append(got, tx.Particulars)
	}
	if strings.Join(got, ",") != "A,B1,B2,C" {
		t.Fatalf("order %v", got)
	}
}

func TestRejectsNonTabularText(t *testing.T) {
	if _, err := Parse([]byte("Dear customer,\nyour statement is attached.\nRegards\n")); err == nil {
		t.Fatal("parsed a letter")
	}
}

func TestDatesAndAmounts(t *testing.T) {
	for _, s := range []string{"01-01-26", "2026-01-31", "01-Jan-2026", "01/01/2026 14:30:00", "18/09/2026 / 18:30"} {
		if !dateLike(s) {
			t.Errorf("dateLike(%q)", s)
		}
	}
	for _, s := range []string{"1,234.56", "NEFT-000123"} {
		if dateLike(s) {
			t.Errorf("dateLike(%q)", s)
		}
	}
	want := day(2026, 1, 2)
	for _, s := range []string{"02-01-2026", "02/01/26", "2026-01-02", "02-Jan-2026", "2 jan 2026", "02/01/2026 09:15"} {
		if d, ok := parseDate(s); !ok || !d.Equal(want) {
			t.Errorf("parseDate(%q) = %v %v", s, d, ok)
		}
	}
	if d, ok := parseDate("18/09/2026 / 18:30"); !ok || !d.Equal(day(2026, 9, 18)) {
		t.Errorf("date with time: %v", d)
	}
	for in, want := range map[string]int64{"500": 50000, "1,23,456.78": 12345678, "1,500.5": 150050, "(500.00)": -50000,
		"-1200": -120000, "₹ 99.99": 9999, "500.00 Cr": 50000, "118 DR.": 11800} {
		if v, _, ok := ParseAmount(in); !ok || v != want {
			t.Errorf("ParseAmount(%q) = %d %v", in, v, ok)
		}
	}
	if _, m, _ := ParseAmount("118 DR."); m != Dr {
		t.Error("DR marker")
	}
	for _, s := range []string{"", "UPI/AMAZON", "01-01-2026", "cr"} {
		if _, _, ok := ParseAmount(s); ok {
			t.Errorf("ParseAmount(%q) accepted", s)
		}
	}
	for _, s := range []string{"1,23,456.78", "₹ 500", "(500.00)", "500.00 Cr", "-1200"} {
		if !amountLike(s) {
			t.Errorf("amountLike(%q)", s)
		}
	}
}

func TestDelimiterDetection(t *testing.T) {
	if d, _ := detectDelimiter([]string{"DATE~|~PARTICULARS~|~AMOUNT", "01-01-2026~|~UPI PAY~|~500", "02-01-2026~|~NEFT IN~|~1500"}); d != "~|~" {
		t.Errorf("got %q", d)
	}
	if d, _ := detectDelimiter([]string{"A^|^B^|^C", "1^|^x^|^3", "4^|^y^|^6"}); d != "^|^" {
		t.Errorf("got %q", d)
	}
	got := splitLine(`"ACME, LTD",500.00,"he said ""hi"""`, ",")
	if len(got) != 3 || got[0] != "ACME, LTD" || got[2] != `he said "hi"` {
		t.Errorf("split %q", got)
	}
}

func TestEntityAndPeriod(t *testing.T) {
	cases := map[string][]string{
		"4111-XXXX-XXXX-1111": {"Card Number: 4111-XXXX-XXXX-1111"},
		"998877665544":        {"Account statement as on 01-01-2026", "A/C No: 998877665544"},
		"":                    {"Just a title", "No ids here"},
	}
	for want, meta := range cases {
		if got := extractEntity(meta); got != want {
			t.Errorf("entity %v = %q", meta, got)
		}
	}
	if f, to, ok := extractPeriod([]string{"Transactions for the period 01-Apr-2026 - 30-Apr-2026"}); !ok || !f.Equal(day(2026, 4, 1)) || !to.Equal(day(2026, 4, 30)) {
		t.Errorf("period %v %v %v", f, to, ok)
	}
	if _, _, ok := extractPeriod([]string{"Period: 30/04/2026 to 01/04/2026"}); ok {
		t.Error("reversed period accepted")
	}
	if Last4("50100123456789") != "6789" || Last4("XX12") != "" || Last4("4375 46XX XXXX 5774") != "5774" {
		t.Error("Last4")
	}
}
