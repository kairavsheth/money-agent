package contractnote

import (
	"strings"
	"testing"
	"time"
)

func line(side string, qty, rate, amount int64) Trade {
	return Trade{ISIN: "INE021A01026", Symbol: "ASIANPAINT", Side: side, Qty: qty, Rate: rate, Amount: amount}
}

func stt(paise int64) Charge {
	return Charge{Kind: "stt", Name: "STT", Paise: paise, Split: SplitProportional}
}

func fileOf(n Note) *File { return &File{Broker: "zerodha", Notes: []Note{n}} }

func good() Note {
	return Note{
		Investor: "TEST", ClientCode: "ZZ1",
		TradeDate: time.Date(2024, 10, 16, 0, 0, 0, 0, time.UTC), ContractNo: "CNT-1",
		// sell 5 @ 3076.90 = 15384.50; buy 50 @ 323.75 = 16187.50
		Trades:        []Trade{line("sell", 5, 30_769_000, 1_538_450), line("buy", 50, 3_237_500, 1_618_750)},
		Charges:       []Charge{stt(3_200), stt(332)},
		Obligation:    ptr(int64(-80_300)),
		NetObligation: ptr(int64(-83_832)),
	}
}

var asOf = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func hasIssue(issues []Issue, figures bool, sub string) bool {
	for _, i := range issues {
		if i.Figures == figures && strings.Contains(i.Message, sub) {
			return true
		}
	}
	return false
}

func hasMessage(issues []Issue, sub string) bool {
	for _, i := range issues {
		if strings.Contains(i.Message, sub) {
			return true
		}
	}
	return false
}

func TestAConsistentNoteReconciles(t *testing.T) {
	if issues := ReconcileAsOf(fileOf(good()), asOf); len(issues) != 0 {
		t.Fatalf("%v", issues)
	}
}

func TestNetMismatchIsCaughtEvenForASubRupeeCharge(t *testing.T) {
	n := good()
	n.Charges[1].Paise = -332 // mis-signed
	if issues := ReconcileAsOf(fileOf(n), asOf); !hasIssue(issues, true, "net amount") {
		t.Fatalf("%v", issues)
	}

	// A 0.24 rounding credit read as a cost: the trades-vs-obligation check cannot see it, the net
	// check must.
	n = good()
	n.Charges = append(n.Charges, stt(-24))
	n.NetObligation = ptr(int64(-83_832 + 24))
	if issues := ReconcileAsOf(fileOf(n), asOf); len(issues) != 0 {
		t.Fatalf("%v", issues)
	}
	n.Charges[len(n.Charges)-1].Paise = 24
	if issues := ReconcileAsOf(fileOf(n), asOf); !hasIssue(issues, true, "net amount") {
		t.Fatalf("%v", issues)
	}
}

func TestObligationAndLineMismatchAreCaught(t *testing.T) {
	n := good()
	n.Trades[1].Amount = 1_000_000
	issues := ReconcileAsOf(fileOf(n), asOf)
	if !hasMessage(issues, "pay-in/pay-out") || !hasMessage(issues, "does not match its amount") {
		t.Fatalf("%v", issues)
	}
}

func TestMissingFieldsAndCorporateActionsAreIssues(t *testing.T) {
	n := good()
	n.Investor, n.ContractNo, n.NetObligation = " ", "", nil
	n.Trades = append(n.Trades, Trade{Side: "corporateAction", CorporateAction: "BONUS", Symbol: "X", Qty: 1})
	issues := ReconcileAsOf(fileOf(n), asOf)
	for _, want := range []string{"investor", "contract note number", "not a plain buy/sell", "net amount"} {
		if !hasMessage(issues, want) {
			t.Errorf("missing %q in %v", want, issues)
		}
	}
	if !hasMessage(issues, "BONUS") {
		t.Errorf("the corporate action should be named: %v", issues)
	}
}

func TestNetWithoutObligationFallsBackToTrades(t *testing.T) {
	n := good()
	n.Obligation = nil
	if issues := ReconcileAsOf(fileOf(n), asOf); len(issues) != 0 {
		t.Fatalf("%v", issues)
	}
	n.NetObligation = ptr(int64(-90_000))
	if issues := ReconcileAsOf(fileOf(n), asOf); len(issues) == 0 {
		t.Fatal("a wrong net must be flagged")
	}
}

func TestParserWarningsAndFutureDatesAreIssues(t *testing.T) {
	f := fileOf(good())
	f.Warnings = append(f.Warnings, "sheet 2: no readable trade date; skipped")
	f.Notes[0].TradeDate = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if issues := ReconcileAsOf(f, asOf); len(issues) != 2 {
		t.Fatalf("%v", issues)
	}
}

func TestTodayIsDecidedInIST(t *testing.T) {
	n := good()
	n.TradeDate = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	// 20:00 UTC on 1 Jan is 01:30 IST on 2 Jan, so a note of 2 Jan is dated today.
	late := time.Date(2026, 1, 1, 20, 0, 0, 0, time.UTC)
	if issues := ReconcileAsOf(fileOf(n), late); hasMessage(issues, "future") {
		t.Fatalf("%v", issues)
	}
	if issues := ReconcileAsOf(fileOf(n), asOf); !hasMessage(issues, "future") {
		t.Fatalf("%v", issues)
	}
}

func TestFileLevelIssues(t *testing.T) {
	issues := ReconcileAsOf(&File{}, asOf)
	if !hasMessage(issues, "broker is not identified") || !hasMessage(issues, "no contract notes") {
		t.Fatalf("%v", issues)
	}
	dup := &File{Broker: "nj", Notes: []Note{good(), good()}}
	if issues := ReconcileAsOf(dup, asOf); !hasMessage(issues, "repeats within the file") {
		t.Fatalf("%v", issues)
	}
}

func TestISINShape(t *testing.T) {
	for in, want := range map[string]bool{"INE021A01026": true, "INF204KB14I2": true, "INE021A0102": false, "ine021a01026": false} {
		if isISIN(in) != want {
			t.Errorf("isISIN(%q) != %v", in, want)
		}
	}
}

func TestIssueString(t *testing.T) {
	if s := (Issue{Note: "contract X", Message: "bad"}).String(); s != "contract X: bad" {
		t.Fatal(s)
	}
	if s := rupees(-8_030); s != "-₹80.30" {
		t.Fatal(s)
	}
}
