package contractnote

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
)

// The parser for the contract-note XML export (<contract_note> root; Zerodha's console emits this
// shape). One <contract> is one note: its trades share the contract's grand-total charges. The
// per-trade <charges> blocks in this export are empty placeholders ("None" values), so charges
// always come from the contract's grand totals.

type xmlNote struct {
	Contracts []xmlContract `xml:"contracts>contract"`
}

type xmlContract struct {
	ID        string `xml:"id"`
	Timestamp string `xml:"timestamp"`
	Issuer    struct {
		Name string `xml:"name"`
	} `xml:"issuer"`
	Client struct {
		Name       string `xml:"name"`
		Identities []struct {
			Name  string `xml:"name"`
			Value string `xml:"value"`
		} `xml:"identities>identity"`
	} `xml:"client"`
	Trades []xmlTrade `xml:"trades>trade"`
	Totals []struct {
		Name  string `xml:"name"`
		Value string `xml:"value"`
	} `xml:"grandtotals>grandtotal"`
}

type xmlTrade struct {
	InstrumentID string `xml:"instrument_id,attr"`
	SegmentID    string `xml:"segment_id,attr"`
	ID           string `xml:"id"`
	OrderID      string `xml:"order_id"`
	Exchange     string `xml:"exchange"`
	Type         string `xml:"type"`
	Quantity     string `xml:"quantity"`
	AveragePrice string `xml:"average_price"`
	Value        string `xml:"value"`
}

// xmlText reads a field the export may pad with the literal text "None".
func xmlText(s string) string {
	if t := strings.TrimSpace(s); t != "None" {
		return t
	}
	return ""
}

func parseZerodhaXML(data []byte) (*File, error) {
	if !bytes.Contains(data, []byte("<contract_note")) {
		return nil, errors.New("not a contract-note XML export (missing <contract_note> root)")
	}
	var doc xmlNote
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("contract-note XML: %w", err)
	}
	out := &File{}
	for _, c := range doc.Contracts {
		finishContract(c, out)
	}
	if len(out.Notes) == 0 && len(out.Warnings) == 0 {
		out.Warnings = append(out.Warnings, "no contracts with trades found in the XML")
	}
	return out, nil
}

// splitInstrument turns "NSE:JUBLPHARMA - EQ / INE700A01033" into (symbol, isin).
func splitInstrument(instrument string) (symbol, isin string) {
	rest := instrument
	if _, after, ok := strings.Cut(instrument, ":"); ok {
		rest = after
	}
	symPart := rest
	if i := strings.LastIndex(rest, "/"); i >= 0 {
		symPart, isin = rest[:i], strings.TrimSpace(rest[i+1:])
	}
	symbol, _, _ = strings.Cut(symPart, " - ")
	return strings.TrimSpace(symbol), isin
}

func finishContract(c xmlContract, out *File) {
	issuer := strings.TrimSpace(c.Issuer.Name)
	if out.Broker == "" && issuer != "" {
		out.Broker = BrokerSlug(issuer)
	}
	id := strings.TrimSpace(c.ID)
	date, ok := ParseDate(c.Timestamp)
	if !ok {
		out.Warnings = append(out.Warnings, fmt.Sprintf("contract %s: unreadable date '%s'; skipped", id, strings.TrimSpace(c.Timestamp)))
		return
	}

	var trades []Trade
	for _, t := range c.Trades {
		symbol, isin := splitInstrument(t.InstrumentID)
		qty, qok := ParseQty(xmlText(t.Quantity))
		rate, rok := ParseRate(xmlText(t.AveragePrice))
		if !qok || !rok {
			continue // placeholder rows: the export pads with empties
		}
		side := "buy"
		switch strings.TrimSpace(t.Type) {
		case "S", "s":
			side = "sell"
		case "B", "b":
		default:
			if qty < 0 {
				side = "sell"
			}
		}
		tr := newTrade(side, isin, symbol, abs64(qty), rate)
		if v, ok := ParsePaise(xmlText(t.Value)); ok {
			tr.Amount = abs64(v)
		}
		tr.Exchange = strings.TrimSpace(t.Exchange)
		if tr.Exchange == "" {
			tr.Exchange = strings.TrimSpace(t.SegmentID)
		}
		tr.OrderNo, tr.TradeRef = xmlText(t.OrderID), xmlText(t.ID)
		trades = append(trades, tr)
	}
	if len(trades) == 0 {
		return // no priced trades (such as a pure F&O settlement): nothing to import
	}

	n := Note{
		Investor: strings.TrimSpace(c.Client.Name), ContractNo: id, TradeDate: date, Trades: trades,
	}
	// The client's UCC is the account identity; the issuer has its own SEBI/PAN identities, which
	// sit outside <client> and are ignored.
	for _, idt := range c.Client.Identities {
		switch strings.ToUpper(strings.TrimSpace(idt.Name)) {
		case "UCC":
			n.ClientCode = strings.TrimSpace(idt.Value)
		case "PAN":
			n.PAN = strings.TrimSpace(idt.Value)
		}
	}
	for _, tot := range c.Totals {
		name := strings.TrimSpace(tot.Name)
		paise, ok := ParsePaise(tot.Value)
		switch {
		case !ok:
		case isNetLabel(name):
			n.NetObligation = ptr(paise)
		case isObligationLabel(name):
			n.Obligation = ptr(paise)
		case isTotalLabel(name) || paise == 0:
		default:
			// Keep the printed sign: a charge is usually a positive cost, but a rounding or
			// rebate line can be a negative credit.
			n.Charges = append(n.Charges, newCharge(name, paise))
		}
	}
	out.Notes = append(out.Notes, n)
}
