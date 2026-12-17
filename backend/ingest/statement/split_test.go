package statement

import (
	"fmt"
	"testing"
)

func TestAccountNumberOverCustomerID(t *testing.T) {
	md := "Customer ID        : 9185113        Account Branch : 163\nAccount Number     : XX9253\nStatement From : 01/10/2026 To: 31/10/2026\n\n" +
		"| Date | Narration | Chq/Ref No | Withdrawal Amt | Deposit Amt | Closing Balance |\n|---|---|---|---|---|---|\n" +
		"| 01/10/2026 | UPI-SHOP | XX1 | 100.00 |  | 900.00 |\n\n" +
		"| Opening Balance | Debits | Credits | Closing Bal |\n|---|---|---|---|\n| 1,000.00 | 100.00 | 0.00 | 900.00 |\n"
	st, err := Parse([]byte(md))
	if err != nil {
		t.Fatal(err)
	}
	if st.Entity != "XX9253" {
		t.Fatalf("entity %q, want the account number", st.Entity)
	}
	if st.Balances.Closing == nil || *st.Balances.Closing != 90000 {
		t.Fatalf("a Markdown summary table's closing balance: %v", st.Balances.Closing)
	}
}

const combinedText = `HDFC BANK Ltd.                Page No.: 1
Account No     : xxxxxxxx9253
Statement From : 01/04/2026  To: 30/04/2026
--------  ----------------------  ------------  ------------  --------------
Date      Narration               Withdrawal    Deposit       Closing Balance
--------  ----------------------  ------------  ------------  --------------

01/04/26  NET BANKING SI PPF      1,500.00                    8,500.00
02/04/26  SALARY                                2,000.00      10,500.00

         STATEMENT SUMMARY  :-
           Opening Balance         Closing Bal
              10,000.00             10,500.00


HDFC BANK Ltd.                Page No.: 2
Account No     : xxxxxxxx6222
Statement From : 01/04/2026  To: 30/04/2026
%s
`

const secondTable = `--------  ----------------------  ------------  ------------  --------------
Date      Narration               Withdrawal    Deposit       Closing Balance
--------  ----------------------  ------------  ------------  --------------

05/04/26  UPI-SHOP                100.00                      1,815.00
30/04/26  INTEREST                              12.00         1,827.00

         STATEMENT SUMMARY  :-
           Opening Balance         Closing Bal
               1,915.00              1,827.00`

// A combined statement's text layer: each account is read on its own; when one can't be, a reading
// of only the first is refused rather than imported as the whole file.
func TestCombinedTextLayer(t *testing.T) {
	full := []byte(fmt.Sprintf(combinedText, secondTable))
	if n := AccountsIn(full); n != 2 {
		t.Fatalf("accounts %d", n)
	}
	parts := parseTextParts(full)
	if len(parts) != 2 || Last4(parts[0].Entity) != "9253" || Last4(parts[1].Entity) != "6222" ||
		len(parts[0].Transactions) != 2 || len(parts[1].Transactions) != 2 {
		t.Fatalf("parts %+v", parts)
	}
	broken := []byte(fmt.Sprintf(combinedText, "Nothing to show for this period"))
	if parseTextParts(broken) != nil {
		t.Fatal("a section that doesn't read still gave parts")
	}
	st, err := Parse(broken)
	if err != nil {
		t.Fatal(err)
	}
	st.Accounts = AccountsIn(broken)
	if len(Check(st)) == 0 {
		t.Fatal("a reading of one account of two passed the check")
	}
}
