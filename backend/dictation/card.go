package dictation

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/kin"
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
	// Cash: the other side is the speaker's cash wallet ("cash deposit", "I deposited cash",
	// "took out cash"). Money in is cash they paid in; money out is cash they withdrew.
	Cash bool `json:"cash,omitempty"`
	// By: another member made the payment ("dad spent it"); 0 when not said or the speaker did.
	By int64 `json:"by,omitempty"`
	// Which: a name or relation fitted several members; ask which one before filing.
	Which *Which `json:"which,omitempty"`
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
	cashRe      = regexp.MustCompile(`\b(?:cash dep(?:osit(?:ed)?)?|deposit(?:ed)? (?:the |some |my )?cash|cash (?:i |we )?(?:deposited|paid in|put in)|(?:put|paid) (?:in )?cash (?:in|into)|(?:transfer(?:red)?|moved?) from (?:my )?cash|from (?:my )?cash to (?:my |the )?(?:a/?c|account|bank)|cash withdrawal|withdrew cash|took out cash|(?:to|into) (?:my )?cash(?: wallet)?|atm withdrawal)\b`)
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
	if cashRe.MatchString(t) {
		f.Cash = true
		f.Understood = append(f.Understood, "cash, from or to your wallet")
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
	fam, err := kin.Load(ctx, q, hh, me)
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
			hits := fam.Resolve(m[1])
			if len(hits) > 1 {
				f.Which = whichOf(m[1], hits)
				break
			}
			if len(hits) == 1 {
				if hits[0].ID == me {
					f.For = "me"
				} else {
					f.For = "member:" + strconv.FormatInt(hits[0].ID, 10)
					f.Understood = append(f.Understood, "for "+named(hits[0]))
				}
				break
			}
		}
	}

	// Who made it: "dad spent it", "paid by mom", "papa ne kiya".
	if who, which := spentBy(fam, t); which != nil {
		f.Which = which
	} else if who != nil && who.ID != me {
		f.By = who.ID
		f.Understood = append(f.Understood, named(*who)+" made it")
	}

	// "split with dad": a member's name, so Splitwise contacts can match it.
	for i, n := range f.SplitWith {
		if m := fam.One(n); m != nil && m.ID != me {
			f.SplitWith[i] = m.Name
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
func ResolveMember(ctx context.Context, q db.Q, hh, me int64, word string) (*int64, error) {
	return resolvePerson(ctx, q, hh, me, word)
}

// named is "Nitin (Dad)" when the speaker has a relation for them, else the name.
func named(m kin.Member) string {
	if l := m.Label(); l != m.Name {
		return m.Name + " (" + l + ")"
	}
	return m.Name
}

// Which asks which member a word meant when it fits several ("Which one: Nitin or Rekha?").
type Which struct {
	Word    string       `json:"word"`
	Members []WhichEntry `json:"members"`
}

type WhichEntry struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func whichOf(word string, hits []kin.Member) *Which {
	w := &Which{Word: word}
	for _, h := range hits {
		w.Members = append(w.Members, WhichEntry{h.ID, named(h)})
	}
	return w
}

// Question is the line the phone shows: "Which "dad": Nitin or Ramesh?".
func (w *Which) Question() string {
	var names []string
	for _, m := range w.Members {
		names = append(names, m.Name)
	}
	last := names[len(names)-1]
	list := last
	if len(names) > 1 {
		list = strings.Join(names[:len(names)-1], ", ") + " or " + last
	}
	return "Which “" + w.Word + "”: " + list + "? Say the name."
}

var (
	byVerbRe  = regexp.MustCompile(`\b(?:spent|paid|made|bought|ordered|used|did|booked|swiped)\b`)
	byAfterRe = regexp.MustCompile(`\b(?:spent|paid|made|bought|ordered|used|booked|done) by ((?:my )?[a-z]+(?: [a-z]+){0,3})`)
	neRe      = regexp.MustCompile(`\b((?:[a-z]+ ){0,2}[a-z]+) ne\b`)
)

// spentBy finds who made the payment in words: "<who> spent/paid/bought ...", "paid by <who>",
// "<who> ne kiya". The phrase is read from the speaker's side; several fits ask which one.
func spentBy(fam kin.Family, t string) (*kin.Member, *Which) {
	try := func(words []string, fromEnd bool) (*kin.Member, *Which, bool) {
		for n := min(4, len(words)); n >= 1; n-- {
			var part []string
			if fromEnd {
				part = words[len(words)-n:]
			} else {
				part = words[:n]
			}
			phrase := strings.Join(part, " ")
			hits := fam.Resolve(phrase)
			if len(hits) > 1 {
				return nil, whichOf(phrase, hits), true
			}
			if len(hits) == 1 {
				return &hits[0], nil, true
			}
		}
		return nil, nil, false
	}
	if m := byAfterRe.FindStringSubmatch(t); m != nil {
		if who, w, ok := try(strings.Fields(m[1]), false); ok {
			return who, w
		}
	}
	if m := neRe.FindStringSubmatch(t); m != nil {
		if who, w, ok := try(strings.Fields(m[1]), true); ok {
			return who, w
		}
	}
	for _, loc := range byVerbRe.FindAllStringIndex(t, -1) {
		before := strings.Fields(t[:loc[0]])
		// "I paid", "we bought": only the words right before the verb count.
		if who, w, ok := try(before[max(0, len(before)-4):], true); ok {
			return who, w
		}
	}
	return nil, nil
}
