package staff

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Confirm: a member says a person found from payments works for the household (and as what).
func Confirm(ctx context.Context, q db.Q, hh, by, id int64, role string, now time.Time) (Staff, error) {
	if role == "" {
		role = "help"
	}
	if !validRole(role) {
		return Staff{}, fmt.Errorf("%w: role is one of %s", ErrInvalid, strings.Join(Roles, ", "))
	}
	active := "active"
	s, err := Update(ctx, q, hh, id, Input{Role: &role, Status: &active}, now)
	if err != nil {
		return s, err
	}
	if s.EmployerMemberID == nil {
		if _, err := q.Exec(ctx, `UPDATE staff SET employer_member_id = $2 WHERE id = $1`, id, by); err != nil {
			return s, err
		}
	}
	if err := closeCards(ctx, q, hh, id, fmt.Sprintf("staff_found:%d", id)); err != nil {
		return s, err
	}
	// Their past payments become their pay history.
	if _, _, err := linkPayments(ctx, q, hh, now); err != nil {
		return s, err
	}
	return Get(ctx, q, hh, id, now)
}

// Dismiss: not staff. The payee is never asked about again.
func Dismiss(ctx context.Context, q db.Q, hh, id int64, now time.Time) (Staff, error) {
	d := "dismissed"
	return Update(ctx, q, hh, id, Input{Status: &d}, now)
}

// Answer is what a reply did.
type Answer struct {
	Done     string  `json:"done,omitempty"`
	Question string  `json:"question,omitempty"`
	Filed    bool    `json:"filed"`
	Events   []Event `json:"events,omitempty"`
	Staff    *Staff  `json:"staff,omitempty"`
}

var (
	replyAmount = regexp.MustCompile(`(?:₹|rs\.?\s*|inr\s*)?(\d[\d,]*(?:\.\d+)?)\s*(k|thousand|hazaa?r)?`)
	replyDays   = regexp.MustCompile(`(\d+(?:\.5)?)\s*(?:days?|din)`)
)

// ParseReply reads a reply on a staff card: what kind of event, how much, how paid, days of leave.
// kind "" means it wasn't understood; "role" carries a role for a person found from payments; "no"
// means not staff; "left" means they no longer work for the household.
func ParseReply(text string) (kind string, amount int64, days float64, how string, role string) {
	t := strings.ToLower(strings.TrimSpace(text))
	has := func(ws ...string) bool {
		for _, w := range ws {
			if strings.Contains(" "+t+" ", " "+w+" ") || (strings.Contains(w, " ") && strings.Contains(t, w)) {
				return true
			}
		}
		return false
	}
	for _, ix := range replyAmount.FindAllStringSubmatchIndex(t, -1) {
		if strings.HasPrefix(strings.TrimSpace(t[ix[1]:]), "day") || strings.HasPrefix(strings.TrimSpace(t[ix[1]:]), "din") {
			continue // "2 days"
		}
		v, err := strconv.ParseFloat(strings.ReplaceAll(t[ix[2]:ix[3]], ",", ""), 64)
		if err != nil {
			continue
		}
		if ix[4] >= 0 {
			v *= 1000
		}
		if v >= 10 && amount == 0 {
			amount = int64(v*100 + 0.5)
		}
	}
	if m := replyDays.FindStringSubmatch(t); m != nil {
		days, _ = strconv.ParseFloat(m[1], 64)
	}
	switch {
	case has("upi", "gpay", "phonepe", "paytm", "online", "transfer", "transferred", "bank"):
		how = "upi"
	case has("cash", "naqad", "nakad"):
		how = "cash"
	}
	role = RoleOf(t)
	if has("left", "quit", "stopped working", "no longer", "chhod diya", "chod diya") {
		return "left", 0, 0, "", ""
	}
	if has("not staff", "doesn't work", "does not work", "no", "nope", "not ours", "landlord", "rent", "family", "friend") &&
		role == "" && !has("leave", "chutti", "chhutti") {
		return "no", 0, 0, "", ""
	}
	switch {
	case has("leave", "chutti", "chhutti", "absent", "didn't come", "did not come", "nahi aayi", "nahi aaya", "off"):
		if days == 0 {
			days = 1
		}
		return "leave", 0, days, "", role
	case has("advance", "udhaar", "udhar", "loan"):
		return "advance", amount, 0, how, role
	case has("bonus", "diwali", "festival", "inaam"):
		if has("next salary", "with salary", "add to salary", "next pay", "later") {
			how = "later"
		}
		return "bonus", amount, 0, how, role
	case has("salary", "paid", "pay", "pagar", "tankha", "tankhwah", "diye", "gave", "done", "yes"):
		return "salary", amount, 0, how, role
	case has("other"):
		return "other", amount, 0, how, role
	case role != "":
		return "role", 0, 0, "", role
	}
	return "", amount, days, how, role
}

// Reply answers a staff card in words: "paid 7,500", "paid by UPI", "advance 2000", "2 days
// leave", "bonus 5000 with the salary", "she's our cook", "not staff", "she left".
func Reply(ctx context.Context, q db.Q, hh, by, id int64, text string, now time.Time) (Answer, error) {
	s, err := Get(ctx, q, hh, id, now)
	if err != nil {
		return Answer{}, err
	}
	kind, amount, days, how, role := ParseReply(text)
	switch kind {
	case "":
		return Answer{Question: "Say \"paid 8000\", \"advance 2000\", \"2 days leave\" or \"bonus 5000\"."}, nil
	case "no":
		if s.Status == "suggested" {
			_, err := Dismiss(ctx, q, hh, id, now)
			return Answer{Done: "Got it: I won't ask about " + s.Name + " again", Filed: true}, err
		}
		return Answer{Question: "Has " + s.Name + " left? Say \"left\" to stop tracking their pay."}, nil
	case "left":
		l := "left"
		st, err := Update(ctx, q, hh, id, Input{Status: &l}, now)
		return Answer{Done: s.Name + " marked as left", Filed: true, Staff: &st}, err
	case "role":
		st, err := Confirm(ctx, q, hh, by, id, role, now)
		return Answer{Done: fmt.Sprintf("Added %s as your %s", s.Name, role), Filed: true, Staff: &st}, err
	}
	if s.Status == "suggested" && (kind == "salary" && amount == 0 || kind == "leave") {
		st, err := Confirm(ctx, q, hh, by, id, orHelp(role), now)
		return Answer{Done: fmt.Sprintf("Added %s as your %s", s.Name, orHelp(role)), Filed: true, Staff: &st}, err
	}
	if s.Status == "suggested" {
		if _, err := Confirm(ctx, q, hh, by, id, orHelp(role), now); err != nil {
			return Answer{}, err
		}
	}
	if how == "" && kind != "leave" {
		how = "cash"
		if s.PayMode != "cash" && kind == "salary" {
			how = s.PayMode
		}
	}
	evs, err := Add(ctx, q, Record{HouseholdID: hh, StaffID: id, By: by, Kind: kind, AmountPaise: amount, Days: days, How: how,
		Source: "card", Note: text, On: now})
	if err != nil {
		return Answer{}, err
	}
	return Answer{Done: describe(s, evs[0], how), Filed: true, Events: evs}, nil
}

func orHelp(r string) string {
	if r == "" {
		return "help"
	}
	return r
}

func describe(s Staff, e Event, how string) string {
	if e.Kind == "leave" && e.Days != nil {
		return fmt.Sprintf("%s: %g day(s) of leave noted", s.Name, *e.Days)
	}
	amt := ""
	if e.AmountPaise != nil {
		amt = rupees(*e.AmountPaise)
	}
	switch {
	case e.Status == "owed":
		return fmt.Sprintf("%s bonus for %s added to the next salary", amt, s.Name)
	case e.Status == "awaiting":
		return fmt.Sprintf("%s %s to %s: I'll match it when the payment shows up", amt, e.Kind, s.Name)
	}
	return fmt.Sprintf("%s %s to %s in %s recorded", amt, e.Kind, s.Name, how)
}
