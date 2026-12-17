package brokermail

import (
	"errors"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

const (
	zerodhaFrom    = "Zerodha <no-reply@zerodha.net>"
	zerodhaSubject = "Funds withdrawal processed"
	zerodhaBody    = "Dear Client (ZZ1234),\nYour withdrawal request of Rs. 25,000.00 has been processed. The amount has been transferred to your bank account XXXXXX1234 on 05-11-2026. It may take up to 24 hours to reflect.\n"

	growwFrom    = "Groww <noreply@groww.in>"
	growwSubject = "Money withdrawn to your bank"
	growwBody    = "Hi Asha,\nYour withdrawal of ₹12,500 has been credited to HDFC Bank ****5678 on 5 Nov 2026.\nUCC: AB5678"

	synthFrom    = "Synth Securities <ops@synthsecurities.example>"
	synthSubject = "Quarterly settlement of your running account"
	synthBody    = "As per SEBI guidelines, your running account has been settled on 03/10/2026. Funds of Rs 7,812.50 have been transferred to your bank account ending 4321."

	noAmountBody = "Dear Client (ZZ1234),\nYour withdrawal request has been processed and the funds will be credited to your bank account soon."

	bankFrom    = "HDFC Bank <alerts@hdfcbank.net>"
	bankSubject = "Credit alert"
	bankBody    = "Rs 25,000.00 credited to a/c XX1234 on 05-11-26 by NEFT from ZERODHA BROKING LTD"

	newsletterSubject = "Markets this week"
	newsletterBody    = "Zerodha Varsity: learn about options. Read our latest blog on index funds."

	ledgerText = "Synth Broking Ltd\nClient Ledger Statement\nClient Code: ZZ1234\nPeriod: 01/07/2026 to 30/09/2026\n\n" +
		"Date        Particulars                  Debit      Credit     Balance\n" +
		"01/07/2026  Opening Balance                                    1,000.00 Cr\n" +
		"15/07/2026  Funds received               0.00       10,000.00  11,000.00 Cr\n" +
		"20/08/2026  Bill for trades              5,026.00   0.00       5,974.00 Cr\n" +
		"Closing Balance   5,974.00 Cr\n"

	csvNegParen = "Date,Particulars,Debit,Credit,Balance\n" +
		"01-09-2026,Opening Balance,,,0.00\n" +
		"12-09-2026,Bill for trades,1200.50,,(1200.50)\n" +
		"30-09-2026,Closing Balance,,,(1,200.50)\n"
	csvNegMinus = "Date,Particulars,Debit,Credit,Balance\n" +
		"12-09-2026,Bill for trades,1200.50,,−1,200.50\n" +
		"30-09-2026,Closing Balance,,,−1,200.50\n"
	balanceAsOn = "Account: AB5678\nBalance as on 15-10-2026 : Rs. 300.00 Dr\n"
	noClosing   = "Client Ledger Statement\nClient Code: ZZ1234\n01/07/2026 Funds received 10,000.00\n"
)

func TestIsPayout(t *testing.T) {
	tests := []struct {
		name          string
		from, sub, bd string
		want          bool
	}{
		{"zerodha", zerodhaFrom, zerodhaSubject, zerodhaBody, true},
		{"groww", growwFrom, growwSubject, growwBody, true},
		{"synth securities", synthFrom, synthSubject, synthBody, true},
		{"bank credit alert naming a broker", bankFrom, bankSubject, bankBody, false},
		{"newsletter without payout words", zerodhaFrom, newsletterSubject, newsletterBody, false},
		{"payout words but no broker", "Shop <hello@shop.example>", "Your withdrawal", "Your withdrawal of Rs 100 is done.", false},
		{"no-reply with only domain", "no-reply@upstox.com", "Payout processed", "Your payout of Rs 100 is done.", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPayout(tc.from, tc.sub, tc.bd); got != tc.want {
				t.Fatalf("IsPayout = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParsePayout(t *testing.T) {
	tests := []struct {
		name string
		from string
		text string
		want Payout
	}{
		{"zerodha", zerodhaFrom, zerodhaSubject + "\n" + zerodhaBody,
			Payout{"zerodha", 2500000, day(2026, 11, 5), "1234", "ZZ1234", "zerodha"}},
		{"groww", growwFrom, growwSubject + "\n" + growwBody,
			Payout{"groww", 1250000, day(2026, 11, 5), "5678", "AB5678", "groww"}},
		{"generic running account", synthFrom, synthSubject + "\n" + synthBody,
			Payout{contractnote.BrokerSlug("Synth Securities"), 781250, day(2026, 10, 3), "4321", "", "generic"}},
		{"domain only sender", "no-reply@upstox.com", "Payout processed\nYour payout of INR 1,00,000 was credited on 2026-11-05 to a/c no 123456789012. Client ID: AB5678",
			Payout{"upstox", 10000000, day(2026, 11, 5), "9012", "AB5678", "generic"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePayout(tc.from, tc.text)
			if err != nil {
				t.Fatal(err)
			}
			if *got != tc.want {
				t.Fatalf("got %+v\nwant %+v", *got, tc.want)
			}
		})
	}
	if got, _ := ParsePayout(synthFrom, synthSubject+"\n"+synthBody); got.Broker != "synth securities" {
		t.Fatalf("broker slug %q", got.Broker)
	}
}

func TestParsePayoutErrors(t *testing.T) {
	if _, err := ParsePayout(zerodhaFrom, zerodhaSubject+"\n"+noAmountBody); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("no amount: err = %v, want ErrUnreadable", err)
	}
	if _, err := ParsePayout(bankFrom, bankSubject+"\n"+bankBody); !errors.Is(err, ErrNotPayout) {
		t.Fatalf("bank alert: err = %v, want ErrNotPayout", err)
	}
	if _, err := ParsePayout(zerodhaFrom, newsletterSubject+"\n"+newsletterBody); !errors.Is(err, ErrNotPayout) {
		t.Fatalf("newsletter: err = %v, want ErrNotPayout", err)
	}
	// A readable payout with no date leaves PaidOn zero.
	p, err := ParsePayout(zerodhaFrom, "Payout\nYour payout of Rs. 500 has been processed.")
	if err != nil || !p.PaidOn.IsZero() || p.AmountPaise != 50000 {
		t.Fatalf("no date: %+v, %v", p, err)
	}
}

func TestFindDates(t *testing.T) {
	want := day(2026, 11, 5)
	for _, s := range []string{
		"05-11-2026", "05/11/2026", "2026-11-05", "5 Nov 2026", "05-Nov-2026",
		"Nov 5, 2026", "5th November 2026", "5.11.2026", "05-11-26",
	} {
		h := findDates("on " + s + " ok")
		if len(h) != 1 || !h[0].t.Equal(want) {
			t.Errorf("%q -> %+v", s, h)
		}
	}
	if h := findDates("31/02/2026 and 13/13/2026"); len(h) != 0 {
		t.Errorf("invalid dates accepted: %+v", h)
	}
}

func TestParseFunds(t *testing.T) {
	tests := []struct {
		name string
		text string
		want Funds
	}{
		{"text ledger", ledgerText, Funds{day(2026, 9, 30), 597400, "ZZ1234", "synth broking"}},
		{"csv parentheses", csvNegParen, Funds{day(2026, 9, 30), -120050, "", ""}},
		{"csv unicode minus", csvNegMinus, Funds{day(2026, 9, 30), -120050, "", ""}},
		{"balance as on", balanceAsOn, Funds{day(2026, 10, 15), -30000, "", ""}},
		{"zerodha funds statement", "Zerodha Broking Ltd\nFunds Statement\nClient ID: ZZ1234\nNet Balance: ₹ 5,000 Cr\nas on 5th November 2026", Funds{day(2026, 11, 5), 500000, "ZZ1234", "zerodha"}},
		{"separate cr/dr column", "Closing Balance,,,5974.00,Cr\nStatement as of 2026-09-30", Funds{day(2026, 9, 30), 597400, "", ""}},
		{"last dated row", "Date\tParticulars\tBalance\n01-09-2026\tFunds in\t100.00\n10-09-2026\tClosing Balance\t-40.00", Funds{day(2026, 9, 10), -4000, "", ""}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseFunds(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			if *got != tc.want {
				t.Fatalf("got %+v\nwant %+v", *got, tc.want)
			}
		})
	}
}

func TestParseFundsNotFunds(t *testing.T) {
	for name, text := range map[string]string{
		"no closing":      noClosing,
		"empty":           "",
		"closing no date": "Closing Balance 100.00 Cr",
	} {
		if _, err := ParseFunds(text); !errors.Is(err, ErrNotFunds) {
			t.Errorf("%s: err = %v, want ErrNotFunds", name, err)
		}
	}
}

func TestIsFundsStatement(t *testing.T) {
	tests := []struct {
		file, subject string
		want          bool
	}{
		{"Funds_Statement_ZZ1234.pdf", "", true},
		{"ledger-statement-Q2.pdf", "", true},
		{"attachment.pdf", "Quarterly settlement of running account", true},
		{"Client_Ledger.csv", "", true},
		{"Statement_of_Account_1234.pdf", "Your statement", false},
		{"ContractNote_05112026.pdf", "", false},
		{"CAS_Nov2026.pdf", "", false},
	}
	for _, tc := range tests {
		if got := IsFundsStatement(tc.file, tc.subject); got != tc.want {
			t.Errorf("IsFundsStatement(%q, %q) = %v, want %v", tc.file, tc.subject, got, tc.want)
		}
	}
}

// A broker's market digest names "withdrawal" in passing and prints share prices: no payout is read
// from it (prod 2026-12-02: a share price became a ₹3,450 payout).
func TestDigestIsNotAPayout(t *testing.T) {
	body := "Markets Digest\n\n02 December 2026\n\nSensex 83,630.69\n\n" +
		"FPIs saw net withdrawal from equities this month, the third in a row, amid global worries and a weaker rupee " +
		"that kept foreign desks cautious through the week; analysts expect flows to steady once results season ends.\n\n" +
		"Top Gainers\n\nNIFTY 50\n\nSynthetic Retail\n\nRs 3,450.00\n\n▲ 3.76%\n\nSynthetic Ports\n\nRs 1,904.00\n"
	if p, err := ParseKnownPayout("Groww <noreply@groww.in>", "Forex reserves up, and more\n"+body); err == nil {
		t.Fatalf("read a payout of %d from a digest", p.AmountPaise)
	}
}
