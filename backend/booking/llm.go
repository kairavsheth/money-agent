package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/router"
)

// LLM reads an email the templates could not. It returns nil when the email is neither a booking
// confirmation nor a cancellation. An error wrapping router.ErrNeedsOwner means no model produced a
// valid reading and the owner has been asked; the email is not read again.
type LLM interface {
	ExtractBooking(ctx context.Context, householdID, rawEventID int64, sender, text string) (*Extracted, error)
}

// RouterLLM runs the email_extract task through the model router. Every value the model returns is
// marked x-literal and checked against the email by the router (amounts and dates must be written
// in it); amounts become paise and dates are parsed here, in code.
type RouterLLM struct {
	R *router.Router
}

const extractSystem = `You read one email that may confirm or cancel a travel or stay booking (flight, train, bus or hotel).
Account and card numbers are masked.
is_booking is true only when the email confirms a specific booking or cancels one; offers, newsletters, OTPs
and reminders without a booking reference are not bookings. is_cancellation is true when the email says the
booking has been cancelled.
Copy each field exactly as it is written in the email: reference (PNR, booking id or confirmation number),
provider (who sold the booking), start_date and end_date (journey date and return date, or check-in and
check-out, as printed with their year), origin and destination (place names; for a hotel, its city as
destination), amount (the total paid, digits as printed), refund_amount and refund_by (cancellations, if
printed), and cancellation_terms (the policy sentence). refund_within_days is the number of days within
which the refund is promised, if printed. Use null for anything not printed. Never compute, convert or guess
a value. confidence is your probability, from 0 to 1, that every field is right.`

var extractSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["is_booking", "is_cancellation", "kind", "reference", "provider", "start_date", "end_date",
               "origin", "destination", "amount", "refund_amount", "refund_by", "refund_within_days",
               "cancellation_terms", "confidence"],
  "properties": {
    "is_booking":         {"type": "boolean"},
    "is_cancellation":    {"type": "boolean"},
    "kind":               {"type": ["string", "null"], "enum": ["flight", "train", "bus", "hotel", null]},
    "reference":          {"type": ["string", "null"], "x-literal": "text", "maxLength": 40},
    "provider":           {"type": ["string", "null"], "x-literal": "text", "maxLength": 80},
    "start_date":         {"type": ["string", "null"], "x-literal": "date"},
    "end_date":           {"type": ["string", "null"], "x-literal": "date"},
    "origin":             {"type": ["string", "null"], "x-literal": "text", "maxLength": 60},
    "destination":        {"type": ["string", "null"], "x-literal": "text", "maxLength": 60},
    "amount":             {"type": ["string", "null"], "x-literal": "amount"},
    "refund_amount":      {"type": ["string", "null"], "x-literal": "amount"},
    "refund_by":          {"type": ["string", "null"], "x-literal": "date"},
    "refund_within_days": {"type": ["integer", "null"], "minimum": 0, "maximum": 90},
    "cancellation_terms": {"type": ["string", "null"], "x-literal": "text", "maxLength": 300},
    "confidence":         {"type": "number", "minimum": 0, "maximum": 1}
  }
}`)

// Output is the email_extract answer.
type Output struct {
	IsBooking        bool    `json:"is_booking"`
	IsCancellation   bool    `json:"is_cancellation"`
	Kind             *string `json:"kind"`
	Reference        *string `json:"reference"`
	Provider         *string `json:"provider"`
	StartDate        *string `json:"start_date"`
	EndDate          *string `json:"end_date"`
	Origin           *string `json:"origin"`
	Destination      *string `json:"destination"`
	Amount           *string `json:"amount"`
	RefundAmount     *string `json:"refund_amount"`
	RefundBy         *string `json:"refund_by"`
	RefundWithinDays *int    `json:"refund_within_days"`
	Terms            *string `json:"cancellation_terms"`
	Confidence       float64 `json:"confidence"`
}

// ExtractBooking implements LLM.
func (l *RouterLLM) ExtractBooking(ctx context.Context, hh, rawEventID int64, sender, text string) (*Extracted, error) {
	input := text
	if sender != "" {
		input = "From: " + sender + "\n" + text
	}
	res, err := l.R.Run(ctx, router.Call{HouseholdID: hh, Task: "email_extract", Subject: fmt.Sprintf("email:%d", rawEventID),
		System: extractSystem, Input: input, Schema: extractSchema})
	if err != nil {
		return nil, err
	}
	var o Output
	if err := json.Unmarshal(res.Output, &o); err != nil {
		return nil, fmt.Errorf("email_extract output: %w", err)
	}
	return FromOutput(o, sender, input)
}

// FromOutput turns a validated model answer into a reading. text is what the model saw: every
// amount must be written in it (the router checks this too; the ledger never takes a model's number
// on trust). A reading without a reference, or a confirmation without a kind, is no booking.
func FromOutput(o Output, sender, text string) (*Extracted, error) {
	if !o.IsBooking && !o.IsCancellation {
		return nil, nil
	}
	s := func(p *string) string {
		if p == nil {
			return ""
		}
		return strings.TrimSpace(*p)
	}
	x := &Extracted{Cancellation: o.IsCancellation, Kind: s(o.Kind), PNR: strings.ToUpper(s(o.Reference)),
		Origin: cleanPlace(s(o.Origin)), Destination: cleanPlace(s(o.Destination)), Terms: clip(s(o.Terms), 300)}
	if x.PNR == "" || (!x.Cancellation && x.Kind == "") {
		return nil, nil
	}
	x.Provider = SenderName(sender)
	if x.Provider == "" {
		x.Provider = s(o.Provider)
	}
	amt := func(p *string) (*int64, error) {
		v := s(p)
		if v == "" {
			return nil, nil
		}
		paise, err := money.ParsePaise(v)
		if err != nil {
			return nil, fmt.Errorf("email_extract amount: %w", err)
		}
		if paise < 0 {
			paise = -paise
		}
		if paise == 0 || !amountWritten(text, paise) {
			return nil, fmt.Errorf("email_extract: amount %s is not written in the email", v)
		}
		return &paise, nil
	}
	var err error
	if x.AmountPaise, err = amt(o.Amount); err != nil {
		return nil, err
	}
	if x.RefundPaise, err = amt(o.RefundAmount); err != nil {
		return nil, err
	}
	x.StartsOn, x.EndsOn, x.RefundBy = FindDate(s(o.StartDate)), FindDate(s(o.EndDate)), FindDate(s(o.RefundBy))
	if x.StartsOn != nil && x.EndsOn != nil && x.EndsOn.Before(*x.StartsOn) {
		x.EndsOn = nil
	}
	if o.RefundWithinDays != nil {
		x.RefundWithinDays = *o.RefundWithinDays
	}
	if x.Cancellation {
		x.Terms = ""
	}
	return x, nil
}

// amountWritten: some number written in text is exactly paise.
func amountWritten(text string, paise int64) bool {
	for _, m := range bareNum.FindAllString(text, -1) {
		if p, err := money.ParsePaise(m); err == nil && p == paise {
			return true
		}
	}
	return false
}
