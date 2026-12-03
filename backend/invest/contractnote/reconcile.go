package contractnote

import (
	"fmt"
	"strings"
	"time"
)

// Format-independent reconciliation of a parsed contract note. Every parser (XML, workbook, CSV,
// Markdown, PDF) produces the same File, and this checks it before anything can be booked:
//
//   - Completeness: broker, investor, contract number, trade date, at least one trade; every line
//     a plain buy or sell with a symbol, positive quantity, rate and amount, and a well-formed ISIN.
//   - Line arithmetic: quantity x rate is close to the amount, within the rounding a printed 2-dp
//     WAP allows.
//   - Trades vs obligation: sells minus buys equals the printed pay-in/pay-out obligation (within
//     one rupee, two independently rounded figures).
//   - Charges vs net: the obligation minus the charges equals the printed net receivable/(payable)
//     (within 5 paise, the same table's own arithmetic, so a mis-signed or misread charge shows).
//     Without a printed obligation the trades stand in for it (within one rupee).
//
// Parser warnings (a skipped sheet, an unreadable date) are issues too: a skipped section means
// trades may be missing.

// Issue is one reconciliation problem.
type Issue struct {
	// Note names the contract the issue is about, or is empty for a whole-file issue.
	Note    string
	Message string
	// Figures marks an arithmetic mismatch, as opposed to a missing or invalid field.
	Figures bool
}

func (i Issue) String() string {
	if i.Note == "" {
		return i.Message
	}
	return i.Note + ": " + i.Message
}

const (
	// obligationTolerance: trades vs the printed obligation, in paise.
	obligationTolerance = 100
	// netTolerance: obligation minus charges vs the net, in paise.
	netTolerance = 5
)

// ist is where "today" is decided: a note dated today in India is not in the future.
var ist = time.FixedZone("IST", 5*3600+1800)

// Reconcile lists every issue in a parsed file; none means it reconciled.
func Reconcile(f *File) []Issue {
	return ReconcileAsOf(f, time.Now())
}

// ReconcileAsOf is Reconcile with the current time given, for tests. Only the calendar date of now
// in IST counts.
func ReconcileAsOf(f *File, now time.Time) []Issue {
	y, m, d := now.In(ist).Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)

	var out []Issue
	for _, w := range f.Warnings {
		out = append(out, Issue{Message: w})
	}
	if strings.TrimSpace(f.Broker) == "" {
		out = append(out, Issue{Message: "the broker is not identified"})
	}
	if len(f.Notes) == 0 {
		out = append(out, Issue{Message: "no contract notes with trades found"})
	}
	for i, n := range f.Notes {
		label := noteLabel(n, i, len(f.Notes))
		out = append(out, checkNote(n, label, today)...)
		if no := normNo(n.ContractNo); no != "" {
			for _, o := range f.Notes[:i] {
				if normNo(o.ContractNo) == no {
					out = append(out, Issue{Note: label, Message: "contract number repeats within the file"})
					break
				}
			}
		}
	}
	return out
}

func normNo(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), "")) }

func noteLabel(n Note, i, count int) string {
	switch {
	case strings.TrimSpace(n.ContractNo) != "":
		return "contract " + n.ContractNo
	case count > 1:
		return fmt.Sprintf("contract #%d (%s)", i+1, n.TradeDate.Format("2006-01-02"))
	}
	return "contract of " + n.TradeDate.Format("2006-01-02")
}

// rupees formats paise for a message: -₹80.00.
func rupees(paise int64) string {
	sign := ""
	if paise < 0 {
		sign, paise = "-", -paise
	}
	return fmt.Sprintf("%s₹%d.%02d", sign, paise/100, paise%100)
}

func checkNote(n Note, label string, today time.Time) []Issue {
	var out []Issue
	field := func(format string, args ...any) {
		out = append(out, Issue{Note: label, Message: fmt.Sprintf(format, args...)})
	}
	figures := func(format string, args ...any) {
		out = append(out, Issue{Note: label, Message: fmt.Sprintf(format, args...), Figures: true})
	}

	if strings.TrimSpace(n.Investor) == "" {
		field("investor (client name) not found")
	}
	if strings.TrimSpace(n.ContractNo) == "" {
		field("contract note number not found")
	}
	if n.TradeDate.After(today) {
		field("trade date %s is in the future", n.TradeDate.Format("2006-01-02"))
	}
	if len(n.Trades) == 0 {
		field("no trades")
	}

	for j, t := range n.Trades {
		name := t.Symbol
		if strings.TrimSpace(name) == "" {
			name = fmt.Sprintf("line %d", j+1)
			field("line %d has no security", j+1)
		}
		if t.Side != "buy" && t.Side != "sell" {
			what := t.Side
			if t.CorporateAction != "" {
				what = t.CorporateAction
			}
			field("%s is not a plain buy/sell (%s); corporate actions, IPO and off-market transfers are not imported", name, what)
			continue
		}
		if t.ISIN != "" && !isISIN(t.ISIN) {
			field("%s has a malformed ISIN '%s'", name, t.ISIN)
		}
		if t.Qty <= 0 || t.Rate <= 0 || t.Amount <= 0 {
			figures("%s has a zero/negative quantity, rate or amount", name)
			continue
		}
		// Rate is 1e-4 rupees, so qty x rate / 100 is paise. A WAP printed to 2 dp is off by up to
		// half a paisa per unit.
		expected := (t.Qty*t.Rate + 50) / 100
		if abs64(expected-t.Amount) > t.Qty/2+2 {
			figures("%s quantity %d x rate %s = %s does not match its amount %s",
				name, t.Qty, rate4(t.Rate), rupees(expected), rupees(t.Amount))
		}
	}

	for _, c := range n.Charges {
		if strings.TrimSpace(c.Name) == "" {
			field("a charge has no label")
		}
	}

	var traded, chargeTotal int64
	for _, t := range n.Trades {
		switch t.Side {
		case "sell":
			traded += t.Amount
		case "buy":
			traded -= t.Amount
		}
	}
	for _, c := range n.Charges {
		chargeTotal += c.Paise
	}

	if n.Obligation != nil && abs64(traded-*n.Obligation) > obligationTolerance {
		figures("trades (sells - buys = %s) do not reconcile with the printed pay-in/pay-out obligation (%s)",
			rupees(traded), rupees(*n.Obligation))
	}
	switch {
	case n.NetObligation == nil:
		figures("the net amount receivable/(payable) was not found, so the charges cannot be verified")
	case n.Obligation != nil:
		if net := *n.NetObligation; abs64(*n.Obligation-chargeTotal-net) > netTolerance {
			figures("obligation (%s) minus charges (%s) is %s, which does not reconcile with the printed net amount (%s)",
				rupees(*n.Obligation), rupees(chargeTotal), rupees(*n.Obligation-chargeTotal), rupees(net))
		}
	default:
		if net := *n.NetObligation; abs64(traded-chargeTotal-net) > obligationTolerance {
			figures("trades (%s) minus charges (%s) is %s, which does not reconcile with the printed net amount (%s)",
				rupees(traded), rupees(chargeTotal), rupees(traded-chargeTotal), rupees(net))
		}
	}
	return out
}

// rate4 formats a 1e-4 rupee rate with four decimals.
func rate4(rate int64) string {
	return fmt.Sprintf("%d.%04d", rate/10000, rate%10000)
}
