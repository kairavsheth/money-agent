package allow

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Answer is what an approver's words mean.
type Answer struct {
	Action      string // approve, decline, paid, "" (not understood)
	AmountPaise *int64 // "ok, but 1500": approve for this instead
	Note        string // the words themselves, passed to the requester
}

var (
	yesWords  = regexp.MustCompile(`(?i)^\s*(yes|yeah|yep|ok|okay|k|sure|fine|done|approve[d]?|go ahead|haan|ha|theek hai|thik hai)\b`)
	noWords   = regexp.MustCompile(`(?i)^\s*(no|nope|nah|not now|decline[d]?|reject(ed)?|nahi|na)\b`)
	paidWords = regexp.MustCompile(`(?i)\b(paid|gave|given|handed)\b.*\b(cash|already)\b|\b(cash|already)\b.*\b(paid|gave|given|handed)\b`)
	amountRe  = regexp.MustCompile(`(?:₹|rs\.?|inr)?\s*([0-9][0-9,]*)(?:\.([0-9]{1,2}))?\s*(k)?\b`)
)

// ParseAnswer reads an approver's reply in their own words. Numbers come from the words, never a
// model: "ok but 1500" approves ₹1,500; "no, you got some last week" declines with that note.
func ParseAnswer(text string) Answer {
	t := strings.TrimSpace(text)
	a := Answer{Note: t}
	switch {
	case paidWords.MatchString(t):
		a.Action = "paid"
		return a
	case noWords.MatchString(t):
		a.Action = "decline"
		return a
	case yesWords.MatchString(t):
		a.Action = "approve"
	}
	if m := amountRe.FindStringSubmatch(t); m != nil {
		whole, err := strconv.ParseInt(strings.ReplaceAll(m[1], ",", ""), 10, 64)
		if err == nil && whole > 0 {
			p := whole * 100
			if m[2] != "" {
				f := m[2]
				if len(f) == 1 {
					f += "0"
				}
				frac, _ := strconv.ParseInt(f, 10, 64)
				p += frac
			}
			if m[3] != "" {
				p *= 1000
			}
			// Under ₹10 is a count ("yes, 2 books"), not an amount.
			if p >= 1000 && p <= MaxPaise {
				a.AmountPaise = &p
				if a.Action == "" {
					a.Action = "approve"
				}
			}
		}
	}
	return a
}

// ReplyResult is what the phone shows after a reply.
type ReplyResult struct {
	Filed    bool    `json:"filed"`
	Done     string  `json:"done,omitempty"`
	Question string  `json:"question,omitempty"`
	Request  Request `json:"request"`
}

// Reply answers a request card in words.
func Reply(ctx context.Context, q db.Q, by Member, id int64, text string) (ReplyResult, error) {
	r, err := GetRequest(ctx, q, by, id)
	if err != nil {
		return ReplyResult{}, err
	}
	a := ParseAnswer(text)
	switch {
	case a.Action == "paid":
		r, err = MarkPaid(ctx, q, by, id, "cash")
		return ReplyResult{Filed: err == nil, Done: "Marked paid", Request: r}, err
	case r.Status == "approved" && a.Action == "decline" && r.Kind == "allowance":
		r, err = Cancel(ctx, q, by, id)
		return ReplyResult{Filed: err == nil, Done: "Skipped this time", Request: r}, err
	case r.Status != "pending":
		return ReplyResult{Request: r, Question: "It's already " + r.Status + ". Paid it in cash? Say \"paid in cash\"."}, nil
	case a.Action == "approve":
		note := ""
		if a.AmountPaise != nil || !yesWords.MatchString(a.Note) || len(a.Note) > 12 {
			note = a.Note
		}
		r, err = Decide(ctx, q, by, id, true, a.AmountPaise, note)
		return ReplyResult{Filed: err == nil, Done: "Approved " + Rupees(r.AmountPaise) + ". Pay it from the card", Request: r}, err
	case a.Action == "decline":
		r, err = Decide(ctx, q, by, id, false, nil, a.Note)
		return ReplyResult{Filed: err == nil, Done: "Told " + r.Requester + " no", Request: r}, err
	}
	return ReplyResult{Request: r, Question: "Approve it, say a different amount, or say no (with a reason if you like)?"}, nil
}
