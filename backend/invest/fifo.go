// Package invest keeps investment holdings: trades from contract notes and CAS statements, FIFO
// lots and disposals per holding pool, and the ledger entries for them at cost.
//
// The FIFO replay here is pure. Lots and disposals in the database are derived from a pool's trades
// by Replay and rebuilt whenever a trade is added, so the order trades arrive in never matters.
package invest

import (
	"fmt"
	"math/big"
	"sort"
	"time"
)

// Trade is one acquisition or transfer in a pool, for one instrument.
type Trade struct {
	ID              int64
	Side            string // buy, sell
	Date            time.Time
	Seq             int
	Qty             *big.Rat
	GrossPaise      int64 // qty x rate
	DeductiblePaise int64 // charges added to cost (buy) or deducted from proceeds (sell)
}

// Lot is what one buy left in the pool.
type Lot struct {
	TradeID      int64
	AcquiredOn   time.Time
	QtyOriginal  *big.Rat
	QtyRemaining *big.Rat
	CostPaise    int64 // gross + deductible charges of the buy
	consumed     *big.Rat
	costTaken    int64
}

// Disposal is the part of one sell drawn from one lot.
type Disposal struct {
	SellTradeID   int64
	LotTradeID    int64
	AcquiredOn    time.Time
	SoldOn        time.Time
	Qty           *big.Rat
	ProceedsPaise int64 // the sell's gross value, apportioned by quantity
	TransferPaise int64 // the sell's deductible charges, apportioned by quantity
	CostPaise     int64
	Speculative   bool
}

// Short is a sell that the pool's known acquisitions cannot cover.
type Short struct {
	TradeID int64
	Date    time.Time
	Missing *big.Rat
}

// Result of a replay.
type Result struct {
	Lots      []*Lot
	Disposals []Disposal
	Shorts    []Short
}

// Replay runs a pool's trades for one instrument in order and draws every sell from the oldest
// lots first. Within a day, buys come before sells, so a same-day buy can feed a same-day sale.
//
// intraday marks same-day buy and sell of a demat pool: the quantity bought and sold on one day is
// squared off against that day's own buys first, and those disposals are speculative (business
// income, not capital gains). Fund folios pass false: buying and redeeming units on one day is not
// intraday trading.
//
// Costs and proceeds are apportioned by cumulative quantity with rounding to the paisa, so a lot
// drawn down to zero has given away exactly its cost and a sell exactly its proceeds.
func Replay(trades []Trade, intraday bool) (*Result, error) {
	ts := append([]Trade(nil), trades...)
	sort.SliceStable(ts, func(i, j int) bool {
		a, b := ts[i], ts[j]
		if !a.Date.Equal(b.Date) {
			return a.Date.Before(b.Date)
		}
		if a.Side != b.Side {
			return a.Side == "buy"
		}
		if a.Seq != b.Seq {
			return a.Seq < b.Seq
		}
		return a.ID < b.ID
	})
	res := &Result{}
	// Same-day square-off budget per date.
	budget := map[time.Time]*big.Rat{}
	if intraday {
		buys, sells := map[time.Time]*big.Rat{}, map[time.Time]*big.Rat{}
		for _, t := range ts {
			m := buys
			if t.Side == "sell" {
				m = sells
			}
			if m[t.Date] == nil {
				m[t.Date] = new(big.Rat)
			}
			m[t.Date].Add(m[t.Date], t.Qty)
		}
		for day, s := range sells {
			if b := buys[day]; b != nil {
				budget[day] = minRat(b, s)
			}
		}
	}
	for _, t := range ts {
		if t.Qty == nil || t.Qty.Sign() <= 0 {
			return nil, fmt.Errorf("trade %d has no quantity", t.ID)
		}
		switch t.Side {
		case "buy":
			res.Lots = append(res.Lots, &Lot{TradeID: t.ID, AcquiredOn: t.Date, QtyOriginal: new(big.Rat).Set(t.Qty),
				QtyRemaining: new(big.Rat).Set(t.Qty), CostPaise: t.GrossPaise + t.DeductiblePaise, consumed: new(big.Rat)})
		case "sell":
			sellTaken := new(big.Rat)
			var proceedsTaken, transferTaken int64
			need := new(big.Rat).Set(t.Qty)
			draw := func(l *Lot, spec bool, limit *big.Rat) {
				q := minRat(need, l.QtyRemaining)
				if limit != nil {
					q = minRat(q, limit)
				}
				if q.Sign() <= 0 {
					return
				}
				l.consumed.Add(l.consumed, q)
				l.QtyRemaining.Sub(l.QtyRemaining, q)
				costTo := apportion(l.CostPaise, l.consumed, l.QtyOriginal)
				cost := costTo - l.costTaken
				l.costTaken = costTo
				sellTaken.Add(sellTaken, q)
				pTo := apportion(t.GrossPaise, sellTaken, t.Qty)
				xTo := apportion(t.DeductiblePaise, sellTaken, t.Qty)
				res.Disposals = append(res.Disposals, Disposal{SellTradeID: t.ID, LotTradeID: l.TradeID, AcquiredOn: l.AcquiredOn,
					SoldOn: t.Date, Qty: new(big.Rat).Set(q), ProceedsPaise: pTo - proceedsTaken, TransferPaise: xTo - transferTaken,
					CostPaise: cost, Speculative: spec})
				proceedsTaken, transferTaken = pTo, xTo
				need.Sub(need, q)
				if limit != nil {
					limit.Sub(limit, q)
				}
			}
			if b := budget[t.Date]; b != nil && b.Sign() > 0 {
				for _, l := range res.Lots {
					if need.Sign() == 0 || b.Sign() == 0 {
						break
					}
					if l.AcquiredOn.Equal(t.Date) {
						draw(l, true, b)
					}
				}
			}
			for _, l := range res.Lots {
				if need.Sign() == 0 {
					break
				}
				draw(l, false, nil)
			}
			if need.Sign() > 0 {
				res.Shorts = append(res.Shorts, Short{TradeID: t.ID, Date: t.Date, Missing: need})
			}
		default:
			return nil, fmt.Errorf("trade %d: side %q", t.ID, t.Side)
		}
	}
	return res, nil
}

// apportion is round(total x part / whole), halves away from zero.
func apportion(total int64, part, whole *big.Rat) int64 {
	if part.Cmp(whole) == 0 {
		return total
	}
	r := new(big.Rat).Mul(new(big.Rat).SetInt64(total), part)
	r.Quo(r, whole)
	return roundRat(r)
}

func roundRat(r *big.Rat) int64 {
	num, den := new(big.Int).Set(r.Num()), r.Denom()
	neg := num.Sign() < 0
	num.Abs(num)
	q, m := new(big.Int).QuoRem(num, den, new(big.Int))
	if new(big.Int).Mul(m, big.NewInt(2)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	return q.Int64()
}

func minRat(a, b *big.Rat) *big.Rat {
	if a.Cmp(b) <= 0 {
		return new(big.Rat).Set(a)
	}
	return new(big.Rat).Set(b)
}

// Qty parses a decimal quantity ("10", "12.3456").
func Qty(s string) (*big.Rat, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("quantity %q is not a number", s)
	}
	return r, nil
}

// QtyText formats a quantity as NUMERIC(20,6) text, trailing zeros dropped.
func QtyText(r *big.Rat) string {
	s := r.FloatString(6)
	for len(s) > 1 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	if s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	return s
}
