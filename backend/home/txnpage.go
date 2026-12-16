package home

import (
	"fmt"
	"sort"
)

// PageFacts is what decides a transaction page's blocks and their order.
type PageFacts struct {
	EntryID    int64
	ProposalID int64
	// Pending: the payment still waits on an answer; the question comes first.
	Pending bool
	// SplitwiseShare: a Splitwise share someone else paid (its category is changed on its own).
	SplitwiseShare bool
	// SplitStatus: the Splitwise side of a split payment (none | waiting | creating | created | matched | ...).
	SplitStatus  string
	SplitDiffers bool
	// Row is the History row (nil for a payment not posted yet).
	Row *Row
	// UnpairedLink: a Splitwise item the member paid that no bank or card payment matched yet;
	// UnpairedPicks are the payments it may be, best first.
	UnpairedLink  int64
	UnpairedPicks []BlockItem
	// Usual: from the association graph, how often this payee is split ("split") or put in a plan
	// ("plan"), 0..1. The editors that are not urgent come in that order, most usual first.
	Usual map[string]float64
	// ReadOnly: another member's payment, opened from a link or History's Family view. It shows
	// what it is and where it came from, with no editors.
	ReadOnly bool
	// Owner: whose payment it is (the spender, else the account's owner), for a read-only page.
	Owner string
}

// PageHead is the figure and name a page opens with: what the member paid, else their share,
// else what moved.
func PageHead(r Row) (int64, string) {
	switch {
	case r.Kind == "spend" && r.PaidByMePaise > 0:
		return -r.PaidByMePaise, r.Name
	case r.Kind == "spend":
		return -r.MySharePaise, r.Name
	}
	return r.AmountPaise, r.Name
}

// TxnPage is the transaction page as one card of blocks: who carries what, then the editors in the
// order this payment needs them (an open question or a split still missing on Splitwise first),
// then the facts and where it came from.
func TxnPage(f PageFacts) []Block {
	if f.ReadOnly {
		who := "someone else's"
		if f.Owner != "" {
			who = f.Owner + "'s"
		}
		return []Block{
			{Type: "text", Tone: "muted", Text: "This is " + who + " payment. You can look, but only they can change it."},
			{Type: "facts", EntryID: f.EntryID, ProposalID: f.ProposalID},
			{Type: "sources", EntryID: f.EntryID, ProposalID: f.ProposalID},
		}
	}
	out := []Block{}
	if r := f.Row; r != nil && (r.OthersSharePaise != 0 || r.Payer != nil) {
		b := Block{Type: "share_bar", TotalPaise: r.MySharePaise + r.OthersSharePaise, Items: []BlockItem{Paise("You", r.MySharePaise)}}
		others := "Others"
		if r.Person != "" {
			others = r.Person
		}
		if r.OthersSharePaise != 0 {
			b.Items = append(b.Items, Paise(others, r.OthersSharePaise))
		}
		switch {
		case r.Payer != nil:
			b.Label = r.Payer.Name + " paid"
		case r.PaidByMePaise > 0:
			b.Label = "You paid"
		}
		if r.ShareStatus == "expected" {
			b.Tone = "expected"
		}
		out = append(out, b)
	}
	editor := func(t string) Block { return Block{Type: t, EntryID: f.EntryID, ProposalID: f.ProposalID} }
	if f.UnpairedLink > 0 {
		// Its category lives on the bank or card payment, so that comes first: which one was it?
		if len(f.UnpairedPicks) > 0 {
			out = append(out, Block{Type: "pick_payment", Label: "Which payment was it? Its category goes on that payment.",
				Path: fmt.Sprintf("/splitwise/items/%d/match", f.UnpairedLink), Items: f.UnpairedPicks})
		} else {
			out = append(out, Block{Type: "text", Tone: "muted",
				Text: "No bank or card payment matches this yet. Once it shows up it joins this row, and you pick the category there."})
		}
	}
	split := f.EntryID > 0 && f.SplitStatus != "" && f.SplitStatus != "none"
	splitOpen := split && (f.SplitDiffers || f.SplitStatus == "waiting" || f.SplitStatus == "creating")
	if f.Pending && f.ProposalID > 0 {
		out = append(out, editor("payment"))
	}
	if splitOpen {
		out = append(out, editor("splitwise"))
	}
	switch {
	case f.Pending:
	case f.ProposalID > 0:
		out = append(out, editor("payment"))
	case f.SplitwiseShare && f.UnpairedLink == 0:
		out = append(out, editor("category"))
	}
	type opt struct {
		b   Block
		use string
	}
	var rest []opt
	if f.EntryID > 0 {
		rest = append(rest, opt{editor("plan"), "plan"})
	}
	if split && !splitOpen {
		rest = append(rest, opt{editor("splitwise"), "split"})
	}
	if f.ProposalID > 0 {
		rest = append(rest, opt{editor("people"), "split"})
	}
	sort.SliceStable(rest, func(i, j int) bool { return f.Usual[rest[i].use] > f.Usual[rest[j].use] })
	for _, o := range rest {
		out = append(out, o.b)
	}
	return append(out, editor("comments"), editor("facts"), editor("sources"))
}
