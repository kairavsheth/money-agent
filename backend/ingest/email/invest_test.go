package email

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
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
	// The trades leave -10 JUBLPHARMA (no purchase on record), the statement 3: a mismatch. SUMICHEM
	// is -40 against 0: another.
	if n := w.count(`SELECT count(*) FROM inbox_item WHERE kind = 'holdings_mismatch' AND status = 'open'`); n != 2 {
		t.Fatalf("mismatches %d", n)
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
	if title != "Which account is this emailed contract note for?" {
		t.Fatalf("title %q", title)
	}
}
