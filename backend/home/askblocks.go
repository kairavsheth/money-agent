package home

import "sort"

// AskBlocks are the blocks under an Ask answer, from the rows it cites (already read as the member,
// so nothing they can't see is counted). The model only names a view; every figure is worked out
// here (Kairav, 2026-12-10, "Widgets and UI rework" item 7):
//
//	total        what the cited payments come to: the member's share, and what they paid when it differs
//	by_category  the member's share per category, as bars
//	list, none   nothing beyond the rows themselves
//
// With no view named, two or more cited payments get the total, and the bars when they span two or
// more categories.
func AskBlocks(rows []Row, view string) []Block {
	out := []Block{}
	var spend []Row
	for _, r := range rows {
		if r.Kind == "spend" {
			spend = append(spend, r)
		}
	}
	if view == "list" || view == "none" || len(spend) == 0 || (view == "" && len(spend) < 2) {
		return out
	}
	var mine, paid int64
	byCat := map[string]int64{}
	for _, r := range spend {
		mine += r.MySharePaise
		paid += r.PaidByMePaise
		cat := r.Category
		if cat == "" {
			cat = "Uncategorised"
		}
		byCat[cat] += r.MySharePaise
	}
	if view == "" || view == "total" {
		items := []BlockItem{Paise(plural(len(spend), "payment")+", your share", mine)}
		if paid != mine {
			items = append(items, Paise("What you paid", paid))
		}
		out = append(out, Block{Type: "amounts", Items: items})
	}
	if (view == "" && len(byCat) >= 2) || view == "by_category" {
		var items []BlockItem
		for c, v := range byCat {
			items = append(items, Paise(c, v))
		}
		sort.Slice(items, func(i, j int) bool {
			if *items[i].Paise != *items[j].Paise {
				return *items[i].Paise > *items[j].Paise
			}
			return items[i].Label < items[j].Label
		})
		if len(items) > 6 {
			items = items[:6]
		}
		out = append(out, Block{Type: "compare", Items: items})
	}
	return out
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return itoa(int64(n)) + " " + word + "s"
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
