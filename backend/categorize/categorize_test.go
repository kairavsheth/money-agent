package categorize

import "testing"

func TestLabel(t *testing.T) {
	if got := Label("Expenses:Utilities:Mobile-Internet"); got != "Utilities · Mobile / Internet" {
		t.Fatal(got)
	}
	if got := Label("Expenses:Gifts"); got != "Gifts" {
		t.Fatal(got)
	}
}

func TestFamilyLabels(t *testing.T) {
	for in, want := range map[string]string{
		"Expenses:Family:PocketMoney":  "Family · Pocket Money",
		"Assets:Investing:MutualFunds": "Investments · Mutual Funds",
		"Assets:Investing:PPF-NPS":     "Investments · PPF / NPS",
		"Expenses:Home:Repairs":        "Home · Repairs",
	} {
		if got := Label(in); got != want {
			t.Errorf("Label(%s) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"eating out": "EatingOut", "Mobile / internet": "Mobile-Internet", "  ": "", "ppf": "Ppf"} {
		if got := Component(in); got != want {
			t.Errorf("Component(%q) = %q, want %q", in, got, want)
		}
	}
	if !Pickable("Assets:Investing:Gold") || !IsInvesting("Assets:Investing:Gold") || IsInvesting("Assets:Investments:Asha:IPO") {
		t.Error("investing")
	}
}
