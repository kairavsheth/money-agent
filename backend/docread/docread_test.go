package docread

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/router"
)

// Synthetic sender, subject and file names shaped like the prod backlog (no real ones).
func TestClassifyRules(t *testing.T) {
	cases := []struct {
		in   Input
		want string
	}{
		// trades: exchange and broker mails
		{Input{From: "nse-direct@nse.co.in", Subject: "Trades executed at NSE"}, Trades},
		{Input{From: "noreply@bseindia.com", Subject: "Details of your BSE trade on 12-Nov-2026"}, Trades},
		{Input{From: "nse-direct@nse.co.in", FileName: "trade_details_XX12.pdf"}, Trades},
		// balance reports: only the exchanges send these (a broker mail naming one is left to its other rules)
		{Input{From: "nse-alerts@nse.co.in", Subject: "Funds / Securities Balance as on 31-Oct-2026"}, BalanceReport},
		{Input{From: "info@bseindia.com", Subject: "Funds/Securities balance reported by your broker"}, BalanceReport},
		{Input{From: "noreply@groww.in", Subject: "Funds / Securities Balance"}, ""},
		// broker ledgers
		{Input{From: "statements@njindiaonline.in", FileName: "LDWK_7700123.pdf"}, BrokerLedger},
		{Input{From: "no-reply@reportsmailer.zerodha.net", FileName: "XX0912-funds.pdf"}, BrokerLedger},
		{Input{From: "statements@njindiaonline.in", Subject: "Retention statement of funds"}, BrokerLedger},
		// holdings
		{Input{From: "no-reply@reportsmailer.zerodha.net", FileName: "GX6889-securities.pdf"}, Holdings},
		{Input{From: "statements@njindiaonline.in", FileName: "ROS_7700123.pdf"}, Holdings},
		{Input{From: "statements@njindiaonline.in", FileName: "SOA_7700123.pdf"}, Holdings},
		// market kinds need a market sender
		{Input{From: "billing@shop.example", Subject: "Trades executed"}, ""},
		// purchases
		{Input{From: "Akasa <invoice@travel.example>", Subject: "Tax Invoice 091XX0626001"}, Invoice},
		{Input{From: "billing@brickworks.example", Subject: "Store Purchase Invoice Copy"}, Invoice},
		{Input{From: "orders@shop.example", Subject: "Your order", FileName: "bill of supply.pdf"}, Invoice},
		{Input{From: "pay@bank.example", Subject: "Payment receipt for your transfer"}, Receipt},
		{Input{From: "pay@bank.example", Subject: "Account to Account transfer advice"}, Receipt},
		{Input{From: "pay@bank.example", FileName: "FT12345678.pdf"}, Receipt},
		// dividend and tax
		{Input{From: "noreply@in.mpms.mufg.com", Subject: "Synthetic Paints Limited - Dividend Credit Intimation"}, Dividend},
		{Input{From: "noreply@registrar.example", Subject: "Final dividend 2026-27 - TDS certificate"}, TDSCert},
		{Input{From: "noreply@registrar.example", Subject: "Form 16A for interim dividend"}, TDSCert},
		// nothing
		{Input{From: "friend@mail.example", Subject: "photos", FileName: "trip.pdf"}, ""},
	}
	for _, c := range cases {
		got, _ := ClassifyRules(c.in)
		if got != c.want {
			t.Errorf("%+v: got %q, want %q", c.in, got, c.want)
		}
	}
	// First-page words name a file the mail doesn't.
	if got, ok := ClassifyRules(Input{From: "a@b.example", Subject: "attached", Text: "PAYMENT RECEIPT\nReceipt No : R-1"}); !ok || got != Receipt {
		t.Errorf("first page: %q", got)
	}
}

func TestSchemasCompile(t *testing.T) {
	if err := router.CheckSchema(ClassifySchema); err != nil {
		t.Fatalf("classify: %v", err)
	}
	for g, s := range Schemas {
		if err := router.CheckSchema(s); err != nil {
			t.Fatalf("%s: %v", g, err)
		}
	}
	if Extracts(GroupDividend) {
		t.Fatal("dividends are read in code, never by a model")
	}
}

const invoiceText = "TAX INVOICE\nBRICKWORKS TOYS PRIVATE LIMITED\nBill No : BWT-XX0417\nDate : 25-Nov-2026\n" +
	"Star Cruiser Mini Build 1 399.00\nSpace Rover Mini Build 1 399.00\nINVOICE TOTAL : 798.00\n" +
	"BY Points 271.00\nBY CreditCard 527.00\nCard No.: XX4321\n"

// A reading is checked against the text: an amount or name the text doesn't print is refused.
func TestReadingCheckedAgainstText(t *testing.T) {
	good := json.RawMessage(`{"seller": "BRICKWORKS TOYS PRIVATE LIMITED", "invoice_no": "BWT-XX0417", "order_ref": null,
		"date": "25-Nov-2026", "total": "798.00",
		"items": [{"description": "Star Cruiser Mini Build", "quantity": "1", "amount": "399.00"}],
		"paid": [{"method": "points", "amount": "271.00", "last4": null}, {"method": "card", "amount": "527.00", "last4": "4321"}],
		"summary": "Toy sets", "confidence": 0.9}`)
	if err := router.CheckOutput(nil, "pdf_extract", Schemas[GroupPurchase], invoiceText, good); err != nil {
		t.Fatalf("good reading refused: %v", err)
	}
	for _, bad := range []string{
		strings.Replace(string(good), `"total": "798.00"`, `"total": "897.00"`, 1),
		strings.Replace(string(good), `"BRICKWORKS TOYS PRIVATE LIMITED"`, `"ACME TOYS"`, 1),
	} {
		if err := router.CheckOutput(nil, "pdf_extract", Schemas[GroupPurchase], invoiceText, json.RawMessage(bad)); err == nil {
			t.Fatalf("invented value accepted: %s", bad)
		}
	}
	p, err := ParsePurchase(good)
	if err != nil {
		t.Fatal(err)
	}
	if p.TotalPaise != 79800 || len(p.Paid) != 2 || p.Paid[1].Last4 != "4321" || p.Date == nil || p.Date.Format("2006-01-02") != "2026-11-25" {
		t.Fatalf("parsed: %+v", p)
	}
	if a := p.amounts(); len(a) != 1 || a[0] != 52700 {
		t.Fatalf("the payment to look for is the card part: %v", a)
	}
	// Paid parts adding up to more than the total are refused.
	over := strings.Replace(string(good), `"amount": "527.00"`, `"amount": "927.00"`, 1)
	if _, err := ParsePurchase(json.RawMessage(over)); err == nil {
		t.Fatal("paid more than the total")
	}
	// Low confidence is refused.
	low := strings.Replace(string(good), `"confidence": 0.9`, `"confidence": 0.3`, 1)
	if _, err := ParsePurchase(json.RawMessage(low)); err == nil {
		t.Fatal("low confidence accepted")
	}
}

func TestParseDay(t *testing.T) {
	want := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	for _, s := range []string{"2026-11-25", "25/11/2026", "25-11-2026", "25-Nov-2026", "25 Nov 2026", "Nov 25, 2026"} {
		d, ok := ParseDay(s)
		if !ok || !d.Equal(want) {
			t.Errorf("%q: %v %v", s, d, ok)
		}
	}
	if _, ok := ParseDay("someday"); ok {
		t.Error("nonsense parsed")
	}
}

func TestParseFundsSign(t *testing.T) {
	f, err := ParseFunds(json.RawMessage(`{"broker": "SYNTHETIC BROKING", "client_code": "7700123", "as_of": "07/11/2026",
		"closing": "3,749.60", "side": "debit", "confidence": 0.9}`))
	if err != nil {
		t.Fatal(err)
	}
	if f.ClosingPaise != -374960 || f.AsOf.Format("2006-01-02") != "2026-11-07" {
		t.Fatalf("funds: %+v", f)
	}
}

func TestHeadTailKeepsClosingBalance(t *testing.T) {
	text := "HEADER\n" + strings.Repeat("line of ledger\n", 2000) + "Closing balance 3,749.60\n"
	got := HeadTail(text, 2000)
	if !strings.HasPrefix(got, "HEADER") || !strings.Contains(got, "Closing balance 3,749.60") || len(got) > 2100 {
		t.Fatalf("head/tail: %d bytes", len(got))
	}
}

func TestMailedTradeDate(t *testing.T) {
	for mailed, want := range map[string]string{
		"2026-12-04T21:08:23Z": "2026-12-04", // 2:38 AM IST the next day
		"2026-04-23T17:45:43Z": "2026-04-23", // 11:15 PM IST
	} {
		m, _ := time.Parse(time.RFC3339, mailed)
		if got := MailedTradeDate(m).Format("2006-01-02"); got != want {
			t.Errorf("%s: %s, want %s", mailed, got, want)
		}
	}
}
