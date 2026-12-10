package home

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
}

// TxnPage is the transaction page as one card of blocks: who carries what, then the editors in the
// order this payment needs them (an open question or a split still missing on Splitwise first),
// then the facts and where it came from.
func TxnPage(f PageFacts) []Block {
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
		if r.Payer != nil {
			b.Label = r.Payer.Name + " paid"
		}
		if r.ShareStatus == "expected" {
			b.Tone = "expected"
		}
		out = append(out, b)
	}
	editor := func(t string) Block { return Block{Type: t, EntryID: f.EntryID, ProposalID: f.ProposalID} }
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
	case f.SplitwiseShare:
		out = append(out, editor("category"))
	}
	if f.EntryID > 0 {
		out = append(out, editor("plan"))
	}
	if split && !splitOpen {
		out = append(out, editor("splitwise"))
	}
	if f.ProposalID > 0 {
		out = append(out, editor("people"))
	}
	return append(out, editor("comments"), editor("facts"), editor("sources"))
}
