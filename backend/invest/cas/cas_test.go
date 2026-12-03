package cas

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kairavsheth/money-agent/backend/ingest/statement"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext (poppler) is not installed")
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "cas", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func read(t *testing.T, name string, passwords ...string) (*Statement, string) {
	t.Helper()
	st, pw, err := Read(context.Background(), fixture(t, name), passwords, statement.PDFTools{})
	if err != nil {
		t.Fatalf("Read(%s): %v", name, err)
	}
	return st, pw
}

func schemes(st *Statement) map[string]Scheme {
	m := map[string]Scheme{}
	for _, f := range st.Folios {
		for _, s := range f.Schemes {
			m[s.SchemeCode] = s
		}
	}
	return m
}

func TestReadLockedPDF(t *testing.T) {
	st, pw := read(t, "cas_2025h1.pdf", "wrong", "ABCDE1234F")
	if pw != "ABCDE1234F" {
		t.Errorf("password = %q", pw)
	}
	if st.Kind != "cams_detailed" || st.InvestorName != "TEST INVESTOR ONE" || st.Email != "test.investor@example.com" || st.PAN != "ABCDE1234F" {
		t.Errorf("header: %+v", st)
	}
	if got := st.PeriodFrom.Format("2006-01-02") + ".." + st.PeriodTo.Format("2006-01-02"); got != "2025-04-01..2025-09-30" {
		t.Errorf("period %s", got)
	}
	if len(st.Warnings) != 0 {
		t.Errorf("warnings on a consistent CAS: %v", st.Warnings)
	}
	if len(st.Folios) != 4 {
		t.Fatalf("folios = %d", len(st.Folios))
	}
	amcs := []string{"Synthetic Mutual Fund", "Synthetic Mutual Fund", "Fictional Asset Management Mutual Fund", "Imaginary MF"}
	folios := []string{"10000001/11", "10000002", "20000007/0", "30000001"}
	for i, f := range st.Folios {
		if f.AMC != amcs[i] || f.FolioNo != folios[i] || f.PAN != "ABCDE1234F" {
			t.Errorf("folio %d = %s / %s / %s", i, f.AMC, f.FolioNo, f.PAN)
		}
	}
	sc := schemes(st)
	if len(sc) != 5 {
		t.Fatalf("schemes = %d", len(sc))
	}

	s1 := sc["SYN101"]
	if s1.Name != "Synthetic Bluechip Equity Fund - Direct Growth" || s1.ISIN != "INF000A01AB1" || s1.Advisor != "DIRECT" || s1.RTA != "CAMS" {
		t.Errorf("s1 = %+v", s1)
	}
	if s1.Opening != 2500000 || s1.Closing != 5636800 || s1.CloseNAV != 574400 {
		t.Errorf("s1 balances: %d %d %d", s1.Opening, s1.Closing, s1.CloseNAV)
	}
	if s1.CostValuePaise != 2720139 || s1.MarketValuePaise != 3237778 {
		t.Errorf("s1 cost/market: %d %d", s1.CostValuePaise, s1.MarketValuePaise)
	}
	kinds := []string{}
	for _, x := range s1.Transactions {
		kinds = append(kinds, x.Kind)
	}
	want := "purchase_sip stamp_duty purchase_sip stamp_duty purchase_sip stamp_duty redemption stt switch_out purchase_sip stamp_duty"
	if strings.Join(kinds, " ") != want {
		t.Errorf("s1 kinds:\n got %s\nwant %s", strings.Join(kinds, " "), want)
	}
	red := s1.Transactions[6]
	if red.AmountPaise != -220840 || red.Units != -400000 || red.NAV != 552100 || red.Balance != 4959800 || !red.HasBalance {
		t.Errorf("redemption = %+v", red)
	}
	if tax := s1.Transactions[1]; tax.AmountPaise != 25 || tax.Units != 0 || tax.NAV != 0 || tax.HasBalance {
		t.Errorf("stamp duty = %+v", tax)
	}
	// The switch-out description wrapped its amount against the text; it must still parse whole.
	so := s1.Transactions[8]
	if !strings.HasPrefix(so.Description, "Switch Out - To Synthetic Long Duration FoF") || so.AmountPaise != -112000 || so.Units != -200000 {
		t.Errorf("switch out = %+v", so)
	}

	// Scheme name wrapped over two lines.
	s2 := sc["SYN102"]
	if s2.Name != "Synthetic Long Duration Government Securities Fund of Fund - Direct Plan - Growth Option" || s2.ISIN != "INF000A01CD7" {
		t.Errorf("wrapped name = %q / %s", s2.Name, s2.ISIN)
	}
	if s2.Transactions[0].Kind != KindSwitchIn {
		t.Errorf("switch in = %+v", s2.Transactions[0])
	}
	// Zero-transaction scheme.
	s3 := sc["SYN103"]
	if len(s3.Transactions) != 0 || s3.Opening != s3.Closing || s3.Advisor != "ARN-123456" {
		t.Errorf("s3 = %+v", s3)
	}
	// Page break mid-scheme: every line of the 6 SIP rows survives, none duplicated, and the
	// repeated page header never leaks into a description.
	s4 := sc["FIC201"]
	if s4.RTA != "KFINTECH" {
		t.Errorf("rta = %q", s4.RTA)
	}
	if len(s4.Transactions) != 12 {
		t.Fatalf("s4 transactions = %d", len(s4.Transactions))
	}
	for _, x := range s4.Transactions {
		if strings.Contains(x.Description, "Consolidated") || strings.Contains(x.Description, "Page") || strings.Contains(x.Description, "Date") {
			t.Errorf("page furniture leaked into %q", x.Description)
		}
	}
	// Multi-line description.
	if d := s4.Transactions[2].Description; d != "Systematic Investment Purchase - Instalment No - 2/60 (Registered via NACH Mandate UMRN SYN000000001)" {
		t.Errorf("multi-line description = %q", d)
	}
	if s4.Transactions[2].Units != 710020 || !s4.Transactions[2].HasBalance {
		t.Errorf("multi-line row figures = %+v", s4.Transactions[2])
	}
	// Wrapped name + dividend reinvest.
	s5 := sc["IMG301"]
	if !strings.HasSuffix(s5.Name, "Capital Withdrawal") || s5.Transactions[0].Kind != KindDividendReinvest {
		t.Errorf("s5 = %q %+v", s5.Name, s5.Transactions[0])
	}
	if p := Check(st); len(p) != 0 {
		t.Errorf("Check: %v", p)
	}
}

func TestSecondPeriodContinuesFirst(t *testing.T) {
	a, _ := read(t, "cas_2025h1.pdf", "ABCDE1234F")
	b, pw := read(t, "cas_2025h2.pdf", "ABCDE1234F")
	if pw != "ABCDE1234F" {
		t.Errorf("password = %q", pw)
	}
	if b.PeriodFrom.Format("2006-01-02") != "2025-10-01" || b.PeriodTo.Format("2006-01-02") != "2026-03-31" {
		t.Errorf("period %v..%v", b.PeriodFrom, b.PeriodTo)
	}
	sa, sb := schemes(a), schemes(b)
	for code, s := range sb {
		if prev := sa[code]; s.Opening != prev.Closing {
			t.Errorf("%s: opens at %d but the earlier statement closed at %d", code, s.Opening, prev.Closing)
		}
		if !s.Transactions[0].Date.After(a.PeriodTo) && len(s.Transactions) > 0 {
			t.Errorf("%s: first transaction %v overlaps the earlier period", code, s.Transactions[0].Date)
		}
	}
	if p := Check(b); len(p) != 0 {
		t.Errorf("Check: %v", p)
	}
	// A full exit-style redemption with a wrapped description keeps its figures.
	var found bool
	for _, x := range sb["SYN103"].Transactions {
		if x.Kind == KindRedemption {
			found = true
			if !strings.HasSuffix(x.Description, "as per SID clause 4.2") || x.Units != -300000 {
				t.Errorf("redemption = %+v", x)
			}
		}
	}
	if !found {
		t.Error("no redemption in SYN103")
	}
}

func TestInconsistentStatementIsFlagged(t *testing.T) {
	st, pw := read(t, "cas_inconsistent.pdf", "ABCDE1234F", "01011990")
	if pw != "01011990" {
		t.Errorf("password = %q", pw)
	}
	problems := Check(st)
	if len(problems) < 2 {
		t.Fatalf("problems = %v", problems)
	}
	joined := strings.Join(problems, "\n")
	for _, w := range []string{"not the closing balance", "printed balance"} {
		if !strings.Contains(joined, w) {
			t.Errorf("no %q in:\n%s", w, joined)
		}
	}
	// Read surfaces Check's findings as warnings.
	if len(st.Warnings) != len(problems) {
		t.Errorf("warnings %d vs problems %d", len(st.Warnings), len(problems))
	}
}

func TestWrongPasswordAndNotACAS(t *testing.T) {
	_, _, err := Read(context.Background(), fixture(t, "cas_2025h1.pdf"), []string{"nope"}, statement.PDFTools{})
	if !errors.Is(err, statement.ErrLocked) {
		t.Errorf("err = %v", err)
	}
	if _, err := Parse([]byte("Account Statement\n01/01/2026 Salary 1,000.00\n")); !errors.Is(err, ErrNotCAS) {
		t.Errorf("err = %v", err)
	}
	// Plain text is read directly, with no PDF tools involved.
	if _, _, err := Read(context.Background(), []byte("hello"), nil, statement.PDFTools{}); !errors.Is(err, ErrNotCAS) {
		t.Errorf("err = %v", err)
	}
}

func TestParseDecimal(t *testing.T) {
	cases := []struct {
		in    string
		scale int
		want  int64
	}{
		{"1,23,456.78", 2, 12345678},
		{"(5,000.00)", 2, -500000},
		{"-3.5", 4, -35000},
		{"1,234.567", 4, 12345670},
		{"0.4500", 4, 4500},
		{"12.34567", 4, 123457}, // rounds half up beyond the scale
		{"7", 2, 700},
		{"(12.345)", 4, -123450},
	}
	for _, c := range cases {
		got, err := parseDecimal(c.in, c.scale)
		if err != nil || got != c.want {
			t.Errorf("parseDecimal(%q,%d) = %d, %v; want %d", c.in, c.scale, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "abc", "1.2x", "--"} {
		if _, err := parseDecimal(bad, 2); err == nil {
			t.Errorf("parseDecimal(%q) accepted", bad)
		}
	}
}

const snippet = "Email Id: a@example.com\n" +
	"JANE SAMPLE\n" +
	"01-Jan-2026 To 31-Jan-2026\n" +
	"Synthetic Mutual Fund\n" +
	"Folio No: 123456 / 78     PAN: ABCDE1234F     KYC: OK  PAN: OK\n" +
	"X1-Synthetic Equity Fund - Direct\n" +
	"Growth - ISIN: INF123A01XY9(Advisor: DIRECT) Registrar : CAMS\n" +
	"Opening Unit Balance: 1,000.000\n" +
	"05-Jan-2026  Systematic Investment Purchase - Instalment No - 3/60   10,000.00   200.000   50.0000   1,200.000\n" +
	"05-Jan-2026  *** Stamp Duty ***                                       0.50\n" +
	"                                                           Page 1 of 2\n" +
	"\fConsolidated Account Statement\n" +
	"Date  Transaction  Amount  Units  Price  Unit\n" +
	"(INR)   Balance\n" +
	"20-Jan-2026  Redemption - Units redeemed under exit\n" +
	"             load window                          (4,000.00)   (80.000)   50.0000   1,120.000\n" +
	"20-Jan-2026  *** STT Paid ***                      0.04\n" +
	"25-Jan-2026  Dividend Payout                       500.00\n" +
	"26-Jan-2026  Segregation of units                  0.000 10.0000 1,120.000\n" +
	"Closing Unit Balance: 1,120.000  NAV on 31-Jan-2026: INR 51.0000  Total Cost Value: 60,000.00\n" +
	"Market Value on 31-Jan-2026: INR 57,120.00\n"

func TestParseSnippet(t *testing.T) {
	st, err := Parse([]byte(snippet))
	if err != nil {
		t.Fatal(err)
	}
	if st.InvestorName != "JANE SAMPLE" || st.PAN != "ABCDE1234F" {
		t.Errorf("header %+v", st)
	}
	s := st.Folios[0].Schemes[0]
	if st.Folios[0].FolioNo != "123456/78" || s.Name != "Synthetic Equity Fund - Direct Growth" {
		t.Errorf("folio/name: %q %q", st.Folios[0].FolioNo, s.Name)
	}
	if len(s.Transactions) != 6 {
		t.Fatalf("txns = %d: %+v", len(s.Transactions), s.Transactions)
	}
	if d := s.Transactions[2].Description; d != "Redemption - Units redeemed under exit load window" {
		t.Errorf("description = %q", d)
	}
	if x := s.Transactions[2]; x.Kind != KindRedemption || x.AmountPaise != -400000 || x.Units != -800000 {
		t.Errorf("redemption = %+v", x)
	}
	if x := s.Transactions[4]; x.Kind != KindDividendPayout || x.AmountPaise != 50000 || x.Units != 0 || x.HasBalance {
		t.Errorf("payout = %+v", x)
	}
	if x := s.Transactions[5]; x.Kind != KindSegregation || x.AmountPaise != 0 || !x.HasBalance {
		t.Errorf("segregation = %+v", x)
	}
	if s.MarketValuePaise != 5712000 || s.CostValuePaise != 6000000 || s.CloseNAV != 510000 {
		t.Errorf("closing = %+v", s)
	}
	// A dividend payout moves no units, and the segregation row carries a balance but no amount;
	// the snippet's balances are otherwise consistent.
	if p := Check(st); len(p) != 0 {
		t.Errorf("Check: %v", p)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		desc         string
		amount, unit int64
		want         string
	}{
		{"Purchase", 100, 1, KindPurchase},
		{"Systematic Investment Purchase - Instalment No - 3/60", 100, 1, KindPurchaseSIP},
		{"SIP Purchase", 100, 1, KindPurchaseSIP},
		{"Redemption", -100, -1, KindRedemption},
		{"Switch In - From X", 100, 1, KindSwitchIn},
		{"Switch Out - To X", -100, -1, KindSwitchOut},
		{"Switch-Out (Merger)", -100, -1, KindSwitchOut},
		{"Dividend Reinvestment @ Rs.1", 100, 1, KindDividendReinvest},
		{"IDCW Payout", 100, 0, KindDividendPayout},
		{"Segregation of Units", 0, 1, KindSegregation},
		{"*** Stamp Duty ***", 25, 0, KindStampDuty},
		{"*** STT Paid ***", 4, 0, KindSTT},
		{"TDS on Dividend", 4, 0, KindTDS},
		{"Purchase Reversal", -100, -1, KindReversal},
		{"Something else", 0, 0, KindMisc},
	}
	for _, c := range cases {
		if got := classify(Txn{Description: c.desc, AmountPaise: c.amount, Units: c.unit}); got != c.want {
			t.Errorf("classify(%q) = %s, want %s", c.desc, got, c.want)
		}
	}
}

func TestCheckFindings(t *testing.T) {
	st, err := Parse([]byte(snippet))
	if err != nil {
		t.Fatal(err)
	}
	s := &st.Folios[0].Schemes[0]
	s.Transactions[0].Units += 10000 // units no longer match the running balance or amount/NAV
	s.Closing += 10000
	st.PAN = "ABC"
	joined := strings.Join(Check(st), "\n")
	for _, w := range []string{"PAN", "printed balance", "units x NAV", "market value"} {
		if !strings.Contains(joined, w) {
			t.Errorf("Check missed %q:\n%s", w, joined)
		}
	}
}
