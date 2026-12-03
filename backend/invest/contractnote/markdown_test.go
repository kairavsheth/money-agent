package contractnote

import (
	"reflect"
	"testing"
)

func TestParseBlocksSplitsTablesAndText(t *testing.T) {
	md := `# Heading

Some line

| A | B |
|---|---|
| 1 | 2 |
| 3 | 4 |

<!-- image -->
Trailing &amp; text`
	want := []mdBlock{
		{text: "Heading"},
		{text: "Some line"},
		{table: [][]string{{"A", "B"}, {"1", "2"}, {"3", "4"}}},
		{text: "Trailing & text"},
	}
	if got := parseBlocks(md); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}

func TestInteriorEmptyCellsPreserved(t *testing.T) {
	want := []mdBlock{{table: [][]string{{"a", "", "c"}}}}
	if got := parseBlocks("| a |  | c |"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
}
