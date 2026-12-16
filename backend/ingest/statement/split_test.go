package statement

import "testing"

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
