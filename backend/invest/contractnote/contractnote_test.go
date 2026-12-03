package contractnote

import (
	"testing"
	"time"
)

func TestBrokerSlugNormalizesKnownNames(t *testing.T) {
	for in, want := range map[string]string{
		"Zerodha Broking Limited": "zerodha",
		"NJ India Invest Pvt Ltd": "nj",
		"nj":                      "nj",
		"Groww Invest Tech":       "groww",
		"  Sharekhan  Ltd ":       "sharekhan ltd",
	} {
		if got := BrokerSlug(in); got != want {
			t.Errorf("BrokerSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDedupeKeyPrefersISINAndNormalizes(t *testing.T) {
	d := time.Date(2024, 10, 16, 0, 0, 0, 0, time.UTC)
	a := DedupeKey("zerodha", "ZZ1234", "ASHA  TESTER", "INE040A01034", "HDFCBANK", d)
	b := DedupeKey("Zerodha", "zz1234", "asha tester", "INE040A01034", "HDFC", d)
	if a != b || a != "zerodha|zz1234|ine040a01034|2024-10-16|asha tester" {
		t.Fatalf("%q %q", a, b)
	}
	if c := DedupeKey("nj", "", "X", "", "ITC", d); c != "nj||itc|2024-10-16|x" {
		t.Fatalf("%q", c)
	}
}

func TestAssignDedupeKeys(t *testing.T) {
	n := Note{Investor: "Asha Tester", ClientCode: "ZZ1234", TradeDate: time.Date(2024, 10, 16, 0, 0, 0, 0, time.UTC),
		Trades: []Trade{{ISIN: "INE021A01026", Symbol: "ASIANPAINT"}, {Symbol: "ITC"}}}
	AssignDedupeKeys("zerodha", &n)
	if n.Trades[0].DedupeKey != "zerodha|zz1234|ine021a01026|2024-10-16|asha tester" ||
		n.Trades[1].DedupeKey != "zerodha|zz1234|itc|2024-10-16|asha tester" {
		t.Fatalf("%+v", n.Trades)
	}
}

func TestParseFileRejectsUnsupportedAndPDF(t *testing.T) {
	for _, name := range []string{"x.txt", "x.pdf", "x"} {
		if _, err := ParseFile(name, []byte("x")); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := ParseFile("report.csv", []byte("Date,Symbol,Qty\n2024-01-01,ITC,5\n")); err == nil {
		t.Error("a transaction report must be rejected")
	}
	if _, err := ParseFile("n.md", []byte("Transaction Report")); err == nil {
		t.Error("markdown without the heading must be rejected")
	}
}
