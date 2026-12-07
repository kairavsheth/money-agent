package dictation

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ingest"
)

// Fill is what the member said about one card, read into the card's fields. The phone puts it on
// the card for them to see and save; nothing is filed here.
type Fill struct {
	Heard     string   `json:"heard"`
	Category  string   `json:"category,omitempty"`
	For       string   `json:"for,omitempty"` // me | family | shared | member:<id>
	SplitWith []string `json:"split_with,omitempty"`
	ContextID int64    `json:"context_id,omitempty"`
	Note      string   `json:"note,omitempty"`
	// NotPayment: they said it isn't a payment ("ignore this", "duplicate").
	NotPayment bool `json:"not_payment,omitempty"`
	// SelfTransfer: money moved between their own accounts ("self transfer", "to my own account").
	// It is paired with the other account's side, not dropped.
	SelfTransfer bool `json:"self_transfer,omitempty"`
	// Understood lists what was taken from the words, for the toast: "Food · Dining", "split with Rohan".
	Understood []string `json:"understood"`
}

// Running is an active context a card can be put in.
type Running struct {
	ID   int64
	Name string
}

var (
	forMemberRe = regexp.MustCompile(`\b(?:for|on behalf of|paid for|bought for|gift for)\s+(?:my\s+)?([a-z]+)\b`)
	notPayRe    = regexp.MustCompile(`\b(?:not a payment|ignore( this| it)?|duplicate)\b`)
	selfRe      = regexp.MustCompile(`\b(?:self[ -]?transfer|own account|my own account|transfer(?:red)? to (?:my|own)|between (?:my|our) accounts|moved (?:it )?to my)\b`)
	justMeRe    = regexp.MustCompile(`\b(?:just me|only me|for me|for myself|mine|personal)\b`)
)

// ReadCard reads what the member said about card proposal pid. merchant is the card's payee, so
// "swiggy" need not be said again; the model is asked for a category only when the words name none.
func (s *Service) ReadCard(ctx context.Context, q db.Q, hh, me int64, text, merchant string, running []Running) (Fill, error) {
	text = ingest.Redact(strings.TrimSpace(text))
	f := Fill{Heard: text, Understood: []string{}}
	t := normalise(text)
	if t == "" {
		return f, nil
	}
	if selfRe.MatchString(t) {
		f.SelfTransfer = true
		f.Understood = append(f.Understood, "transfer between your own accounts")
		return f, nil
	}
	if notPayRe.MatchString(t) {
		f.NotPayment = true
		f.Understood = append(f.Understood, "not a payment")
		return f, nil
	}
	ms, err := members(ctx, q, hh)
	if err != nil {
		return f, err
	}

	// What it was.
	f.Category = CategoryFor(t)
	if f.Category == "" && s.Models != nil {
		if in, err := s.Models.Intent(ctx, hh, 0, text+" (paid to "+merchant+")", s.now()); err == nil && in != nil &&
			strings.HasPrefix(in.Category, "Expenses:") {
			f.Category = in.Category
		}
	}
	if f.Category != "" {
		f.Understood = append(f.Understood, categorize.Label(f.Category))
	}

	// Who it was for.
	switch {
	case isSplit(t) || splitWith(t) != nil:
		f.For, f.SplitWith = "shared", splitWith(t)
		if len(f.SplitWith) > 0 {
			f.Understood = append(f.Understood, "split with "+strings.Join(f.SplitWith, ", "))
		} else {
			f.Understood = append(f.Understood, "split")
		}
	case hasAnyWord(t, "family", "household", "home", "house", "ghar", "ghar ka", "everyone"):
		f.For = "family"
		f.Understood = append(f.Understood, "for the household")
	case justMeRe.MatchString(t):
		f.For = "me"
		f.Understood = append(f.Understood, "just you")
	default:
		for _, m := range forMemberRe.FindAllStringSubmatch(t, -1) {
			if id := resolvePerson(m[1], ms); id != nil {
				if *id == me {
					f.For = "me"
				} else {
					f.For = "member:" + strconv.FormatInt(*id, 10)
					for _, x := range ms {
						if x.ID == *id {
							f.Understood = append(f.Understood, "for "+x.Name)
						}
					}
				}
				break
			}
		}
	}

	// Which plan.
	for _, r := range running {
		n := normalise(r.Name)
		short := strings.TrimSuffix(n, " trip")
		if n != "" && (strings.Contains(t, n) || (len(short) >= 3 && containsWord(t, short))) {
			f.ContextID = r.ID
			f.Understood = append(f.Understood, r.Name)
			break
		}
	}

	// Everything said is kept as the note, so "dinner at Toit with the team" isn't lost.
	f.Note = text
	if len(f.Note) > 300 {
		f.Note = f.Note[:300]
	}
	return f, nil
}

// ResolveMember finds the household member a name or relation ("dad", "Priya") means; nil when
// none or several do.
func ResolveMember(ctx context.Context, q db.Q, hh int64, word string) (*int64, error) {
	ms, err := members(ctx, q, hh)
	if err != nil {
		return nil, err
	}
	return resolvePerson(word, ms), nil
}
