package contractnote

import "testing"

// A synthetic text layer shaped like a Groww note's DP charges page.
const growwDPPage = `Contract Note
Unique Client Code     XX1234            Name   Asha Tester

        SL. no.                  Date                    Transaction description                  Charges   IGST (18%)             Total amount


           1                   08-06-2026                  CDSL DP Charges                         7.00        1.26                     8.26

           2                   08-06-2026                  Groww DP Charges                        33.00       5.94                    38.94

                                                                                                                         Total         47.20

Amount Chargeable (in words)      FORTY-SEVEN POINT TWO RUPEES AND TWENTY PAISA
Annexure A
`

func TestGrowwDPChargesPage(t *testing.T) {
	md := fixture(t, "groww_docling.md")
	f, err := ParseMarkdown(md, []byte(growwDPPage))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Notes) != 1 {
		t.Fatalf("notes: %d", len(f.Notes))
	}
	n := f.Notes[0]
	var sum int64
	for _, c := range n.Billed {
		if c.Kind != "dp" {
			t.Fatalf("kind %q", c.Kind)
		}
		sum += c.Paise
	}
	if len(n.Billed) != 2 || sum != 4720 || n.Billed[0].Name != "CDSL DP Charges" {
		t.Fatalf("billed: %+v", n.Billed)
	}
	// The note's own figures still reconcile: DP charges sit outside its net.
	if issues := Reconcile(f); len(issues) > 0 {
		t.Fatalf("reconcile: %v", issues)
	}

	// A page whose rows don't reach its Total is not read, and says so.
	bad := []byte(growwDPPage[:len(growwDPPage)-len("Annexure A\n")])
	bad = []byte(replaceOnce(string(bad), "47.20", "57.20"))
	f, err = ParseMarkdown(md, bad)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Notes[0].Billed) != 0 || len(f.Warnings) == 0 {
		t.Fatalf("bad page read: %+v %v", f.Notes[0].Billed, f.Warnings)
	}

	// No DP page (a buy-only day): nothing billed, no warning.
	f, err = ParseMarkdown(md, []byte("Contract Note\nUnique Client Code : XX1234\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Notes[0].Billed) != 0 || len(f.Warnings) != 0 {
		t.Fatalf("no page: %+v %v", f.Notes[0].Billed, f.Warnings)
	}
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}
