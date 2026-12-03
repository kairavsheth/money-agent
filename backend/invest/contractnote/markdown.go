package contractnote

import "strings"

// A minimal Markdown block splitter for docling-converted contract notes. Docling emits GitHub-style
// pipe tables (with a |---| separator row) for the structured regions and plain lines for everything
// else, so only two block kinds matter: tables (as string grids) and single text lines. HTML
// entities are unescaped and <!-- --> image markers are dropped.

// mdBlock is a pipe table (rows of trimmed cells) or one line of free text.
type mdBlock struct {
	table [][]string
	text  string
}

func (b mdBlock) isTable() bool { return b.table != nil }

// parseBlocks splits markdown into tables and text lines. Separator rows are dropped; blank lines
// and HTML comments are skipped.
func parseBlocks(md string) []mdBlock {
	var blocks []mdBlock
	var table [][]string
	flush := func() {
		if len(table) > 0 {
			blocks = append(blocks, mdBlock{table: table})
			table = nil
		}
	}
	for _, raw := range strings.Split(md, "\n") {
		line := strings.TrimSpace(raw)
		if isTableRow(line) {
			if !isSeparatorRow(line) {
				table = append(table, splitRow(line))
			}
			continue
		}
		flush()
		if text := cleanText(line); text != "" {
			blocks = append(blocks, mdBlock{text: text})
		}
	}
	flush()
	return blocks
}

var htmlUnescaper = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", "\"", "&#39;", "'")

func unescape(s string) string { return htmlUnescaper.Replace(s) }

func isTableRow(line string) bool {
	return len(line) >= 2 && strings.HasPrefix(line, "|") && strings.HasSuffix(line, "|")
}

// isSeparatorRow: a separator row is all '-', ':', ' ' and '|' (|---|:--:|).
func isSeparatorRow(line string) bool {
	return strings.Trim(line, "-:| ") == ""
}

func splitRow(line string) []string {
	// Trim the leading and trailing pipes, then split; interior empty cells stay.
	cells := strings.Split(line[1:len(line)-1], "|")
	for i, c := range cells {
		cells[i] = unescape(strings.TrimSpace(c))
	}
	return cells
}

// cleanText strips a leading '#' heading marker and drops <!-- --> markers.
func cleanText(line string) string {
	if strings.HasPrefix(line, "<!--") {
		return ""
	}
	return unescape(strings.TrimSpace(strings.TrimLeft(line, "#")))
}
