package contractnote

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// reconcileDay is "today" for the tests: after every fixture date.
var reconcileDay = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func figureIssues(f *File) []string {
	var out []string
	for _, i := range ReconcileAsOf(f, reconcileDay) {
		if i.Figures {
			out = append(out, i.String())
		}
	}
	return out
}

func assertReconciles(t *testing.T, f *File) {
	t.Helper()
	if issues := figureIssues(f); len(issues) != 0 {
		t.Fatalf("should reconcile: %v", issues)
	}
}

func chargeKinds(n Note) []string {
	var out []string
	for _, c := range n.Charges {
		out = append(out, c.Kind)
	}
	return out
}

func mustParseMD(t *testing.T, md string) *File {
	t.Helper()
	f, err := ParseMarkdown([]byte(md), nil)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func eqPtr(p *int64, want int64) bool { return p != nil && *p == want }

// NJ style (synthetic): scrambled text metadata, a two-sided table with only the sell side, a
// CR/DR obligation block and an annexure.
const njMD = `CONTRACT NOTE CUM TAX INVOICE

NJ INDIA INVEST PRIVATE LIMITED

900123

CONTRACT NOTE NO :

Name of the Client :

ASHA TESTER

UCC & Client Code :

54- B FAKE RESIDENCY 107 FAKE MARG SOMEWHERE 400022 MUMBAI

AB******9X

PAN of Client :

MAHARASHTRA(27) 400022

Trade Date :

25/08/2025

7654321

| Security Description | Security Description | BUY | BUY | BUY | BUY | BUY | SELL | SELL | SELL | SELL | SELL | Net Obligation for ISIN (Before Levies) (Rs)* | Net Obligation for ISIN (Before Levies) (Rs)* |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| ISIN | Security Name/Symbol | Quantity Total BUY | WAP (across exchanges) buy | Broker age per Share | WAP after brokerage | Total BUY Value after brokerage | Quantity Total SELL | WAP (across exchanges) sell | Broker age per Share | WAP after brokerage | Total SELL Value after brokerage | Net Quantity | Net Obligation for ISIN |
| INE154A01025 | ITC LTD./500875 |  |  |  |  |  | 90 | 399.0000 | 0.2222 | 398.7778 | 35890.00 | -90 | 35890.00 |

Obligation Details

| Description | ICCLCM | Total |
|---|---|---|
| Settlement Number | 2526701 |  |
| Pay In/Pay Out Obligation | 35910.00 CR | 35910.00 CR |
| Taxable Value Of Supply (Demat Chgs) | 10.00 DR | 10.00 DR |
| Taxable Value Of Supply (Toc Nse Exchange) | 1.07 DR | 1.07 DR |
| Taxable Value Of Supply (Brokerage) | 20.00 DR | 20.00 DR |
| Taxable Value Of Supply (Ipftoc) | 0.04 DR | 0.04 DR |
| Taxable Value Of Supply (Rounding1) | 0.24 DR | 0.24 DR |
| Taxable Value Of Supply (Sebitoc) | 0.04 DR | 0.04 DR |
| IGST* RATE:18% AMOUNT (RS.) | 5.61 DR | 5.61 DR |
| Securities Transactions Tax (Rs.) | 36.00 DR | 36.00 DR |
| Net Amount Receivable/Payable By Client | 35837.00 CR | 35837.00 CR |
| Total Taxable Value Of Supply (3) | 31.39 DR | 31.39 DR |

Trade Annexure

| Order Number | Order Time | Security/Contract Description | Buy / Sell | Quantity | Price | Net Rate | Amount |
|---|---|---|---|---|---|---|---|
| ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 | ICCL-NSE-Equity-M 2526701 |
| 1100000029644038 | 15:12:49 | ITC LTD. | S | 90 | 399.0000 | 399.0000 | 35910.00 D |
`

func TestNJTwoSidedWithCrDrCharges(t *testing.T) {
	f := mustParseMD(t, njMD)
	if f.Broker != "nj" || len(f.Notes) != 1 {
		t.Fatalf("broker %q notes %d", f.Broker, len(f.Notes))
	}
	n := f.Notes[0]
	if n.Investor != "ASHA TESTER" || n.ContractNo != "900123" || n.TradeDate.Format("2006-01-02") != "2025-08-25" {
		t.Fatalf("%+v", n)
	}
	// NJ's UCC value is orphaned from its label, so it is left blank for the user.
	if n.ClientCode != "" {
		t.Fatalf("client code %q", n.ClientCode)
	}
	if n.PAN != "AB******9X" {
		t.Fatalf("pan %q", n.PAN)
	}

	// One sell line; the annexure (archetype 2) is ignored, not doubled.
	if len(n.Trades) != 1 {
		t.Fatalf("%+v", n.Trades)
	}
	tr := n.Trades[0]
	if tr.Side != "sell" || tr.Qty != 90 || tr.Rate != 3_990_000 || tr.Amount != 3_591_000 ||
		tr.ISIN != "INE154A01025" || tr.Symbol != "ITC LTD." {
		t.Fatalf("%+v", tr)
	}
	if tr.DedupeKey != "nj||ine154a01025|2025-08-25|asha tester" {
		t.Fatalf("dedupe key %q", tr.DedupeKey)
	}

	want := []string{"demat", "exchangeTxn", "brokerage", "ipft", "other", "sebi", "gstIgst", "stt"}
	if got := chargeKinds(n); !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds %v", got)
	}
	if !eqPtr(n.NetObligation, 3_583_700) || !eqPtr(n.Obligation, 3_591_000) {
		t.Fatalf("net %v obligation %v", n.NetObligation, n.Obligation)
	}
	assertReconciles(t, f)
}

// A charge is not always a debit: the rounding adjustment prints as a CR instead of a DR (brokers
// reverse rounding either way). That a mis-signed charge is caught by the printed net is
// reconcile's test.
func TestChargeCanBeACreditNotADebit(t *testing.T) {
	md := strings.NewReplacer(
		"Rounding1) | 0.24 DR | 0.24 DR", "Rounding1) | 0.24 CR | 0.24 CR",
		"35837.00 CR | 35837.00 CR", "35837.48 CR | 35837.48 CR",
	).Replace(njMD)
	f := mustParseMD(t, md)
	n := f.Notes[0]
	var rounding *Charge
	for i, c := range n.Charges {
		if strings.Contains(c.Name, "Rounding1") {
			rounding = &n.Charges[i]
		}
	}
	if rounding == nil || rounding.Paise != -24 {
		t.Fatalf("a CR charge must be a negative credit, not a positive cost: %+v", rounding)
	}
	if !eqPtr(n.NetObligation, 3_583_748) {
		t.Fatalf("net %v", n.NetObligation)
	}
	assertReconciles(t, f)
}

// Groww style (synthetic): metadata tables, a two-sided buy side, signed charges (Equity | F&O |
// Net Total) and Annexure A.
const growwMD = `Contract Note

Groww Invest Tech Private Limited

| Unique Client Code | 9990001234 | Name | Asha Tester |
|---|---|---|---|
| Client GSTIN | NA | Mobile Number | 7700000000 |
| PAN | AB******9X | Trading/Backoffice Code | 9990001234 |

| Contract Note no. | CN/27/0000000001 | CN/27/0000000001 | CN/27/0000000001 |
|---|---|---|---|
| Trade Date | 08-06-2026 | 08-06-2026 | 08-06-2026 |
| Settlement no. | 2026105 | 2026105 |  |

EQUITY

| Security Description | Security Description | Buy | Buy | Buy | Buy | Buy | Sell | Sell | Sell | Sell | Sell | Net Obligation per ISIN (before levies) | Net Obligation per ISIN (before levies) |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| ISIN | Security Name/ Symbol | Quantity | WAP per Share (Rs) | Brokerage per Share (Rs) | WAP per Share after brokerage (Rs) | Total Value after brokerage (Rs) | Quantity | WAP per Share (Rs) | Brokerage per Share (Rs) | WAP per Share after brokerage (Rs) | Total Value after brokerage (Rs) | Net Quantity | Net Amount (Rs) |
| INE094A01015 | HINDUSTAN PETROLEUM CORP | 10 | 376.50 | 0.50 | 377.00 | -3770.00 | 0 | 0.00 | 0.00 | 0.00 | 0.00 | 10 | -3770.00 |

| Description | Equity | Future & Options | Net Total |
|---|---|---|---|
| Settlement Number | 2026105 |  |  |
| Pay In / Pay Out Obligation (before Brokerage) | -3765.00 |  | -3765.00 |
| Taxable Value of Supply (Brokerage) | -5.00 |  | -5.00 |
| Exchange Transaction Charges | -0.12 |  | -0.12 |
| CGST (9% on Brokerage) | 0.00 |  | 0.00 |
| SGST (9% on Brokerage) | 0.00 |  | 0.00 |
| IGST (18% on Brokerage) | -0.92 |  | -0.92 |
| UTT | 0.00 |  | 0.00 |
| Securities Transaction Tax | -4.00 |  | -4.00 |
| SEBI Turnover Fees | 0.00 |  | 0.00 |
| Stamp Duty | -1.00 |  | -1.00 |
| IPFT Charges | 0.00 |  | 0.00 |
| Net Amount Receivable / Payable By Client | -3776.04 |  | -3776.04 |

Annexure A

| Order no. | Order time | Security/Contract description | Exchange | Buy(B)/ Sell(S) | Quantity | Gross Rate/ Trade Price Per unit (Rs) | Net Rate per Unit (Rs) | Net Total (Before Levies) (Rs) |
|---|---|---|---|---|---|---|---|---|
| 1100000059101187 | 13:01:15 | Hindustan Petroleum Corp | NSE | B | 10 | 376.50 | 376.50 | -3765.00 |
| Total | Total | INE094A01015 |  |  | 10 |  |  | -3765.00 |
`

func TestGrowwTwoSidedWithSignedCharges(t *testing.T) {
	f := mustParseMD(t, growwMD)
	if f.Broker != "groww" {
		t.Fatalf("broker %q", f.Broker)
	}
	n := f.Notes[0]
	if n.Investor != "Asha Tester" || n.ClientCode != "9990001234" || n.ContractNo != "CN/27/0000000001" ||
		n.TradeDate.Format("2006-01-02") != "2026-06-08" || n.PAN != "AB******9X" {
		t.Fatalf("%+v", n)
	}
	if len(n.Trades) != 1 {
		t.Fatalf("%+v", n.Trades)
	}
	tr := n.Trades[0]
	if tr.Side != "buy" || tr.Qty != 10 || tr.Rate != 3_765_000 || tr.Amount != 376_500 || tr.Symbol != "HINDUSTAN PETROLEUM CORP" {
		t.Fatalf("%+v", tr)
	}
	want := []string{"brokerage", "exchangeTxn", "gstIgst", "stt", "stampDuty"}
	if got := chargeKinds(n); !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds %v", got)
	}
	if !eqPtr(n.NetObligation, -377_604) {
		t.Fatalf("net %v", n.NetObligation)
	}
	assertReconciles(t, f)
}

func TestOrderLevelOnlyFallback(t *testing.T) {
	md := `Contract Note

Name of the Client :

FALLBACK CLIENT NAME

Trade Date :

02/04/2025

| Order No. | Trade No. | Security/Contract Description | Buy / Sell | Quantity | Gross Rate/ trade price per Unit | Net Rate | Amount |
|---|---|---|---|---|---|---|---|
| ICCLCM M 2526603 | ICCLCM M 2526603 | ICCLCM M 2526603 | ICCLCM M 2526603 | ICCLCM M 2526603 | ICCLCM M 2526603 | ICCLCM M 2526603 | ICCLCM M 2526603 |
| 100000003120277 | 3269967 | Aditya Birla Capital Ltd | S | -300 | 189.0000 | 189.0000 | 56700.00 |
| Total |  | INE674K01013 |  | -300 |  |  | 56700.00 |
`
	f := mustParseMD(t, md)
	if len(f.Notes[0].Trades) != 1 {
		t.Fatalf("%+v", f.Notes[0].Trades)
	}
	tr := f.Notes[0].Trades[0]
	if tr.Side != "sell" || tr.Qty != 300 || tr.Rate != 1_890_000 || tr.Amount != 5_670_000 ||
		tr.ISIN != "INE674K01013" || tr.Symbol != "Aditya Birla Capital Ltd" {
		t.Fatalf("%+v", tr)
	}
}

// Docling column drift: in the order row a blank cell is dropped, so the side "B" and quantity
// "2787" land one column left of where the header names them (the quantity sits under the blank
// foreign-rate column, and the header's Quantity column is empty). The quantity is derived from Net
// Total / gross rate, so the drift is harmless.
func TestDriftedColumnsQuantityDerivedFromNetTotal(t *testing.T) {
	md := `Contract Note

NJ INDIA INVEST PRIVATE LIMITED

Name of the Client :

DRIFT TEST NAME

Trade Date :

23/09/2024

| Order No. | Order Time | Trade No. | Trade Time | Security/Contract Description | Buy (B) / Sell (S) Quantity | Gross Rate/ Trade Price Per unit (in foreign currency) | Gross Rate/ trade price per Unit (Rs) | Brokerage per Unit (Rs) | Net Rate per Unit (Rs) | Closing Rate Per Unit(Rs) ** | Net Total (Before Levies)(Rs.) |  |  |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| ICCLCM M 2425721 |  |  |  |  |  |  |  |  |  |  |  |  |  |
| 12000000383718313:02:42 |  |  | 406782 351 13:02:42 | (GOLDETF NSE) Mirae Asset Mutual Fund | B | 2787 | 73.4500 |  | 73.4500 |  | -204705.15 |  |  |
| Symbol :543781 ISIN : INF769K01JP9 Net |  | 2787 |  |  | 73.4500 |  | -204705.15 |  |  |  |  |  |  |
| Total | 2787 @73.4500 = 204705.15 Total Sell : |  |  |  |  |  |  |  |  |  |  |  |  |
`
	f := mustParseMD(t, md)
	if len(f.Notes[0].Trades) != 1 {
		t.Fatalf("%+v", f.Notes[0].Trades)
	}
	tr := f.Notes[0].Trades[0]
	// "B", and the Net Total is negative; the quantity is 204705.15 / 73.4500.
	if tr.Side != "buy" || tr.Qty != 2787 || tr.Rate != 734_500 || tr.Amount != 20_470_515 ||
		tr.ISIN != "INF769K01JP9" || tr.Symbol != "(GOLDETF NSE) Mirae Asset Mutual Fund" {
		t.Fatalf("%+v", tr)
	}
}

// Docling column drift, second shape: the header has the description and side headers merged into
// one cell and no standalone "Quantity" header at all, and the gross-rate value drifts off its
// header column. Detection keys off the combined Buy/Sell header cell; the rate is found as the
// numeric that divides the Net Total into whole units.
func TestDriftedColumnsMergedHeaderNoQuantityWord(t *testing.T) {
	md := `Contract Note

NJ INDIA INVEST PRIVATE LIMITED

Name of the Client :

DRIFT TEST NAME

Trade Date :

24/09/2024

| No. Order | Time | Trade No. | Trade Time | Security/Contract Description Buy (B) Sell (S) | Order | Gross Rate/ Trade Price Per unit (in foreign currency) | Gross Rate/ trade price per Unit (Rs) | Brokerage per Unit (Rs) | Net Rate per Unit (Rs) | Closing Rate Per Unit(Rs) ** | Net Total (Before Levies)(Rs.) | Remark |  |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| ICCLCM M 2425722 |  |  |  |  |  |  |  |  |  |  |  |  |  |
| 12000000396304 |  | 13:37:23 407036 394 | 13:37:23 | (GOLDETF NSE) Mirae Asset Mutual Fund | B |  | 73.7200 |  | 73.7200 |  | -299671.80 |  |  |
| Symbol :543781 ISIN : INF769K01JP9 Net |  | 4065 |  |  | 73.7200 |  | -299671.80 |  |  |  |  |  |  |
| Total | 4065 @73.7200 = 299671.80 Total Sell : |  |  |  |  |  |  |  |  |  |  |  |  |
`
	f := mustParseMD(t, md)
	if len(f.Notes[0].Trades) != 1 {
		t.Fatalf("%+v", f.Notes[0].Trades)
	}
	tr := f.Notes[0].Trades[0]
	if tr.Side != "buy" || tr.Qty != 4065 || tr.Rate != 737_200 || tr.Amount != 29_967_180 ||
		tr.ISIN != "INF769K01JP9" || tr.Symbol != "(GOLDETF NSE) Mirae Asset Mutual Fund" {
		t.Fatalf("%+v", tr)
	}
}

func TestDeriveQtyRejectsANonDividingRate(t *testing.T) {
	// 47100.00 / 15700 = 3 exactly.
	if q, ok := deriveQty(4_710_000, 157_000_000); !ok || q != 3 {
		t.Fatalf("got %d, %v", q, ok)
	}
	// A closing rate that does not divide the total is rejected, so the right rate column is
	// chosen instead of it.
	if q, ok := deriveQty(4_710_000, 158_010_000); ok {
		t.Fatalf("accepted %d", q)
	}
}

// NJ order-level, merged into ONE pipe block (docling drops the blank line so trades and charges
// fuse), a combined "side qty" column, a blank foreign-currency rate column before the rupee one,
// and ISINs printed only on the per-security "Symbol :... ISIN :... Net" summary rows.
const njOrderMergedMD = `CONTRACT NOTE CUM TAX INVOICE

NJ INDIA INVEST PRIVATE LIMITED

900456

CONTRACT NOTE NO :

Name of the Client :

RAVI TESTER

Trade Date :

25/03/2025

| Order No. | Order Time | Trade No. Trade Time | Security/Contract Description | Buy (B) / Sell (S) Quantity | Gross Rate/ Trade Price Per unit (in foreign currency) | Gross Rate/ trade price per Unit (Rs) | Brokerage per Unit (Rs) | Net Rate per Unit (Rs) | Closing Rate Per Unit(Rs) ** | Net Total (Before Levies)(Rs.) |
|---|---|---|---|---|---|---|---|---|---|---|
| ICCLCM M 2425846 |  |  |  |  |  |  |  |  |  |  |
| 12000000423740 | 14:53:4 | 4096711 14:54:49 | (LT- NSE) LARSEN TOUBRO LTD. | S -50 |  | 3488.0000 |  | 3488.000 |  | 174400.00 |
| Symbol :500510 ISIN : INE018A01030 Net | Symbol :500510 ISIN : INE018A01030 Net | Symbol :500510 ISIN : INE018A01030 Net | Symbol :500510 ISIN : INE018A01030 Net | -50 |  |  |  | 3488.000 |  | 174400.00 |
| Total | Total Sell : |  |  |  |  | 50 | @3488.0000 | = 174400.00 |  |  |
| 1742787000015218 | 286 12:08:0 | 1326560 12:08:06 | WAAREE RENEWABLE | S -1 |  | 935.2000 |  | 935.2000 |  | 935.20 |
| 1742787000015218 | 286 12:08:0 | 1326540 12:08:06 | WAAREE RENEWABLE | S -4 |  | 935.6000 |  | 935.6000 |  | 3742.40 |
| WAAREE RENEWABLE Symbol :534618 ISIN : INE299N01021 Net | WAAREE RENEWABLE Symbol :534618 ISIN : INE299N01021 Net | TECHNOLOGIES | -5 |  |  |  | 935.5200 |  | 4677.60 |
| Total | 5 @935.5200 = 4677.60 Total Sell : |  |  |  |  |  |  |  |  |  |
| Description | ICCLCM |  | Total |
| Settlement Number | 2024846 |  |  |
| Pay In/Pay Out Obligation | 179077.60 CR |  | 179077.60 CR |
| Taxable Value Of Supply (Demat Chgs) | 20.00 DR |  | 20.00 DR |
| Taxable Value Of Supply (Toc Nse Exchange) | 5.18 DR |  | 5.18 DR |
| Taxable Value Of Supply (Brokerage) | 40.00 DR |  | 40.00 DR |
| Taxable Value Of Supply (Ipftoc) | 0.17 DR |  | 0.17 DR |
| Taxable Value Of Supply (Rounding1) | 0.06 DR |  | 0.06 DR |
| Taxable Value Of Supply (Sebitoc) | 0.18 DR |  | 0.18 DR |
| Taxable Value Of Supply (Toc Bse Exchange) | 0.18 DR |  | 0.18 DR |
| IGST* RATE:18% AMOUNT (RS.) | 11.83 DR |  | 11.83 DR |
| Securities Transactions Tax (Rs.) | 179.00 DR |  | 179.00 DR |
| Net Amount Receivable/Payable By Client | 178821.00 CR |  | 178821.00 CR |
`

func TestNJOrderLevelMergedBlockMultiSecuritySell(t *testing.T) {
	f := mustParseMD(t, njOrderMergedMD)
	if f.Broker != "nj" {
		t.Fatalf("broker %q", f.Broker)
	}
	n := f.Notes[0]
	if n.Investor != "RAVI TESTER" || n.ContractNo != "900456" || n.TradeDate.Format("2006-01-02") != "2025-03-25" || n.ClientCode != "" {
		t.Fatalf("%+v", n)
	}
	// Three order rows: the "Net" summary rows and Totals are not doubled.
	if len(n.Trades) != 3 {
		t.Fatalf("%+v", n.Trades)
	}
	lt := n.Trades[0]
	if lt.Side != "sell" || lt.Qty != 50 || lt.Rate != 34_880_000 || lt.Amount != 17_440_000 || lt.ISIN != "INE018A01030" {
		t.Fatalf("%+v", lt)
	}
	// WAAREE: two partial orders, the ISIN backfilled onto both.
	if n.Trades[1].Qty != 1 || n.Trades[1].Amount != 93_520 || n.Trades[2].Qty != 4 || n.Trades[2].Amount != 374_240 {
		t.Fatalf("%+v", n.Trades)
	}
	if n.Trades[1].ISIN != "INE299N01021" || n.Trades[2].ISIN != "INE299N01021" {
		t.Fatalf("%+v", n.Trades)
	}
	// Charge rows are not mistaken for trades, nor trade rows for charges.
	want := []string{"demat", "exchangeTxn", "brokerage", "ipft", "other", "sebi", "exchangeTxn", "gstIgst", "stt"}
	if got := chargeKinds(n); !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds %v", got)
	}
	if !eqPtr(n.NetObligation, 17_882_100) {
		t.Fatalf("net %v", n.NetObligation)
	}
	assertReconciles(t, f)
}

// NJ order-level buy: a duplicated "Order No." header column, a "B 330" combined cell, and the net
// total printed negative for a buy.
const njOrderBuyMD = `CONTRACT NOTE CUM TAX INVOICE

NJ INDIA INVEST PRIVATE LIMITED

Name of the Client :

RAVI TESTER

Trade Date :

23/09/2024

| Order No. | Order No. | Order Time | Trade No. | Trade Time Security/Contract Description | Buy (B) / Sell (S) Quantity | Gross Rate/ Trade Price Per unit (in foreign currency) | Gross Rate/ trade price per Unit (Rs) | Brokerage per Unit (Rs) | Net Rate per Unit (Rs) | Closing Rate Per Unit(Rs) ** | Net Total (Before Levies)(Rs.) |
|---|---|---|---|---|---|---|---|---|---|---|---|
| ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 | ICCLCM M 2425721 |
| 10000000484340 15:16:49 8046781 (BAJAJHFL NSE) Bajaj | 10000000484340 15:16:49 8046781 (BAJAJHFL NSE) Bajaj | 10000000484340 15:16:49 8046781 (BAJAJHFL NSE) Bajaj | 10000000484340 15:16:49 8046781 (BAJAJHFL NSE) Bajaj | Housing Finance Limited | B 330 |  | 161.6000 |  | 161.6000 |  | -53328.00 |
| Bajaj Housing Finance Limited Symbol :544252 ISIN : INE377Y01014 Net | Bajaj Housing Finance Limited Symbol :544252 ISIN : INE377Y01014 Net | Bajaj Housing Finance Limited Symbol :544252 ISIN : INE377Y01014 Net | Bajaj Housing Finance Limited Symbol :544252 ISIN : INE377Y01014 Net | Bajaj Housing Finance Limited Symbol :544252 ISIN : INE377Y01014 Net | 330 |  |  |  | 161.6000 |  | -53328.00 |
| Total | 330 @161.6000 = 53328.00 Total Sell : |  |  |  |  |  |  |  |  |  |  |
|  | Description | ICCLCM |  | Total |
| Settlement Number | 2024721 |  |  |
| Pay In/Pay Out Obligation | 53328.00 DR |  | 53328.00 DR |
| Taxable Value Of Supply (Brokerage) | 20.00 DR |  | 20.00 DR |
| Stamp Duty (Rs.) | 8.00 DR |  | 8.00 DR |
| Securities Transactions Tax (Rs.) | 53.00 DR |  | 53.00 DR |
| Net Amount Receivable/Payable By Client | 53409.00 DR |  | 53409.00 DR |
`

func TestNJOrderLevelMergedBlockSingleBuy(t *testing.T) {
	f := mustParseMD(t, njOrderBuyMD)
	n := f.Notes[0]
	if n.TradeDate.Format("2006-01-02") != "2024-09-23" || len(n.Trades) != 1 {
		t.Fatalf("%+v", n)
	}
	tr := n.Trades[0]
	if tr.Side != "buy" || tr.Qty != 330 || tr.Rate != 1_616_000 || tr.Amount != 5_332_800 || tr.ISIN != "INE377Y01014" {
		t.Fatalf("%+v", tr)
	}
	if got := chargeKinds(n); !reflect.DeepEqual(got, []string{"brokerage", "stampDuty", "stt"}) {
		t.Fatalf("kinds %v", got)
	}
	if !eqPtr(n.NetObligation, -5_340_900) {
		t.Fatalf("net %v", n.NetObligation)
	}
	assertReconciles(t, f)
}

// Docling occasionally scrambles the "Settlement Number" row's cells ("Number | 2024722 |
// Settlement |" instead of "Settlement Number | 2024722 |"). A label-only check misses it (the
// first cell is just "Number"), so the settlement number itself was misread as a bogus charge.
func TestScrambledSettlementNumberRowIsNotACharge(t *testing.T) {
	md := strings.Replace(njMD, "| Settlement Number | 2526701 |  |", "| Number | 2526701 | Settlement |", 1)
	f := mustParseMD(t, md)
	for _, c := range f.Notes[0].Charges {
		if c.Name == "Number" {
			t.Fatalf("%+v", f.Notes[0].Charges)
		}
	}
	assertReconciles(t, f)
}

func TestMissingDateIsAnError(t *testing.T) {
	md := "Contract Note\n\n| ISIN | Security Name/ Symbol | Buy | Sell |\n|---|---|---|---|\n"
	if _, err := ParseMarkdown([]byte(md), nil); err == nil {
		t.Fatal("expected an error")
	}
}

func TestLooksLikeContractNote(t *testing.T) {
	if !looksLikeContractNote("CONTRACT NOTE CUM TAX INVOICE") || looksLikeContractNote("Transaction Report") {
		t.Fatal("detection")
	}
	if _, err := ParseMarkdown([]byte("Transaction Report"), nil); err == nil {
		t.Fatal("a report must be rejected")
	}
}

// Docling split an ISIN across a stray space in the per-ISIN summary table's ISIN cell ("INE040A0103
// 4"), so the whole row was rejected (no trades). Whitespace is collapsed out before validating.
func TestSummaryTableISINWithStraySpaceIsRecovered(t *testing.T) {
	md := `CONTRACT NOTE CUM TAX INVOICE

NJ INDIA INVEST PRIVATE LIMITED

Name of the Client :

SPACE ISIN NAME

Trade Date :

26/06/2025

| Security Description | Security Description | BUY | BUY | BUY | BUY | BUY | SELL | SELL | SELL | SELL | SELL | Net Obligation for ISIN (Before Levies) (Rs)* | Net Obligation for ISIN (Before Levies) (Rs)* |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| ISIN | Security Name/Symbol | Quantity Total BUY | WAP (across exchanges) buy | Broker age per Share | WAP after brokerage | Total BUY Value after brokerage | Quantity Total SELL | WAP (across exchanges) sell | Broker age per Share | WAP after brokerage | Total SELL Value after brokerage | Net Quantity | Net Obligation for ISIN |
| INE040A0103 4 | HDFC BANK LTD./500180 |  |  |  |  |  | 26 | 2000.0000 | 0.7692 | 1999.2308 | 51980.00 | -26 | 51980.00 |
`
	f := mustParseMD(t, md)
	if len(f.Notes[0].Trades) != 1 {
		t.Fatalf("%+v", f.Notes[0].Trades)
	}
	tr := f.Notes[0].Trades[0]
	if tr.Side != "sell" || tr.Qty != 26 || tr.Rate != 20_000_000 || tr.ISIN != "INE040A01034" || tr.Symbol != "HDFC BANK LTD." {
		t.Fatalf("%+v", tr)
	}
	if got := cleanISIN("  INE002A01018 "); got != "INE002A01018" {
		t.Fatalf("cleanISIN %q", got)
	}
}

// The text layer fills metadata the Markdown could not (NJ orphans its UCC), without overriding
// what the Markdown resolved.
func TestParseMarkdownMergesTheTextLayer(t *testing.T) {
	layer := "UCC & Client Code : 9990004321\nName of the Client : SOMEONE ELSE\nTrade Date : 01/01/2020\n"
	f, err := ParseMarkdown([]byte(njMD), []byte(layer))
	if err != nil {
		t.Fatal(err)
	}
	n := f.Notes[0]
	if n.ClientCode != "9990004321" || n.Investor != "ASHA TESTER" || n.TradeDate.Format("2006-01-02") != "2025-08-25" {
		t.Fatalf("%+v", n)
	}
}

func TestCellSide(t *testing.T) {
	for in, want := range map[string]string{"B": "buy", "S": "sell", "B 330": "buy", "S -50": "sell", "Bajaj": "", "Symbol": "", "": "", "x": ""} {
		if got := cellSide(in); got != want {
			t.Errorf("cellSide(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStripScripCode(t *testing.T) {
	for in, want := range map[string]string{"ITC LTD./500875": "ITC LTD.", "A/B LTD": "A/B LTD", "PLAIN": "PLAIN"} {
		if got := stripScripCode(in); got != want {
			t.Errorf("stripScripCode(%q) = %q, want %q", in, got, want)
		}
	}
}
