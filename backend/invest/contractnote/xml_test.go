package contractnote

import (
	"reflect"
	"testing"
)

const zerodhaSample = `<contract_note version="0.1">
  <contracts>
    <contract>
      <id>CNT-23/24-000000001</id>
      <name>CONTRACT NOTE CUM BILL</name>
      <timestamp>2023-10-10</timestamp>
      <issuer>
        <name>Zerodha Broking Limited</name>
        <locations><location><name>Zerodha Broking Limited</name></location></locations>
        <identities><identity><name>PAN of Trading Member</name><value>XXX</value></identity></identities>
      </issuer>
      <client>
        <name>ASHA TESTER</name>
        <identities>
          <identity><name>PAN</name><value>ABCDE1234F</value></identity>
          <identity segment_id="Equity / Derivatives"><name>UCC</name><value>ZZ1234</value></identity>
        </identities>
      </client>
      <trades>
        <trade segment_id="NSE-EQ " instrument_id="NSE:JUBLPHARMA - EQ / INE700A01033">
          <id>42756639</id>
          <order_id>1200000017707319</order_id>
          <timestamp>11:58:32</timestamp>
          <exchange>NSE</exchange>
          <type>S</type>
          <quantity>-10</quantity>
          <average_price>424.85</average_price>
          <value>-4248.5</value>
          <charges><charge><name>None</name><value>None</value></charge></charges>
        </trade>
        <trade segment_id="NSE-EQ " instrument_id="NSE:SUMICHEM - EQ / INE258G01013">
          <id>62710652</id>
          <order_id>1300000014657607</order_id>
          <timestamp>11:57:33</timestamp>
          <exchange>NSE</exchange>
          <type>S</type>
          <quantity>-40</quantity>
          <average_price>426.45</average_price>
          <value>-17058.0</value>
        </trade>
      </trades>
      <grandtotals>
        <grandtotal><name>PAY IN / PAY OUT OBLIGATION</name><type>Tax</type><value>-34064.25</value></grandtotal>
        <grandtotal><name>Brokerage</name><type>Charge</type><value>0.01</value></grandtotal>
        <grandtotal><name>Exchange Transaction Charges</name><type>Charge</type><value>1.11</value></grandtotal>
        <grandtotal><name>Clearing Charges</name><type>Charge</type><value>0.0</value></grandtotal>
        <grandtotal><name>Integrated GST</name><type>Tax</type><value>0.21</value></grandtotal>
        <grandtotal><name>Central GST</name><type>Tax</type><value>0.00</value></grandtotal>
        <grandtotal><name>Stamp Duty</name><type>Tax</type><value>0.00</value></grandtotal>
        <grandtotal><name>Net amount Receivable by Client / (Payable by Client)</name><type>Net</type><value>-34028.86</value></grandtotal>
        <grandtotal><name>Securities Transaction Tax</name><type>Tax</type><value>34.00</value></grandtotal>
      </grandtotals>
    </contract>
  </contracts>
</contract_note>`

func TestXMLParsesContractIntoOneNote(t *testing.T) {
	f, err := parseZerodhaXML([]byte(zerodhaSample))
	if err != nil {
		t.Fatal(err)
	}
	if f.Broker != "zerodha" || len(f.Notes) != 1 {
		t.Fatalf("broker %q notes %d", f.Broker, len(f.Notes))
	}
	n := f.Notes[0]
	if n.Investor != "ASHA TESTER" || n.ClientCode != "ZZ1234" || n.PAN != "ABCDE1234F" ||
		n.ContractNo != "CNT-23/24-000000001" || n.TradeDate.Format("2006-01-02") != "2023-10-10" {
		t.Fatalf("%+v", n)
	}
	if len(n.Trades) != 2 {
		t.Fatalf("%+v", n.Trades)
	}
	tr := n.Trades[0]
	if tr.Symbol != "JUBLPHARMA" || tr.ISIN != "INE700A01033" || tr.Side != "sell" || tr.Qty != 10 ||
		tr.Rate != 4_248_500 || tr.Amount != 424_850 || tr.Exchange != "NSE" ||
		tr.OrderNo != "1200000017707319" || tr.TradeRef != "42756639" {
		t.Fatalf("%+v", tr)
	}
	// Zero-value and total lines are excluded; the rest keep their kinds.
	if got := chargeKinds(n); !reflect.DeepEqual(got, []string{"brokerage", "exchangeTxn", "gstIgst", "stt"}) {
		t.Fatalf("kinds %v", got)
	}
	if n.Charges[3].Paise != 3_400 || n.Charges[3].Deductible || !n.Charges[0].Deductible || n.Charges[0].Split != SplitEvenly {
		t.Fatalf("%+v", n.Charges)
	}
	if !eqPtr(n.NetObligation, -3_402_886) || !eqPtr(n.Obligation, -3_406_425) {
		t.Fatalf("net %v obligation %v", n.NetObligation, n.Obligation)
	}
}

func TestSplitInstrument(t *testing.T) {
	if s, i := splitInstrument("NSE:JUBLPHARMA - EQ / INE700A01033"); s != "JUBLPHARMA" || i != "INE700A01033" {
		t.Fatalf("%q %q", s, i)
	}
	if s, i := splitInstrument("BSE:XYZ"); s != "XYZ" || i != "" {
		t.Fatalf("%q %q", s, i)
	}
}

func TestXMLRejectsOtherXML(t *testing.T) {
	if _, err := parseZerodhaXML([]byte("<ENVELOPE></ENVELOPE>")); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := parseZerodhaXML([]byte("<contract_note><contracts>")); err == nil {
		t.Fatal("malformed XML must error")
	}
}

func TestXMLSkipsUnreadableDateWithWarning(t *testing.T) {
	f, err := parseZerodhaXML([]byte(`<contract_note><contracts><contract><id>X1</id><timestamp>soon</timestamp></contract></contracts></contract_note>`))
	if err != nil || len(f.Notes) != 0 || len(f.Warnings) != 1 {
		t.Fatalf("%+v %v", f, err)
	}
}
