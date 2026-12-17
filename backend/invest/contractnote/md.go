package contractnote

import (
	"errors"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
)

// The parser for contract notes converted to Markdown (by docling or a similar PDF to Markdown
// tool). It is broker- and format-agnostic: it keys off the two table archetypes every equity
// contract note uses, not per-broker templates.
//
// Docling preserves the tables faithfully (spanned header cells are repeated across their span,
// which is exactly what column mapping needs) but can reorder free-text lines, gluing values away
// from their labels. So table-borne data (the trades, the charge breakdown and, for brokers that
// print them as tables, the client metadata) is trusted; metadata read from loose text lines is
// accepted only under strict distance-1 adjacency with a per-field shape check, and anything
// ambiguous is left empty. A later stage merges in metadata recovered from the PDF text layer.
//
// Two table archetypes:
//  1. A per-ISIN WAP summary: one row per ISIN with a Buy region and a Sell region (quantity and
//     WAP each). Preferred.
//  2. Order-level rows: one row per order. Used only when no archetype-1 table exists, so a
//     broker's per-order annexure of the same trades is never counted twice.
//
// The trade amount is always qty x WAP-before-brokerage, never the printed after-brokerage total:
// brokerage is billed again as its own charge line. The printed pay-in/pay-out obligation gives a
// free reconciliation check on that.

func looksLikeContractNote(md string) bool {
	return strings.Contains(strings.ToLower(md), "contract note")
}

// mdMeta is the client and contract metadata recovered from a contract note. A field is empty (or
// the zero time) when it could not be resolved unambiguously.
type mdMeta struct {
	investor, clientCode, pan, contractNo string
	tradeDate                             time.Time
	broker                                string // broker slug, "" when the document names none
}

// fillFrom fills every field still empty from other, so a second source (the PDF text layer) never
// overwrites a value this source already resolved.
func (m *mdMeta) fillFrom(o mdMeta) {
	fill := func(dst *string, src string) {
		if *dst == "" {
			*dst = src
		}
	}
	fill(&m.investor, o.investor)
	fill(&m.clientCode, o.clientCode)
	fill(&m.pan, o.pan)
	fill(&m.contractNo, o.contractNo)
	fill(&m.broker, o.broker)
	if m.tradeDate.IsZero() {
		m.tradeDate = o.tradeDate
	}
}

// ParseMarkdown parses a contract note converted to Markdown. textLayer, which may be nil, is the
// PDF's own text layer (pdftotext output): it keeps "Label : value" pairs on one line where docling
// may scramble loose lines, so it fills whatever metadata the Markdown could not resolve. The
// trades and charges always come from the Markdown tables, never from the text layer.
func ParseMarkdown(md []byte, textLayer []byte) (*File, error) {
	s := strings.ToValidUTF8(string(md), "�")
	if !looksLikeContractNote(s) {
		return nil, errors.New(`not a contract note (no "contract note" heading)`)
	}
	meta := extractMeta(s)
	if len(textLayer) > 0 {
		meta.fillFrom(metaFromTextLayer(string(textLayer)))
	}
	f, err := parseWithMeta(s, meta)
	if err != nil {
		return nil, err
	}
	if len(textLayer) > 0 {
		addBilled(f, string(textLayer))
	}
	finish(f)
	return f, nil
}

func parseWithMeta(md string, meta mdMeta) (*File, error) {
	// Docling sometimes fuses the trades table and the charges/obligation table into one pipe
	// block (no blank line between them). Split any such block at the charges-section boundary so
	// the charge parser never sees trade rows, nor the trade parser charge rows.
	var tables [][][]string
	for _, b := range parseBlocks(md) {
		if b.isTable() {
			tables = append(tables, splitAtCharges(b.table)...)
		}
	}

	// Trades: the first per-ISIN summary table, else the order-level tables.
	var trades []Trade
	if t := findTable(tables, isSummaryTable); t != nil {
		trades = parseSummaryTable(t)
	} else {
		for _, t := range tables {
			if isOrderTable(t) {
				trades = append(trades, parseOrderTable(t)...)
			}
		}
	}

	// Charges: the first obligation/charges table.
	var note Note
	if t := findTable(tables, isChargesTable); t != nil {
		parseChargesTable(t, &note)
	}

	if len(trades) == 0 {
		return nil, errors.New("contract note markdown: no trades found (unrecognized table layout)")
	}
	if meta.tradeDate.IsZero() {
		return nil, errors.New("contract note markdown: no trade date found")
	}
	// Reconciliation (trades vs obligation, obligation minus charges vs net, completeness) is
	// format-independent: see Reconcile.
	note.Investor, note.ClientCode, note.PAN = meta.investor, meta.clientCode, meta.pan
	note.ContractNo, note.TradeDate, note.Trades = meta.contractNo, meta.tradeDate, trades
	return &File{Broker: meta.broker, Notes: []Note{note}}, nil
}

func findTable(tables [][][]string, pred func([][]string) bool) [][]string {
	for _, t := range tables {
		if pred(t) {
			return t
		}
	}
	return nil
}

// --- metadata ---------------------------------------------------------------

// brokerFromText names the broker a document mentions, as a slug.
func brokerFromText(text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "groww"):
		return BrokerSlug("groww")
	case strings.Contains(lower, "nj india"):
		return BrokerSlug("nj india")
	case strings.Contains(lower, "zerodha"):
		return BrokerSlug("zerodha")
	}
	return ""
}

func extractMeta(md string) mdMeta {
	blocks := parseBlocks(md)
	meta := mdMeta{broker: brokerFromText(md)}
	metaFromTables(blocks, &meta)
	var text []string
	for _, b := range blocks {
		if !b.isTable() {
			text = append(text, b.text)
		}
	}
	metaFromText(text, &meta)
	return meta
}

// metaFromTables reads label/value pairs out of any metadata table. It is authoritative: the value
// sits in the same row, so there is no reordering risk.
func metaFromTables(blocks []mdBlock, meta *mdMeta) {
	for _, b := range blocks {
		for _, row := range b.table {
			for i, cell := range row {
				key := strings.ToLower(strings.TrimSpace(strings.TrimRight(strings.TrimSpace(cell), ":")))
				if i+1 >= len(row) {
					continue
				}
				val := strings.TrimSpace(row[i+1])
				if val == "" {
					continue
				}
				switch {
				case (key == "name" || key == "name of the client") && meta.investor == "":
					meta.investor = val
				case isClientCodeLabel(key, "trading/backoffice code") && meta.clientCode == "":
					if allDigits(val) {
						meta.clientCode = val
					}
				case (key == "pan" || key == "pan of client") && meta.pan == "":
					if looksLikePAN(val) {
						meta.pan = val
					}
				case strings.HasPrefix(key, "contract note no") && meta.contractNo == "":
					if looksLikeContractNo(val) {
						meta.contractNo = val
					}
				case key == "trade date" && meta.tradeDate.IsZero():
					meta.tradeDate, _ = ParseDate(val)
				}
			}
		}
	}
}

func isClientCodeLabel(key string, extra ...string) bool {
	switch key {
	case "ucc & client code", "unique client code", "ucc", "client code":
		return true
	}
	for _, e := range extra {
		if key == e {
			return true
		}
	}
	return false
}

type field int

const (
	fieldNone field = iota
	fieldInvestor
	fieldClientCode
	fieldContractNo
	fieldTradeDate
	fieldPAN
)

// textLabelField says which metadata field a loose text line labels; it must read like a label
// and end in ':'.
func textLabelField(line string) field {
	t := strings.TrimSpace(line)
	if !strings.HasSuffix(t, ":") {
		return fieldNone
	}
	l := strings.ToLower(strings.TrimSpace(strings.TrimRight(t, ":")))
	switch {
	case l == "name of the client" || l == "name":
		return fieldInvestor
	case isClientCodeLabel(l):
		return fieldClientCode
	case l == "trade date":
		return fieldTradeDate
	case l == "pan of client" || l == "pan":
		return fieldPAN
	case strings.HasPrefix(l, "contract note no"):
		return fieldContractNo
	}
	return fieldNone
}

// metaFromText fills any field still empty from loose text lines, accepting a value only when it
// sits immediately beside its label (distance 1) and matches the field's shape. An orphaned value
// several lines away is left empty rather than mis-attributed.
func metaFromText(lines []string, meta *mdMeta) {
	for i, line := range lines {
		f := textLabelField(line)
		if f == fieldNone || meta.has(f) {
			continue
		}
		// The forward neighbour wins ties; a candidate must be a shape-valid non-label.
		var cands []string
		if i+1 < len(lines) {
			cands = append(cands, lines[i+1])
		}
		if i > 0 {
			cands = append(cands, lines[i-1])
		}
		for _, c := range cands {
			if textLabelField(c) == fieldNone && fieldShapeOK(f, c) {
				meta.set(f, strings.TrimSpace(c))
				break
			}
		}
	}
}

func (m *mdMeta) has(f field) bool {
	switch f {
	case fieldInvestor:
		return m.investor != ""
	case fieldClientCode:
		return m.clientCode != ""
	case fieldContractNo:
		return m.contractNo != ""
	case fieldTradeDate:
		return !m.tradeDate.IsZero()
	case fieldPAN:
		return m.pan != ""
	}
	return false
}

func (m *mdMeta) set(f field, v string) {
	switch f {
	case fieldInvestor:
		m.investor = v
	case fieldClientCode:
		m.clientCode = v
	case fieldContractNo:
		m.contractNo = v
	case fieldTradeDate:
		m.tradeDate, _ = ParseDate(v)
	case fieldPAN:
		m.pan = v
	}
}

func fieldShapeOK(f field, v string) bool {
	switch f {
	case fieldInvestor:
		return looksLikeName(strings.TrimSpace(v))
	case fieldClientCode:
		return looksLikeClientCode(strings.TrimSpace(v))
	case fieldContractNo:
		return looksLikeContractNo(v)
	case fieldTradeDate:
		_, ok := ParseDate(v)
		return ok
	case fieldPAN:
		return looksLikePAN(strings.TrimSpace(v))
	}
	return false
}

// looksLikeName: two or more words, letters and . - & / only, at most 60 bytes.
func looksLikeName(t string) bool {
	if t == "" || len(t) > 60 || len(strings.Fields(t)) < 2 {
		return false
	}
	for _, r := range t {
		if !unicode.IsLetter(r) && !strings.ContainsRune(" .-&/", r) {
			return false
		}
	}
	return true
}

// looksLikeClientCode: a standalone 5 to 12 digit code.
func looksLikeClientCode(t string) bool {
	return len(t) >= 5 && len(t) <= 12 && allDigits(t)
}

// looksLikeContractNo: a standalone number with no spaces, alphanumerics, '/' and '-' only, at
// least 3 digits.
func looksLikeContractNo(v string) bool {
	t := strings.TrimSpace(v)
	if len(t) < 4 || len(t) > 30 {
		return false
	}
	digits := 0
	for _, r := range t {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '/', r == '-':
		default:
			return false
		}
	}
	return digits >= 3
}

// looksLikePAN: ten letters, digits or the '*' masking character. Notes often print a masked PAN
// ("AB******9X"); it is kept as printed.
func looksLikePAN(t string) bool {
	if len(t) != 10 {
		return false
	}
	for _, r := range t {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '*') {
			return false
		}
	}
	return true
}

// --- merged-table splitting --------------------------------------------------

// splitAtCharges splits a block that fuses the trades table and the charges/obligation table
// (docling drops the blank line between them) into its two halves at the charges-section boundary.
// A block that is only one kind comes back as it is.
func splitAtCharges(rows [][]string) [][][]string {
	if i := chargesStart(rows); i > 0 && i < len(rows) {
		return [][][]string{rows[:i], rows[i:]}
	}
	return [][][]string{rows}
}

// chargesStart is the index of the first row that starts the charges/obligation section: its first
// non-empty cell is the "Description" header, a "Settlement Number" row, or a pay-in/pay-out
// obligation or net-amount label. It is -1 for a trades-only or already-separated table.
func chargesStart(rows [][]string) int {
	for i, r := range rows {
		first := firstNonEmpty(r)
		l := strings.ToLower(first)
		if l == "description" || strings.HasPrefix(l, "settlement number") || isObligationLabel(first) || isNetLabel(first) {
			return i
		}
	}
	return -1
}

func firstNonEmpty(row []string) string {
	for _, c := range row {
		if t := strings.TrimSpace(c); t != "" {
			return t
		}
	}
	return ""
}

// --- archetype 1: per-ISIN WAP summary ----------------------------------------

func normCell(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// cleanISIN removes all whitespace from a candidate ISIN cell. Docling occasionally splits an ISIN
// across a space ("INE040A0103 4"); an ISIN is a solid 12-character token, so collapsing
// whitespace is always safe.
func cleanISIN(s string) string {
	return strings.Join(strings.Fields(s), "")
}

func isISIN(s string) bool {
	t := strings.TrimSpace(s)
	if len(t) != 12 {
		return false
	}
	alpha := func(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	if !alpha(t[0]) || !alpha(t[1]) || !digit(t[11]) {
		return false
	}
	for i := 0; i < 12; i++ {
		c := t[i]
		if !(c >= 'A' && c <= 'Z' || digit(c)) {
			return false
		}
	}
	return true
}

func cellIs(row []string, want string) bool {
	for _, c := range row {
		if normCell(c) == want {
			return true
		}
	}
	return false
}

func isSummaryTable(rows [][]string) bool {
	buySell, isin := false, false
	for _, r := range rows {
		buySell = buySell || cellIs(r, "buy") && cellIs(r, "sell")
		isin = isin || cellIs(r, "isin")
	}
	return buySell && isin
}

func cellAt(row []string, i int) string {
	if i < 0 || i >= len(row) {
		return ""
	}
	return row[i]
}

func parseSummaryTable(rows [][]string) []Trade {
	var groupRow, subRow []string
	subIdx := -1
	for _, r := range rows {
		if cellIs(r, "buy") && cellIs(r, "sell") {
			groupRow = r
			break
		}
	}
	for i, r := range rows {
		if cellIs(r, "isin") {
			subRow, subIdx = r, i
			break
		}
	}
	if groupRow == nil || subRow == nil {
		return nil
	}
	sideCols := func(side string) []int {
		var cols []int
		for i, c := range groupRow {
			if normCell(c) == side {
				cols = append(cols, i)
			}
		}
		return cols
	}
	isinCol, nameCol := -1, -1
	for i, c := range subRow {
		if isinCol < 0 && normCell(c) == "isin" {
			isinCol = i
		}
		if nameCol < 0 && strings.Contains(normCell(c), "security name") {
			nameCol = i
		}
	}
	// Within a side's columns: the quantity, and the WAP before brokerage.
	pick := func(cols []int, pred func(string) bool) int {
		for _, i := range cols {
			if i < len(subRow) && pred(normCell(subRow[i])) {
				return i
			}
		}
		return -1
	}
	isQty := func(n string) bool { return strings.Contains(n, "quantity") }
	isRate := func(n string) bool {
		return (strings.Contains(n, "wap") || strings.Contains(n, "rate") || strings.Contains(n, "price")) &&
			!strings.Contains(n, "after") && !strings.Contains(n, "closing") && !strings.Contains(n, "brokerage")
	}
	type side struct {
		name      string
		qty, rate int
	}
	buyCols, sellCols := sideCols("buy"), sideCols("sell")
	sides := []side{
		{"buy", pick(buyCols, isQty), pick(buyCols, isRate)},
		{"sell", pick(sellCols, isQty), pick(sellCols, isRate)},
	}

	var out []Trade
	for _, row := range rows[subIdx+1:] {
		if isinCol < 0 {
			break
		}
		// A stray space inside the ISIN cell is collapsed out before validating, and the cleaned
		// form is what is stored.
		isin := cleanISIN(cellAt(row, isinCol))
		if !isISIN(isin) {
			continue
		}
		symbol := ""
		if nameCol >= 0 {
			symbol = stripScripCode(cellAt(row, nameCol))
		}
		if symbol == "" {
			symbol = isin
		}
		for _, s := range sides {
			if s.qty < 0 || s.rate < 0 {
				continue
			}
			qty, _ := ParseQty(cellAt(row, s.qty))
			rate, _ := ParseRate(cellAt(row, s.rate))
			if qty == 0 || rate == 0 {
				continue
			}
			if qty < 0 {
				qty = -qty
			}
			out = append(out, newTrade(s.name, isin, symbol, qty, rate))
		}
	}
	return out
}

// --- archetype 2: order-level --------------------------------------------------
//
// An order table is parsed by column meaning, not column position. Docling keeps every row
// rectangular (same cell count as the header) but occasionally drops a genuinely blank cell, so a
// value can land one column from where its header word sits, and a fixed header-to-data index map
// silently misreads such rows (different documents drift differently). Two things make this robust
// regardless of the drift:
//  1. The gross-rate (Rs) and net-total columns are located by their header text, then read from
//     the numeric cell nearest that column, so a shift of a column or two still finds them.
//  2. The header guarantees an exact identity: Net Total (Before Levies) = quantity x gross rate.
//     So the quantity is derived (net total / rate), never read from the quantity cell, which is
//     exactly the cell docling mangles. A candidate rate that does not divide the net total into a
//     whole quantity is rejected, which also picks the right rate among the several near-equal
//     rate columns (gross, net, closing).

// isSideHeader: a cell that names the combined Buy/Sell side column ("Buy (B) / Sell (S) ..."),
// both words in one cell, unlike the per-ISIN summary table whose Buy and Sell headers are separate.
func isSideHeader(cell string) bool {
	n := normCell(cell)
	return strings.Contains(n, "buy") && strings.Contains(n, "sell")
}

func isOrderTable(rows [][]string) bool {
	for _, r := range rows {
		for _, c := range r {
			if isSideHeader(c) {
				return true
			}
		}
	}
	return false
}

func position(row []string, pred func(string) bool) int {
	for i, c := range row {
		if pred(c) {
			return i
		}
	}
	return -1
}

func parseOrderTable(rows [][]string) []Trade {
	hdrIdx := -1
	for i, r := range rows {
		if position(r, isSideHeader) >= 0 {
			hdrIdx = i
			break
		}
	}
	if hdrIdx < 0 {
		return nil
	}
	hdr := rows[hdrIdx]
	descCol := position(hdr, func(c string) bool {
		n := normCell(c)
		return (strings.Contains(n, "security") || strings.Contains(n, "description")) && !strings.Contains(n, "order")
	})
	// The gross rate in rupees: NJ prints a blank "(in foreign currency)" rate column before it,
	// so a column naming a foreign currency is skipped.
	rateCol := position(hdr, func(c string) bool {
		n := normCell(c)
		return !strings.Contains(n, "foreign") &&
			(strings.Contains(n, "gross rate") || strings.Contains(n, "trade price") || strings.HasPrefix(n, "price"))
	})
	// The before-levies total (= qty x gross rate): "net total" or "amount", never the per-unit
	// "net rate".
	totalCol := position(hdr, func(c string) bool {
		n := normCell(c)
		return strings.Contains(n, "net total") || strings.Contains(n, "amount") && !strings.Contains(n, "rate")
	})

	var out []Trade
	for _, row := range rows[hdrIdx+1:] {
		// A per-security summary line ("... Symbol :544252 ISIN : INE377Y01014 Net") or a "Total"
		// row carries the ISIN for the order rows above it (NJ's order rows omit it). Backfill it,
		// then skip the row: it restates a trade already read from the order row above.
		if isin, ok := isinToken(row); ok {
			for i := len(out) - 1; i >= 0 && out[i].ISIN == ""; i-- {
				out[i].ISIN = isin
			}
			continue
		}
		first := firstNonEmpty(row)
		if strings.HasPrefix(strings.ToLower(first), "total") || isNoiseRow(row) || startsWithSkip(first) {
			continue
		}

		// Every numeric cell (a rate or a money value both parse).
		var nums []int
		for i, c := range row {
			if _, ok := ParseRate(c); ok {
				nums = append(nums, i)
			}
		}
		if len(nums) < 2 {
			continue // need at least a rate and a total
		}

		// The net total is the numeric nearest the net-total header column (the rightmost numeric
		// when the header named none), preferring the right on a tie: the total is the right-most
		// data column.
		target := math.MaxInt32
		if totalCol >= 0 {
			target = totalCol
		}
		totalAt := nearest(nums, target)
		netTotal, ok := ParsePaise(row[totalAt])
		if !ok || netTotal == 0 {
			continue
		}

		// The rate: try candidate rate cells (every numeric except the total), nearest the
		// gross-rate header column first, and keep the first whose value divides the net total into
		// a whole quantity. That both derives the quantity and disambiguates gross vs net/closing.
		var cands []int
		for _, i := range nums {
			if i != totalAt {
				cands = append(cands, i)
			}
		}
		rateTarget := 0
		if rateCol >= 0 {
			rateTarget = rateCol
		}
		sort.SliceStable(cands, func(a, b int) bool { return absDiff(cands[a], rateTarget) < absDiff(cands[b], rateTarget) })
		var rate, qty int64
		found := false
		for _, i := range cands {
			r, ok := ParseRate(row[i])
			if !ok || r <= 0 {
				continue
			}
			if q, ok := deriveQty(abs64(netTotal), r); ok {
				rate, qty, found = r, q, true
				break
			}
		}
		if !found {
			continue
		}

		// The side: an explicit B/S marker if present, else the sign of the net total (NJ prints a
		// buy negative, as cash out, and a sell positive).
		side := "sell"
		if netTotal < 0 {
			side = "buy"
		}
		for _, c := range row {
			if s := cellSide(c); s != "" {
				side = s
				break
			}
		}
		out = append(out, newTrade(side, "", findDescription(row, descCol), qty, rate))
	}
	return out
}

func isinToken(row []string) (string, bool) {
	for _, c := range row {
		for _, tok := range strings.Fields(c) {
			if isISIN(tok) {
				return tok, true
			}
		}
	}
	return "", false
}

func absDiff(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// findDescription is the security description of an order row: the description-like cell nearest
// the header's description column (drift-tolerant, like the numeric columns).
func findDescription(row []string, descCol int) string {
	target := max(descCol, 0)
	best, bestD := "", math.MaxInt
	for i, c := range row {
		if d := absDiff(i, target); isDescriptionLike(c) && d < bestD {
			best, bestD = c, d
		}
	}
	return stripScripCode(best)
}

// isDescriptionLike: a description carries letters and is not a number, a bare B/S marker, an
// order id or time (which carry a colon), or an ISIN/Symbol summary token.
func isDescriptionLike(cell string) bool {
	t := strings.TrimSpace(cell)
	if len(t) < 4 || strings.Contains(t, ":") || strings.Contains(strings.ToLower(t), "isin") || cellSide(t) != "" {
		return false
	}
	if _, numeric := ParseRate(t); numeric {
		return false
	}
	return strings.IndexFunc(t, unicode.IsLetter) >= 0
}

// nearest is the index from the non-empty nums closest to target; ties go to the higher index.
func nearest(nums []int, target int) int {
	best := nums[0]
	for _, i := range nums[1:] {
		if d, bd := absDiff(i, target), absDiff(best, target); d < bd || d == bd && i > best {
			best = i
		}
	}
	return best
}

// deriveQty derives the whole-unit quantity from the before-levies total (paise) and the gross
// rate (1e-4 rupees). It reports false unless the result divides cleanly (within one rupee) into a
// positive integer: the guard that rejects a wrong rate candidate.
func deriveQty(totalPaise, rate int64) (int64, bool) {
	if rate <= 0 || totalPaise <= 0 || totalPaise > 1e15 {
		return 0, false
	}
	// totalPaise = qty x rate / 100, so qty = totalPaise x 100 / rate.
	qty := (totalPaise*100 + rate/2) / rate
	if qty == 0 {
		return 0, false
	}
	// Re-derive the total from the rounded quantity; accept only a near-exact fit.
	back := qty * rate / 100
	if abs64(back-totalPaise) > 100 {
		return 0, false
	}
	return qty, true
}

// cellSide is the side named by a cell that is a standalone B/S marker or a combined side+quantity
// cell ("B 330", "S -50"), else "". A cell merely starting with b or s ("Bajaj", "Symbol") is
// rejected because its remainder is neither a bare side nor a quantity.
func cellSide(cell string) string {
	t := strings.TrimSpace(cell)
	if t == "" {
		return ""
	}
	var side string
	switch t[0] {
	case 'B', 'b':
		side = "buy"
	case 'S', 's':
		side = "sell"
	default:
		return ""
	}
	if strings.TrimSpace(t[1:]) == "" {
		return side
	}
	if _, ok := sideQty(t); ok {
		return side
	}
	return ""
}

// sideQty extracts a signed quantity from a cell that may combine the side marker with the
// quantity ("B 330", "S -50") or hold the quantity alone. The first whitespace token that parses
// as a number wins, scanned from the end so the leading side letter is ignored.
func sideQty(cell string) (int64, bool) {
	toks := strings.Fields(cell)
	for i := len(toks) - 1; i >= 0; i-- {
		if q, ok := ParseQty(toks[i]); ok {
			return q, true
		}
	}
	return 0, false
}

// --- charges ---------------------------------------------------------------

func isChargesTable(rows [][]string) bool {
	for _, r := range rows {
		first := ""
		if len(r) > 0 {
			first = r[0]
		}
		if isObligationLabel(first) || isNetLabel(first) {
			return true
		}
	}
	return false
}

func parseChargesTable(rows [][]string, n *Note) {
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		label := strings.TrimSpace(row[0])
		if label == "" {
			continue
		}
		// A settlement-number row can have its cells scrambled ("Number | 2024722 | Settlement |"
		// instead of "Settlement Number | 2024722 |"), so "settlement" is looked for across the
		// whole row, not just the label. Otherwise the settlement number itself is misread as a
		// bogus charge amount.
		if strings.ToLower(label) == "description" || rowMentions(row, "settlement") {
			continue
		}
		// The value is the last cell that parses: the Total / Net Total column.
		var val int64
		found := false
		for i := len(row) - 1; i >= 1 && !found; i-- {
			val, found = ParsePaiseDrCr(row[i])
		}
		if !found {
			continue
		}
		switch {
		case isNetLabel(label):
			n.NetObligation = ptr(val)
		case isObligationLabel(label):
			n.Obligation = ptr(val)
		case isTotalLabel(label):
		case val != 0:
			// val is DR/CR-signed (DR negative, CR positive). A charge is a cost, so DR (an
			// amount taken from the client) is a positive debit and CR (credited back, such as a
			// rounding reversal) a negative one. Not always a debit.
			n.Charges = append(n.Charges, newCharge(label, -val))
		}
	}
}

func rowMentions(row []string, sub string) bool {
	for _, c := range row {
		if strings.Contains(strings.ToLower(c), sub) {
			return true
		}
	}
	return false
}

// --- shared helpers ------------------------------------------------------------

// stripScripCode turns "ITC LTD./500875" into "ITC LTD.": a trailing "/<scrip-code>" (a spaceless
// token) is dropped. Names without such a suffix pass through.
func stripScripCode(name string) string {
	t := strings.TrimSpace(name)
	if i := strings.LastIndex(t, "/"); i >= 0 {
		code := t[i+1:]
		if strings.TrimSpace(code) != "" && strings.IndexFunc(code, unicode.IsSpace) < 0 {
			return strings.TrimSpace(t[:i])
		}
	}
	return t
}

// isNoiseRow spots a docling span artifact: every non-empty cell is the same string.
func isNoiseRow(row []string) bool {
	seen, count := "", 0
	for _, c := range row {
		t := strings.TrimSpace(c)
		if t == "" {
			continue
		}
		count++
		if count > 1 && t != seen {
			return false
		}
		seen = t
	}
	return count >= 2
}

func startsWithSkip(first string) bool {
	l := strings.ToLower(strings.TrimSpace(first))
	for _, p := range []string{"total", "net total", "symbol", "settlement"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}
