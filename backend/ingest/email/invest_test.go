package email

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/secrets"
)

// A synthetic contract note in a broker's XML export: two sales for client code ZZ1234.
const noteXML = `<contract_note version="0.1">
  <contracts>
    <contract>
      <id>CNT-26/27-000000001</id>
      <name>CONTRACT NOTE CUM BILL</name>
      <timestamp>2026-11-10</timestamp>
      <issuer><name>Zerodha Broking Limited</name></issuer>
      <client>
        <name>ASHA TESTER</name>
        <identities>
          <identity><name>PAN</name><value>ABCDE1234F</value></identity>
          <identity segment_id="Equity / Derivatives"><name>UCC</name><value>ZZ1234</value></identity>
        </identities>
      </client>
      <trades>
        <trade segment_id="NSE-EQ " instrument_id="NSE:JUBLPHARMA - EQ / INE700A01033">
          <id>42756639</id><order_id>1200000017707319</order_id><timestamp>11:58:32</timestamp>
          <exchange>NSE</exchange><type>S</type><quantity>-10</quantity><average_price>424.85</average_price><value>-4248.5</value>
        </trade>
        <trade segment_id="NSE-EQ " instrument_id="NSE:SUMICHEM - EQ / INE258G01013">
          <id>62710652</id><order_id>1300000014657607</order_id><timestamp>11:57:33</timestamp>
          <exchange>NSE</exchange><type>S</type><quantity>-40</quantity><average_price>426.45</average_price><value>-17058.0</value>
        </trade>
      </trades>
      <grandtotals>
        <grandtotal><name>PAY IN / PAY OUT OBLIGATION</name><type>Tax</type><value>21306.50</value></grandtotal>
        <grandtotal><name>Brokerage</name><type>Charge</type><value>0.01</value></grandtotal>
        <grandtotal><name>Exchange Transaction Charges</name><type>Charge</type><value>1.11</value></grandtotal>
        <grandtotal><name>Integrated GST</name><type>Tax</type><value>0.21</value></grandtotal>
        <grandtotal><name>Securities Transaction Tax</name><type>Tax</type><value>21.00</value></grandtotal>
        <grandtotal><name>Net amount Receivable by Client / (Payable by Client)</name><type>Net</type><value>21284.17</value></grandtotal>
      </grandtotals>
    </contract>
  </contracts>
</contract_note>`

// A synthetic CDSL statement: the Zerodha account's client id isn't the registry's last four
// digits (those are the broker's client code), so the participant's name matches it.
const cdslText = `
            Central Depository Services (India) Limited
            CONSOLIDATED ACCOUNT STATEMENT
 Statement for the period from 01-Nov-2026 to 30-Nov-2026
 Name : ASHA TESTER
 PAN : ABCDE1234F

 BO ID : 1208160012345678
 DP Name : ZERODHA BROKING LIMITED
 ISIN          Security                      Current Bal   Price    Value
 INE258G01013  SUMITOMO TEST CHEMICAL LTD    0             400.00   0.00
 INE700A01033  JUBILANT TEST PHARMA LTD      3             420.00   1,260.00
`

func TestInvestmentDocumentsFromEmail(t *testing.T) {
	w := setup(t, false)
	ctx := context.Background()
	var demat household.Account
	w.must(db.AsMember(ctx, w.d.App, w.hh, w.me, func(tx pgx.Tx) (err error) {
		demat, err = household.CreateAccount(ctx, tx, w.hh, w.me, household.Account{Kind: "demat", Institution: "Zerodha", Last4: str("1234")})
		return
	}))

	res := w.receive("kairav@mail.example.in", buildMail("noreply@zerodha.example", "Combined Contract Note for 10-11-2026",
		textPart("Please find attached your contract note.\r\n"),
		filePart("CN_ZZ1234.xml", "application/xml", []byte(noteXML))))
	if len(res.Attachments) != 1 || res.Attachments[0].Status != "imported" {
		t.Fatalf("contract note: %+v", res.Attachments)
	}
	if n := w.count(`SELECT count(*) FROM contract_note WHERE registry_id = $1`, demat.ID); n != 1 {
		t.Fatalf("notes %d", n)
	}
	if n := w.count(`SELECT count(*) FROM email_attachment WHERE registry_id = $1 AND detail->>'document' = 'contract_note'`, demat.ID); n != 1 {
		t.Fatal("attachment detail")
	}

	res = w.receive("kairav@mail.example.in", buildMail("ecas@cdslstatement.example", "CDSL CAS for November 2026",
		textPart("Your Consolidated Account Statement is attached.\r\n"),
		filePart("CAS_NOV.txt", "text/plain", []byte(cdslText))))
	if len(res.Attachments) != 1 || res.Attachments[0].Status != "imported" {
		t.Fatalf("cas: %+v", res.Attachments)
	}
	// The first statement is where the records start: nothing to compare it with yet (the sale with
	// no purchase on record is the missing_acquisition item's question, not this one).
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'holdings_mismatch' AND status = 'open'`); n != 0 {
		t.Fatalf("mismatches %d", n)
	}

	// The broker's quarterly funds statement is checked against the funds account the note made.
	funds := "Client Code,ZZ1234\nDate,Particulars,Debit,Credit,Balance\n" +
		"01-07-2026,Opening Balance,,,0.00\n30-09-2026,Closing Balance,,,\"12,345.00\"\n"
	res = w.receive("kairav@mail.example.in", buildMail("noreply@zerodha.example", "Quarterly settlement of running account",
		textPart("Your funds statement is attached.\r\n"),
		filePart("Funds_Statement_ZZ1234.csv", "text/csv", []byte(funds))))
	if len(res.Attachments) != 1 || res.Attachments[0].Status != "imported" {
		t.Fatalf("funds statement: %+v", res.Attachments)
	}
	if n := w.count(`SELECT count(*) FROM funds_statement WHERE as_of = '2026-09-30' AND closing_paise = 1234500`); n != 1 {
		t.Fatalf("funds statements %d", n)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch' AND status = 'open'`); n != 1 {
		t.Fatalf("funds mismatches %d", n)
	}

	// A payout email (no attachment) is read by the daily run.
	w.receive("kairav@mail.example.in", buildMail("Zerodha <no-reply@zerodha.example>", "Funds withdrawal processed",
		textPart("Dear Client (ZZ1234),\r\nYour withdrawal request of Rs. 25,000.00 has been processed. The amount has been "+
			"transferred to your bank account XXXXXX2210 on 13-11-2026.\r\n")))
	st, err := invest.ReadPayoutEmails(ctx, w.d.Sys, w.hh, nil, time.Date(2025, 12, 10, 0, 0, 0, 0, time.UTC), 50) // the mails are dated 1 Dec 2025
	w.must(err)
	if st.Payouts != 1 || w.count(`SELECT count(*) FROM broker_payout WHERE amount_paise = 2500000 AND bank_last4 = '2210'
		AND client_code = 'ZZ1234' AND funds_registry_id IS NOT NULL`) != 1 {
		t.Fatalf("payout %+v", st)
	}

	// A contract note for an account that isn't in the registry asks which account it is.
	other := []byte(strings.ReplaceAll(noteXML, "ZZ1234", "QQ9876"))
	res = w.receive("kairav@mail.example.in", buildMail("noreply@otherbroker.example", "Contract Note 11-11-2026",
		textPart("Attached.\r\n"), filePart("CN.xml", "application/xml", other)))
	if res.Attachments[0].Status != "unmatched" {
		t.Fatalf("other: %+v", res.Attachments)
	}
	var title string
	w.must(w.d.Sys.QueryRow(ctx, `SELECT title FROM inbox_item WHERE kind = 'statement_unmatched'`).Scan(&title))
	if title != "Which account is this emailed contract note for? (CN.xml from otherbroker)" {
		t.Fatalf("title %q", title)
	}
}

// A synthetic AIS text layer.
const aisText = `Annual Information Statement (AIS)
Financial Year 2025-26  Assessment Year 2026-27
PAN ABCDE1234F
Part B2 Information relating to specified financial transaction (SFT)
1 SFT-015 Dividend income ITC LIMITED (AAACI5678D) 1 850.00
`

func TestAISFromEmail(t *testing.T) {
	w := setup(t, false)
	res := w.receive("kairav@mail.example.in", buildMail("insight@incometax.example", "Annual Information Statement for FY 2025-26",
		textPart("Your AIS is attached.\r\n"),
		filePart("AIS_2025-26.txt", "text/plain", []byte(aisText))))
	if len(res.Attachments) != 1 || res.Attachments[0].Status != "imported" {
		t.Fatalf("ais: %+v", res.Attachments)
	}
	if n := w.count(`SELECT count(*) FROM ais_line WHERE member_id = $1 AND fy = '2025-26'`, w.me); n != 1 {
		t.Fatalf("lines %d", n)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'ais_mismatch' AND status = 'open'`); n != 1 {
		t.Fatalf("cards %d", n)
	}
}

// A depository CAS whose demat account isn't on file, carrying a member's PAN, registers the account
// for that member and imports it; without a known PAN it asks, with "Add the account" on the card.
func TestCASAddsUnknownDematAccount(t *testing.T) {
	w := setup(t, true)
	ctx := context.Background()
	mail := buildMail("ecas@cdslstatement.example", "CDSL CAS for November 2026",
		textPart("Your Consolidated Account Statement is attached.\r\n"), filePart("CAS_NOV.txt", "text/plain", []byte(cdslText)))

	// The statement's PAN isn't anyone's yet: it can't be placed.
	res := w.receive("kairav@mail.example.in", mail)
	if res.Attachments[0].Status != "unmatched" {
		t.Fatalf("unknown PAN: %+v", res.Attachments)
	}
	if n := w.count(`SELECT count(*) FROM account_registry WHERE kind = 'demat'`); n != 0 {
		t.Fatalf("demat accounts %d", n)
	}

	// Kairav's details carry the PAN: "Try again" registers the Zerodha account and imports it.
	w.must(secrets.Save(ctx, w.d.Sys, w.in.SecretsKey, w.me, secrets.Identity{LegalName: "Kairav Test", DOB: "1999-01-01", PAN: "ABCDE1234F"}))
	r, err := w.in.Import(ctx, w.hh, w.me, res.Attachments[0].ID, Options{})
	w.must(err)
	if r.Status != "imported" {
		t.Fatalf("retry: %+v", r)
	}
	if n := w.count(`SELECT count(*) FROM account_registry WHERE kind = 'demat' AND last4 = '5678'
		AND institution = 'ZERODHA BROKING LIMITED' AND legal_owner_member_id = $1`, w.me); n != 1 {
		t.Fatalf("registered demat %d", n)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'statement_unmatched' AND status = 'open'`); n != 0 {
		t.Fatalf("card still open %d", n)
	}
}

// A funds statement isn't compared with the books while a contract note is still waiting to be read:
// the books lack its trades, so a gap would only be noise (Kairav 2026-12-15, NJ settlement letters
// said ₹0 while the books held pay-ins whose trades were in unread notes). Once the note is in, the
// check asks.
func TestFundsCheckWaitsForContractNotes(t *testing.T) {
	w := setup(t, false)
	ctx := context.Background()
	w.must(db.AsMember(ctx, w.d.App, w.hh, w.me, func(tx pgx.Tx) error {
		_, err := household.CreateAccount(ctx, tx, w.hh, w.me, household.Account{Kind: "demat", Institution: "Zerodha", Last4: str("1234")})
		return err
	}))
	if res := w.receive("kairav@mail.example.in", buildMail("noreply@zerodha.example", "Combined Contract Note for 10-11-2026",
		textPart("attached"), filePart("CN_ZZ1234.xml", "application/xml", []byte(noteXML)))); res.Attachments[0].Status != "imported" {
		t.Fatalf("note: %+v", res.Attachments)
	}
	locked := w.receive("kairav@mail.example.in", buildMail("noreply@zerodha.example", "Contract Note for 11-11-2026",
		textPart("attached"), filePart("CN_ZZ1234_11.pdf", "application/pdf", fixture(t, "../contractnotes/nj_note_locked.pdf")))).Attachments[0]
	if locked.Status != "locked" {
		t.Fatalf("locked note: %+v", locked)
	}
	funds := "Client Code,ZZ1234\nDate,Particulars,Debit,Credit,Balance\n" +
		"01-07-2026,Opening Balance,,,0.00\n30-09-2026,Closing Balance,,,\"12,345.00\"\n"
	if res := w.receive("kairav@mail.example.in", buildMail("noreply@zerodha.example", "Quarterly settlement of running account",
		textPart("attached"), filePart("Funds_Statement_ZZ1234.csv", "text/csv", []byte(funds)))); res.Attachments[0].Status != "imported" {
		t.Fatalf("funds statement: %+v", res.Attachments)
	}
	if n := w.count(`SELECT count(*) FROM funds_statement WHERE closing_paise = 1234500`); n != 1 {
		t.Fatal("statement kept")
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch' AND status = 'open'`); n != 0 {
		t.Fatal("no question while a contract note waits")
	}
	// The note is read (here: given up on); the next check asks.
	if _, err := w.d.Sys.Exec(ctx, `UPDATE email_attachment SET status = 'ignored' WHERE id = $1`, locked.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := invest.ReconcileFunds(ctx, w.d.Sys, w.hh, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch' AND status = 'open'`); n != 1 {
		t.Fatal("asked once nothing waits")
	}
	// A later statement that still disagrees replaces the question: one card per funds account.
	later := "Client Code,ZZ1234\nDate,Particulars,Debit,Credit,Balance\n" +
		"01-10-2026,Opening Balance,,,0.00\n31-10-2026,Closing Balance,,,\"2,345.00\"\n"
	if res := w.receive("kairav@mail.example.in", buildMail("noreply@zerodha.example", "Weekly settlement of running account",
		textPart("attached"), filePart("Funds_Statement_ZZ1234_oct.csv", "text/csv", []byte(later)))); res.Attachments[0].Status != "imported" {
		t.Fatalf("later statement: %+v", res.Attachments)
	}
	if _, err := invest.ReconcileFunds(ctx, w.d.Sys, w.hh, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch' AND status = 'open' AND payload->>'as_of' = '2026-10-31'`); n != 1 ||
		w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'funds_mismatch' AND status = 'open'`) != 1 {
		t.Fatal("only the latest statement is asked about")
	}
}
