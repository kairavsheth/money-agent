package contractnote

import "testing"

func TestTextLayerLabelValueAndGluedForms(t *testing.T) {
	// A text layer's value after the colon, and glued in front of the label.
	text := `NJ INDIA INVEST PRIVATE LIMITED
900123CONTRACT NOTE NO :
Name of the Client : ASHA KUMARI TESTER
UCC & Client Code :
Trade Date : 25/08/2025
PAN of Client : AA1234B`
	meta := metaFromTextLayer(text)
	if meta.broker != "nj" || meta.investor != "ASHA KUMARI TESTER" || meta.contractNo != "900123" {
		t.Fatalf("%+v", meta)
	}
	if meta.tradeDate.Format("2006-01-02") != "2025-08-25" {
		t.Fatalf("date %v", meta.tradeDate)
	}
	// UCC has no value on its line, so it stays empty. A malformed PAN is not taken either.
	if meta.clientCode != "" || meta.pan != "" {
		t.Fatalf("%+v", meta)
	}
}

func TestTextLayerIgnoresNonLabelsAndBadShapes(t *testing.T) {
	meta := metaFromTextLayer("Some Heading : Value\nMobile No. : 99999\nTrade Date : not-a-date")
	if meta.investor != "" || meta.contractNo != "" || !meta.tradeDate.IsZero() {
		t.Fatalf("%+v", meta)
	}
}

// pdftotext -layout puts side-by-side fields on one line; each column is read on its own.
func TestTextLayerLayoutColumns(t *testing.T) {
	text := "Name of the Client : ASHA KUMARI TESTER        Trade Date : 25/08/2025\n" +
		"Contract Note No : CN/27/0000000001       Unique Client Code : 9990001234\n" +
		"PAN of Client : ABCDE1234F\n"
	meta := metaFromTextLayer(text)
	if meta.investor != "ASHA KUMARI TESTER" || meta.tradeDate.Format("2006-01-02") != "2025-08-25" ||
		meta.contractNo != "CN/27/0000000001" || meta.clientCode != "9990001234" || meta.pan != "ABCDE1234F" {
		t.Fatalf("%+v", meta)
	}
}

func TestMetaFillFromKeepsResolvedValues(t *testing.T) {
	a := mdMeta{investor: "A B", broker: "nj"}
	a.fillFrom(mdMeta{investor: "X Y", clientCode: "12345", broker: "groww"})
	if a.investor != "A B" || a.clientCode != "12345" || a.broker != "nj" {
		t.Fatalf("%+v", a)
	}
}
