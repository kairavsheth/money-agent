package categorize

import "testing"

func TestGuess(t *testing.T) {
	cases := []struct{ cp, vpa, want string }{
		{"SWIGGY", "", "Expenses:Food:Delivery"},
		{"", "swiggy.stores@axb", "Expenses:Food:Delivery"},
		{"Zomato Ltd", "", "Expenses:Food:Delivery"},
		{"NATURALS ICE CREAM", "", "Expenses:Food:Dining"},
		{"Corner House Icecream", "", "Expenses:Food:Dining"},
		{"BLINKIT", "", "Expenses:Food:Groceries"},
		{"Uber India", "", "Expenses:Transport:Cabs"},
		{"", "bharatpe.90012@icici", ""},
		{"IRCTC", "", "Expenses:Travel:Tickets"},
		{"NETFLIX.COM", "", "Expenses:Entertainment:Subscriptions"},
		{"Apollo Pharmacy", "", "Expenses:Health:Medical"},
		{"Ramesh Kumar", "ramesh@okhdfc", ""},
		{"HP PETROL PUMP", "", "Expenses:Transport:Fuel"},
		{"", "", ""},
	}
	for _, c := range cases {
		if got := Guess(c.cp, c.vpa); got != c.want {
			t.Errorf("Guess(%q, %q) = %q, want %q", c.cp, c.vpa, got, c.want)
		}
	}
}

func TestLabel(t *testing.T) {
	if got := Label("Expenses:Utilities:Mobile-Internet"); got != "Utilities · Mobile / Internet" {
		t.Fatal(got)
	}
	if got := Label("Expenses:Gifts"); got != "Gifts" {
		t.Fatal(got)
	}
}
