package invest

import (
	"math/big"
	"testing"
	"time"
)

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func q(s string) *big.Rat { r, _ := Qty(s); return r }

func TestReplayFIFOAcrossLotsWithExactCost(t *testing.T) {
	trades := []Trade{
		{ID: 3, Side: "sell", Date: day("2024-03-01"), Qty: q("15"), GrossPaise: 300000, DeductiblePaise: 30},
		{ID: 1, Side: "buy", Date: day("2024-01-01"), Qty: q("10"), GrossPaise: 100000, DeductiblePaise: 11},
		{ID: 2, Side: "buy", Date: day("2024-02-01"), Qty: q("10"), GrossPaise: 120000, DeductiblePaise: 13},
		{ID: 4, Side: "sell", Date: day("2024-04-01"), Qty: q("5"), GrossPaise: 70000},
	}
	r, err := Replay(trades, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Disposals) != 3 || len(r.Shorts) != 0 {
		t.Fatalf("%+v", r)
	}
	d0, d1, d2 := r.Disposals[0], r.Disposals[1], r.Disposals[2]
	if d0.LotTradeID != 1 || d0.CostPaise != 100011 || d0.ProceedsPaise != 200000 || d0.TransferPaise != 20 {
		t.Fatalf("first draw: %+v", d0)
	}
	// 5 of lot 2's 10 units: half its cost, rounded; the second sell takes the rest exactly.
	if d1.LotTradeID != 2 || d1.CostPaise != 60007 || d1.ProceedsPaise != 100000 || d1.TransferPaise != 10 {
		t.Fatalf("second draw: %+v", d1)
	}
	if d2.CostPaise != 120013-60007 || d2.ProceedsPaise != 70000 {
		t.Fatalf("last draw: %+v", d2)
	}
	for _, l := range r.Lots {
		if l.QtyRemaining.Sign() != 0 {
			t.Fatalf("lot %d left %s", l.TradeID, l.QtyRemaining)
		}
	}
}

func TestReplayIntradayIsSpeculative(t *testing.T) {
	trades := []Trade{
		{ID: 1, Side: "buy", Date: day("2024-01-01"), Qty: q("10"), GrossPaise: 100000},
		{ID: 2, Side: "buy", Date: day("2024-02-01"), Qty: q("4"), GrossPaise: 48000},
		{ID: 3, Side: "sell", Date: day("2024-02-01"), Qty: q("6"), GrossPaise: 72000},
	}
	r, err := Replay(trades, true)
	if err != nil {
		t.Fatal(err)
	}
	// 4 squared off against the same day's buy, the other 2 from the oldest lot.
	if len(r.Disposals) != 2 || !r.Disposals[0].Speculative || r.Disposals[0].LotTradeID != 2 ||
		r.Disposals[1].Speculative || r.Disposals[1].LotTradeID != 1 || r.Disposals[1].Qty.Cmp(q("2")) != 0 {
		t.Fatalf("%+v", r.Disposals)
	}
	// A fund folio has no intraday: plain FIFO.
	r, _ = Replay(trades, false)
	if r.Disposals[0].Speculative || r.Disposals[0].LotTradeID != 1 || r.Disposals[0].Qty.Cmp(q("6")) != 0 {
		t.Fatalf("%+v", r.Disposals)
	}
}

func TestReplayShortAndFractionalUnits(t *testing.T) {
	trades := []Trade{
		{ID: 1, Side: "buy", Date: day("2024-01-01"), Qty: q("12.345"), GrossPaise: 123450},
		{ID: 2, Side: "sell", Date: day("2024-05-01"), Qty: q("20"), GrossPaise: 250000},
	}
	r, err := Replay(trades, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Shorts) != 1 || r.Shorts[0].Missing.Cmp(q("7.655")) != 0 {
		t.Fatalf("short: %+v", r.Shorts)
	}
	if QtyText(q("7.655")) != "7.655" || QtyText(q("20")) != "20" {
		t.Fatal(QtyText(q("7.655")))
	}
}
