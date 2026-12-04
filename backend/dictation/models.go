package dictation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/router"
)

// Models is the model side of dictation. Nil means deterministic only: audio can't be transcribed
// and an unsure reading goes back to the phone as it is.
type Models interface {
	// Transcribe turns audio into text (router task dictation_transcribe).
	Transcribe(ctx context.Context, hh, dictationID int64, audio []byte, mime string) (string, error)
	// Intent reads a transcript the parser is unsure of (router task dictation_intent).
	Intent(ctx context.Context, hh, dictationID int64, transcript string, now time.Time) (*Intent, error)
	// Label records the member's confirmed (or edited) reading of a model's answer.
	Label(ctx context.Context, hh, dictationID int64, transcript string, in Intent, edited bool, member int64) error
}

// RouterModels runs dictation through the model router.
type RouterModels struct{ R *router.Router }

func subject(id int64) string { return fmt.Sprintf("dictation:%d", id) }

func (m RouterModels) Transcribe(ctx context.Context, hh, id int64, audio []byte, mime string) (string, error) {
	res, err := m.R.Run(ctx, router.Call{HouseholdID: hh, Task: "dictation_transcribe", Subject: subject(id),
		Audio: audio, AudioMIME: mime})
	if err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(res.Output, &s); err != nil {
		return "", fmt.Errorf("dictation_transcribe output: %w", err)
	}
	return strings.TrimSpace(s), nil
}

const intentSystem = `You read one short note a member of an Indian household dictated to their money app, in English or
Hinglish. Say what they want:
- expense: they paid for something (say whether with cash or an account, and what for or where)
- split: an expense they shared with other people
- float: they handed cash to a family member to spend for the household
- reminder: remind them later (refund: money a merchant should give back; todo: anything else)
- question: they ask how much was spent (scope: trip, today, week, month, last_month or year; category if named)
- context: they are on a trip or away (place, until when), or start a budgeted event or project such as a wedding,
  a party or a renovation (what it is as "what", the budget as the amount)
- unknown: none of these.
Copy every value exactly as it is spoken in the note: the amount as said ("450", "5k", "1.2 lakh", "paanch sau"),
the account words ("hdfc card"), what it was for, the merchant or person, the words that name the date ("Friday",
"15th", "kal"), the category, the place and the words for until when. Never compute, convert or guess a value;
use null for anything not said. split_with lists the people named, as said. confidence is your probability,
from 0 to 1, that the whole reading is right.`

var intentSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["intent", "amount", "paid_with", "account", "what", "counterparty", "spent_for", "split_with",
               "person", "reminder_kind", "date", "scope", "category", "place", "until", "confidence"],
  "properties": {
    "intent":        {"type": "string", "enum": ["expense", "split", "float", "reminder", "question", "context", "unknown"]},
    "amount":        {"type": ["string", "null"], "x-literal": "text"},
    "paid_with":     {"type": ["string", "null"], "enum": ["cash", "account", null]},
    "account":       {"type": ["string", "null"], "x-literal": "text"},
    "what":          {"type": ["string", "null"], "x-literal": "text"},
    "counterparty":  {"type": ["string", "null"], "x-literal": "text"},
    "spent_for":     {"type": ["string", "null"], "enum": ["family", "shared", "member", null]},
    "split_with":    {"type": "array", "maxItems": 10, "items": {"type": "string", "x-literal": "text"}},
    "person":        {"type": ["string", "null"], "x-literal": "text"},
    "reminder_kind": {"type": ["string", "null"], "enum": ["refund", "todo", null]},
    "date":          {"type": ["string", "null"], "x-literal": "text"},
    "scope":         {"type": ["string", "null"], "enum": ["trip", "today", "week", "month", "last_month", "year", null]},
    "category":      {"type": ["string", "null"], "x-literal": "text"},
    "place":         {"type": ["string", "null"], "x-literal": "text"},
    "until":         {"type": ["string", "null"], "x-literal": "text"},
    "confidence":    {"type": "number", "minimum": 0, "maximum": 1}
  }
}`)

type intentOutput struct {
	Intent       string   `json:"intent"`
	Amount       *string  `json:"amount"`
	PaidWith     *string  `json:"paid_with"`
	Account      *string  `json:"account"`
	What         *string  `json:"what"`
	Counterparty *string  `json:"counterparty"`
	SpentFor     *string  `json:"spent_for"`
	SplitWith    []string `json:"split_with"`
	Person       *string  `json:"person"`
	ReminderKind *string  `json:"reminder_kind"`
	Date         *string  `json:"date"`
	Scope        *string  `json:"scope"`
	Category     *string  `json:"category"`
	Place        *string  `json:"place"`
	Until        *string  `json:"until"`
	Confidence   float64  `json:"confidence"`
}

func str(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

// FromModel turns the model's copied words into an Intent. Amounts and dates are read here, in code,
// from the words the model copied (which the router checked appear in the transcript).
func FromModel(o intentOutput, now time.Time) Intent {
	today := dateOf(now)
	in := Intent{Intent: o.Intent, PaidWith: str(o.PaidWith), AccountHint: str(o.Account), What: str(o.What),
		Counterparty: str(o.Counterparty), SpentFor: str(o.SpentFor), SplitWith: o.SplitWith, Person: strings.ToLower(str(o.Person)),
		ReminderKind: str(o.ReminderKind), Scope: str(o.Scope), Place: titleCase(str(o.Place)), Confidence: o.Confidence}
	if in.PaidWith == "account" && in.AccountHint == "" {
		in.PaidWith = ""
	}
	if a := str(o.Amount); a != "" {
		if p, text, _ := findAmount(normalise(a)); p > 0 {
			in.AmountPaise, in.AmountText = p, text
		} else if p, err := strictRupees(a); err == nil {
			in.AmountPaise, in.AmountText = p, a
		}
	}
	if d := str(o.Date); d != "" {
		if t, ok := findDate(normalise(d), today); ok {
			in.DueOn = ymd(t)
		}
	}
	switch in.Intent {
	case Question:
		in.Category = strings.ToLower(str(o.Category))
		in.AmountPaise, in.AmountText = 0, ""
		if in.Scope == "" {
			in.Scope = "month"
		}
	case Expense, Split:
		in.Category = CategoryFor(in.What + " " + in.Counterparty + " " + str(o.Category))
		if in.Intent == Split {
			in.SpentFor = "shared"
		}
	case Float:
		in.PaidWith = "cash"
	case Reminder:
		if in.ReminderKind == "" {
			in.ReminderKind = "todo"
		}
		in.Text = in.What
		if in.ReminderKind == "refund" && in.Counterparty != "" {
			in.Text = "Refund from " + in.Counterparty
		}
	case Context:
		in.ContextKind = "trip"
		if in.Place == "" {
			in.Name = titleCase(in.What)
			in.ContextKind = ContextKindFor(in.What)
			in.BudgetPaise = in.AmountPaise
		}
		in.StartsOn = ymd(today)
		if u := str(o.Until); u != "" {
			if t, ok := findDate(normalise(u), today); ok {
				in.EndsOn = ymd(t)
			}
		}
	}
	for i, p := range in.SplitWith {
		in.SplitWith[i] = strings.ToLower(strings.TrimSpace(p))
	}
	return in
}

// strictRupees accepts a plain digit amount ("450", "1,200.50").
func strictRupees(s string) (int64, error) {
	p, _, n := findAmount(normalise(s))
	if n == 0 {
		return 0, fmt.Errorf("no amount in %q", s)
	}
	return p, nil
}

func (m RouterModels) Intent(ctx context.Context, hh, id int64, transcript string, now time.Time) (*Intent, error) {
	res, err := m.R.Run(ctx, router.Call{HouseholdID: hh, Task: "dictation_intent", Subject: subject(id),
		System: intentSystem, Input: transcript, Schema: intentSchema})
	if err != nil {
		return nil, err
	}
	var o intentOutput
	if err := json.Unmarshal(res.Output, &o); err != nil {
		return nil, fmt.Errorf("dictation_intent output: %w", err)
	}
	in := FromModel(o, now)
	return &in, nil
}

// LabelAnswer is the confirmed reading in the dictation_intent output's shape (the fields the task
// is scored on).
func LabelAnswer(in Intent) json.RawMessage {
	nul := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	b, _ := json.Marshal(map[string]any{"intent": in.Intent, "amount": nul(in.AmountText),
		"counterparty": nul(in.Counterparty), "date": nul(in.DueOn)})
	return b
}

func (m RouterModels) Label(ctx context.Context, hh, id int64, transcript string, in Intent, edited bool, member int64) error {
	src := "confirmed"
	if edited {
		src = "edited"
	}
	return m.R.Record(ctx, router.Label{HouseholdID: hh, Task: "dictation_intent", Subject: subject(id),
		Input: transcript, Answer: LabelAnswer(in), Source: src, MemberID: &member})
}
