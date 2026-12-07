package capture

import "testing"

func TestGuessCategory(t *testing.T) {
	for _, tc := range []struct{ cp, vpa, want string }{
		{"SWIGGY", "", "Expenses:Food:Delivery"},
		{"", "swiggy.stores@icici", "Expenses:Food:Delivery"},
		{"BUNDL TECHNOLOGIES PVT LTD", "", "Expenses:Food:Delivery"},
		{"NATURALS ICE CREAM", "", "Expenses:Food:Dining"},
		{"Shree Krishna Ice Cream Parlour", "", "Expenses:Food:Dining"},
		{"INDIAN OIL KORAMANGALA", "", "Expenses:Transport:Fuel"},
		{"OLA", "", "Expenses:Transport:Cabs"},
		{"COCA COLA DISTRIBUTOR", "", ""}, // "ola" only as a word
		{"AMAZON PAY INDIA", "", ""},
		{"RAVI KUMAR", "ravi@okaxis", ""},
		{"", "zeptomarketplace@ybl", "Expenses:Food:Groceries"},
	} {
		if got := GuessCategory(tc.cp, tc.vpa); got != tc.want {
			t.Errorf("GuessCategory(%q, %q) = %q, want %q", tc.cp, tc.vpa, got, tc.want)
		}
	}
}
