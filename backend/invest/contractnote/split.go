package contractnote

import (
	"errors"
	"fmt"
	"math/bits"
	"sort"
)

// Splitting a note's aggregated charges across its scrips.
//
// A contract note prints one set of charges for the whole note, but they must be attributed to
// individual scrips: on a buy a deductible charge folds into that scrip's cost of acquisition, and
// on a sell it reduces that scrip's capital gain. Each charge carries its own split method. The
// split is total-preserving: every row sums back to the charge's own signed paise (largest
// remainder rounding), so nothing is lost or invented.

// Apportion splits total across weights by largest remainder, so the parts sum to total exactly.
// It is sign-aware: a negative total (a credit) splits like its magnitude and the parts carry the
// sign. A negative weight counts as zero. When the weights sum to zero the first part takes
// everything, so nothing is lost. Use it for any total-preserving split, such as spreading a sell's
// deductible charges over its FIFO batch draws by quantity.
func Apportion(total int64, weights []int64) []int64 {
	if len(weights) == 0 {
		return nil
	}
	sign := int64(1)
	if total < 0 {
		sign = -1
	}
	parts := largestRemainder(uint64(total*sign), weights)
	out := make([]int64, len(parts))
	for i, p := range parts {
		out[i] = int64(p) * sign
	}
	return out
}

func largestRemainder(total uint64, weights []int64) []uint64 {
	out := make([]uint64, len(weights))
	var sum uint64
	for _, w := range weights {
		if w > 0 {
			sum += uint64(w)
		}
	}
	if sum == 0 || total == 0 {
		out[0] = total
		return out
	}
	rem := make([]uint64, len(weights))
	var assigned uint64
	for i, w := range weights {
		if w <= 0 {
			continue
		}
		// total*w can pass 64 bits, so go through the 128-bit product. w <= sum keeps the quotient
		// within 64 bits.
		hi, lo := bits.Mul64(total, uint64(w))
		out[i], rem[i] = bits.Div64(hi, lo, sum)
		assigned += out[i]
	}
	order := make([]int, len(weights))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return rem[order[a]] > rem[order[b]] })
	for oi := 0; assigned < total; oi++ {
		out[order[oi%len(order)]]++
		assigned++
	}
	return out
}

// SplitCharges allocates every charge across the note's buy and sell trades by the charge's Split
// method. perTrade[c][t] is the paise of charge c that falls on trade t, for deductible and
// non-deductible charges alike; a trade that is not a plain buy or sell takes nothing, and each row
// sums to Charges[c].Paise exactly. Brokerage splits evenly, the rest proportionally to trade
// value; when every trade is valueless a proportional split falls back to even.
//
// It errors when a charge has no buy or sell to land on, since its paise would be lost.
func SplitCharges(n Note) (perTrade [][]int64, err error) {
	var idx []int
	for i, t := range n.Trades {
		if t.Side == "buy" || t.Side == "sell" {
			idx = append(idx, i)
		}
	}
	perTrade = make([][]int64, len(n.Charges))
	for ci, c := range n.Charges {
		row := make([]int64, len(n.Trades))
		perTrade[ci] = row
		if c.Paise == 0 {
			continue
		}
		if len(idx) == 0 {
			return nil, errors.New("contractnote: the note has no buy or sell trade to split its charges across")
		}
		weights := make([]int64, len(idx))
		switch c.Split {
		case SplitEvenly:
			for i := range weights {
				weights[i] = 1
			}
		case SplitProportional, "":
			var sum int64
			for i, ti := range idx {
				w := n.Trades[ti].Amount
				if w < 0 {
					w = -w
				}
				weights[i], sum = w, sum+w
			}
			if sum == 0 {
				for i := range weights {
					weights[i] = 1
				}
			}
		default:
			return nil, fmt.Errorf("contractnote: charge %q has an unknown split method %q", c.Name, c.Split)
		}
		for i, share := range Apportion(c.Paise, weights) {
			row[idx[i]] = share
		}
	}
	return perTrade, nil
}
