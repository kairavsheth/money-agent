package statement

import (
	"testing"
	"time"
)

func TestDuesFromCardStatements(t *testing.T) {
	sameDate := func(a *time.Time, b time.Time) bool { return a != nil && a.Equal(b) }
	cases := []struct {
		name           string
		text           string
		due            time.Time // zero: none
		minimum, total *int64
	}{
		{"label and value on one line, file delimiter", `Name~|~SAMPLE CUSTOMER
Payment Due Date~|~05/06/2026
Total Amount Due~|~1,10,900.00
Minimum Amount Due~|~5,545.00
Card No: 4375 46XX XXXX 5774
Transaction type~|~DATE~|~Description~|~AMT~|~Debit /Credit
Domestic~|~16/04/2026~|~COFFEE SHOP~|~866.00~|~
Domestic~|~24/04/2026~|~REFUND~|~884.00~|~Cr
`, day(2026, 6, 5), ptr(554500), ptr(11090000)},
		{"colon and currency", `Card Number: 4111-XXXX-XXXX-1111
Statement Date : 18/11/2026
Payment Due Date : 08-Dec-2026
Total Dues : Rs. 12,345.67
Min. Amount Due : ₹ 620.00
Date,Details,Amount,Dr/Cr
03/11/2026,SHOP A,"1,499.00",Dr
12/11/2026,PAYMENT RECEIVED,"10,000.00",Cr
`, day(2026, 12, 8), ptr(62000), ptr(1234567)},
		{"summary label row with values below", `Card No: 4111XXXXXXXX2222
Payment Due Date,Total Amount Due,Minimum Amount Due,Credit Limit
07/12/2026,"8,400.00",420.00,"1,00,000.00"

Date,Details,Amount,Dr/Cr
03/11/2026,SHOP A,"1,499.00",Dr
12/11/2026,PAYMENT RECEIVED,"10,000.00",Cr
`, day(2026, 12, 7), ptr(42000), ptr(840000)},
		{"bank statement has none", bankCSV, time.Time{}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := mustParse(t, c.text)
			d := st.Dues
			if c.due.IsZero() != (d.DueDate == nil) || (!c.due.IsZero() && !sameDate(d.DueDate, c.due)) {
				t.Fatalf("due date %v, want %v", d.DueDate, c.due)
			}
			if !same(d.MinimumDue, c.minimum) || !same(d.TotalDue, c.total) {
				t.Fatalf("minimum %v total %v", d.MinimumDue, d.TotalDue)
			}
		})
	}
}
