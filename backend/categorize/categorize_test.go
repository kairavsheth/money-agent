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
