// Package capture takes the redacted SMS and notification events phones send (POST /events), turns
// parsed ones into proposals with a nudge for the member, and posts them when the member answers
// (POST /answers).
//
// One bank transaction is posted once. A capture that matches an entry a statement already posted
// attaches to it, and answering it reclassifies that entry; a statement line that matches a posted
// capture is linked rather than posted again (see MatchStatementLine).
//
// It runs on the system pool for a caller the API has authenticated: proposals from every phone of
// the household are needed to drop the same payment seen on two phones.
package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/attrib"
	"github.com/kairavsheth/money-agent/backend/classify"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/debitcard"
	"github.com/kairavsheth/money-agent/backend/gate"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/places"
)

var IST = time.FixedZone("IST", 5*3600+1800)

// Parsed is what the phone's sender template read from the unredacted text.
type Parsed struct {
	AmountPaise  int64      `json:"amount_paise"`
	Direction    string     `json:"direction"` // debit | credit
	AccountLast4 string     `json:"account_last4,omitempty"`
	AccountKind  string     `json:"account_kind,omitempty"` // bank | card | upi | wallet
	Reference    string     `json:"reference,omitempty"`    // UTR, RRN or approval code
	Counterparty string     `json:"counterparty,omitempty"`
	VPA          string     `json:"vpa,omitempty"`
	OccurredAt   *time.Time `json:"occurred_at,omitempty"`
	// PrintedDate is the transaction date written in the text (a model's reading, no time of day),
	// used when OccurredAt isn't given: an alert can arrive a day after the payment, and an old
	// mail read in a backfill must not land on the day it was read.
	PrintedDate *time.Time `json:"-"`
	Template    string     `json:"template,omitempty"` // the device template that matched
}

type Event struct {
	ClientID     string    `json:"client_id"`
	Source       string    `json:"source"` // sms | notification
	Sender       string    `json:"sender"`
	TextRedacted string    `json:"text_redacted"`
	Parsed       *Parsed   `json:"parsed"`
	ReceivedAt   time.Time `json:"received_at"`
	PlaceID      *int64    `json:"place_id,omitempty"`
	// Location is the phone's coarse fix when the alert arrived (with the member's permission); the
	// server clusters it into a place and keeps the raw fix only places.KeepDays.
	Location *places.Fix `json:"location,omitempty"`
	// ContextID is the active context (trip) the phone had on; ignored unless it is an active
	// context of the member's household.
	ContextID *int64 `json:"context_id,omitempty"`
}

type Result struct {
	ClientID   string `json:"client_id"`
	Status     string `json:"status"` // new | duplicate | unparsed | rejected | ignored
	ProposalID *int64 `json:"proposal_id,omitempty"`
	NudgeID    *int64 `json:"nudge_id,omitempty"`
	// Suggested is the category the phone can offer on its nudge ("Confirm guess").
	Suggested string `json:"suggested,omitempty"`
	// AutoPosted: the gate posted it to Suggested; the phone shows a silent notification with Change.
	AutoPosted bool `json:"auto_posted,omitempty"`
	// NudgeKind: details | auto_posted | who_made (this phone's member is asked who paid).
	NudgeKind string `json:"nudge_kind,omitempty"`
	Message   string `json:"message,omitempty"`
}

// Caller is the authenticated phone.
type Caller struct {
	HouseholdID, MemberID, DeviceID int64
}

const maxBatch = 200

// dupWindow: the same payment reported by SMS and by the bank's or UPI app's notification, or on two
// phones, lands within minutes.
const dupWindow = 10 * time.Minute

// Ingest stores each event once and proposes each parsed transaction once. q must be the owner role.
func Ingest(ctx context.Context, q db.Q, c Caller, evs []Event) ([]Result, error) {
	if len(evs) > maxBatch {
		return nil, fmt.Errorf("at most %d events per batch", maxBatch)
	}
	out := make([]Result, 0, len(evs))
	for _, ev := range evs {
		r, err := ingestOne(ctx, q, c, ev)
		if err != nil {
			return nil, fmt.Errorf("event %q: %w", ev.ClientID, err)
		}
		out = append(out, r)
	}
	return out, nil
}

func ingestOne(ctx context.Context, q db.Q, c Caller, ev Event) (Result, error) {
	res := Result{ClientID: ev.ClientID}
	reject := func(msg string) (Result, error) {
		res.Status, res.Message = "rejected", msg
		return res, nil
	}
	if ev.ClientID == "" || len(ev.ClientID) > 100 {
		return reject("client_id is required (at most 100 characters)")
	}
	if ev.Source != "sms" && ev.Source != "notification" {
		return reject("source must be sms or notification")
	}
	if strings.TrimSpace(ev.TextRedacted) == "" {
		return reject("text_redacted is empty")
	}
	if ev.ReceivedAt.IsZero() {
		return reject("received_at is required")
	}
	// Defence in depth: the phone redacts, the server redacts again.
	text := ingest.Redact(ev.TextRedacted)
	sum := sha256.Sum256([]byte(text))
	sourceRef := fmt.Sprintf("dev:%d:%s", c.DeviceID, ev.ClientID)

	var evID int64
	err := q.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING RETURNING id`,
		c.HouseholdID, c.MemberID, ev.Source, sourceRef, ev.ReceivedAt, ev.Sender, text, hex.EncodeToString(sum[:])).Scan(&evID)
	if errors.Is(err, pgx.ErrNoRows) {
		if ev.Parsed != nil {
			// The phone read again a message it sent unparsed (its rule engine knows it now): propose
			// it from the event already here, unless the server read it meanwhile.
			var prev int64
			err := q.QueryRow(ctx, `SELECT e.id FROM raw_event e JOIN parse_attempt pa ON pa.raw_event_id = e.id
				WHERE e.household_id = $1 AND e.source = $2 AND e.source_ref = $3 AND pa.state <> 'parsed'
				FOR UPDATE OF pa`, c.HouseholdID, ev.Source, sourceRef).Scan(&prev)
			if err == nil {
				r, err := proposeParsed(ctx, q, c, ev, prev)
				if err != nil {
					return r, err
				}
				if _, err := q.Exec(ctx, `UPDATE parse_attempt SET state = 'parsed', last_error = NULL, updated_at = now()
					WHERE raw_event_id = $1`, prev); err != nil {
					return r, err
				}
				_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
					WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`,
					c.HouseholdID, fmt.Sprintf("model_ask:sms_parse:raw_event:%d", prev))
				return r, err
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return res, err
			}
		}
		// The phone resent a batch: answer as before.
		res.Status = "duplicate"
		var pid *int64
		q.QueryRow(ctx, `SELECT p.id FROM txn_proposal p JOIN raw_event e ON e.id = p.raw_event_id
			WHERE e.household_id = $1 AND e.source = $2 AND e.source_ref = $3`, c.HouseholdID, ev.Source, sourceRef).Scan(&pid)
		res.ProposalID = pid
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if ev.Location != nil && ev.PlaceID == nil {
		if err := ev.Location.Validate(); err == nil {
			if _, err := places.Record(ctx, q, c.HouseholdID, c.MemberID, c.DeviceID, []places.Fix{*ev.Location}); err != nil {
				return res, fmt.Errorf("location: %w", err)
			}
			pid, err := places.Resolve(ctx, q, c.HouseholdID, *ev.Location)
			if err != nil {
				return res, fmt.Errorf("location: %w", err)
			}
			if pid != 0 {
				ev.PlaceID = &pid
			}
		}
	} else if ev.PlaceID != nil {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM place WHERE id = $1 AND household_id = $2)`, *ev.PlaceID, c.HouseholdID).Scan(&ok); err != nil {
			return res, err
		}
		if !ok {
			ev.PlaceID = nil
		}
	}
	// A failed payment, an initiated refund or a mandate opens an obligation (parsed or not).
	msg := oblig.Message{HouseholdID: c.HouseholdID, MemberID: c.MemberID, RawEventID: evID, Text: text, ReceivedAt: ev.ReceivedAt}
	if p := ev.Parsed; p != nil {
		msg.AmountPaise, msg.Counterparty, msg.VPA, msg.Reference = p.AmountPaise, p.Counterparty, p.VPA, p.Reference
		if msg.RegistryID, _, err = findRegistry(ctx, q, c.HouseholdID, ev.Sender, *p); err != nil {
			return res, err
		}
	}
	if _, _, err := oblig.FromMessage(ctx, q, msg); err != nil {
		return res, fmt.Errorf("obligation: %w", err)
	}
	if ev.Parsed == nil && classify.Classify(classify.Event{Source: "sms", Sender: ev.Sender, From: ev.Sender, Text: text,
		Received: ev.ReceivedAt, Sent: ev.ReceivedAt}).NotPayment() {
		// A card statement, payment due, reward points, bill or deadline notice: not a payment. Kept as a
		// source; the classifier pass (package classify) reads it from raw_event.
		res.Status = "ignored"
		return res, nil
	}
	if ev.Parsed == nil {
		// Kept for the server's templates and then the LLM fallback (parsers.Fallback).
		if _, err := q.Exec(ctx, `INSERT INTO parse_attempt (raw_event_id, household_id, member_id, device_id)
			VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, evID, c.HouseholdID, c.MemberID, c.DeviceID); err != nil {
			return res, err
		}
		res.Status = "unparsed"
		return res, nil
	}
	return proposeParsed(ctx, q, c, ev, evID)
}

// proposeParsed proposes the phone's parse of an event stored as evID.
func proposeParsed(ctx context.Context, q db.Q, c Caller, ev Event, evID int64) (Result, error) {
	src := Source{RawEventID: evID, Sender: ev.Sender, ReceivedAt: ev.ReceivedAt, PlaceID: ev.PlaceID,
		DeviceID: &c.DeviceID, DocKind: docKind(*ev.Parsed), Channel: ev.Source}
	if ev.ContextID != nil {
		ok, err := contexts.ActiveForCapture(ctx, q, c.HouseholdID, *ev.ContextID)
		if err != nil {
			return Result{ClientID: ev.ClientID}, err
		}
		if ok {
			src.ContextID = ev.ContextID
		}
	}
	if id, err := strconv.ParseInt(ev.Parsed.Template, 10, 64); err == nil {
		var active bool
		if err := q.QueryRow(ctx, `SELECT status = 'active' FROM parser_template WHERE id = $1`, id).Scan(&active); err == nil && active {
			src.ParserID = &id
		}
	}
	r, err := Propose(ctx, q, c, src, *ev.Parsed, 1, time.Now())
	r.ClientID = ev.ClientID
	if err == nil && ev.PlaceID != nil && r.ProposalID != nil {
		// Where the phone was when the alert arrived beats a fix found near the payment time later.
		_, err = q.Exec(ctx, `UPDATE txn_proposal SET place_id = $2, place_from = 'capture'
			WHERE id = $1 AND place_from IS DISTINCT FROM 'capture'`, *r.ProposalID, *ev.PlaceID)
	}
	return r, err
}

// noteSource keeps a further report of a proposal's payment (the SMS after the app's notification,
// the same alert on another phone, the emailed alert) so the transaction can show every source.
func noteSource(ctx context.Context, q db.Q, hh, rawEvent, proposal int64) error {
	if rawEvent == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO proposal_evidence (proposal_id, raw_event_id, household_id, kind)
		SELECT $2, $1, $3, 'repeat' WHERE NOT EXISTS (SELECT 1 FROM txn_proposal WHERE id = $2 AND raw_event_id = $1)
		ON CONFLICT DO NOTHING`, rawEvent, proposal, hh)
	return err
}

// Source is where a parsed transaction came from.
type Source struct {
	RawEventID int64
	Sender     string
	ReceivedAt time.Time
	PlaceID    *int64
	ContextID  *int64 // an active context the phone named (tagged when the entry is posted)
	DeviceID   *int64
	DocKind    string // bank_txn | card_txn | upi: the gate may hold a kind to stricter terms
	// ParserID is the active template that read the text; DraftedTemplateID the candidate an LLM
	// parse drafted. The member's answer counts for or against that template.
	ParserID, DraftedTemplateID *int64
	// Channel is how it arrived (sms | notification | email | dictation): a payment app's
	// notification names the phone, so the member, that paid; so does the member's own dictation.
	Channel string
	// RegistryID names the paying account when the source already knows it (a dictated cash spend
	// from a float or wallet); otherwise the account is found from the parsed last 4 digits or VPA.
	RegistryID *int64
	// SpentFor is what the member said the money was for (member | family | shared), taken as an
	// answer when the spender is the member who said it.
	SpentFor string
}

// printedDateWindow is how far before the message a printed transaction date is believed: older
// dates are more likely a due date or a statement period than the payment's.
const printedDateWindow = 45 * 24 * time.Hour

// OccurredAt is when a parsed transaction happened: the time the text gives, else the date printed
// in it (at the message's own time of day when it is the same day, else noon IST), else when the
// message arrived. A printed date after the message, or long before it, is not believed.
func OccurredAt(received time.Time, p Parsed) time.Time {
	if p.OccurredAt != nil && !p.OccurredAt.IsZero() {
		return *p.OccurredAt
	}
	if p.PrintedDate == nil || p.PrintedDate.IsZero() || received.IsZero() {
		return received
	}
	y, m, d := p.PrintedDate.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, IST)
	r := received.In(IST)
	ry, rm, rd := r.Date()
	recvDay := time.Date(ry, rm, rd, 0, 0, 0, 0, IST)
	if !day.Before(recvDay) || recvDay.Sub(day) > printedDateWindow {
		return received
	}
	return day.Add(12 * time.Hour)
}

// DayOnly: a time that is only a stated day (its start, or noon from OccurredAt), not when it happened.
func DayOnly(t time.Time) bool {
	l := t.In(IST)
	return l.Nanosecond() == 0 && l.Second() == 0 && l.Minute() == 0 && (l.Hour() == 0 || l.Hour() == 12)
}

// DocKind is the parser_template kind of a parsed transaction.
func DocKind(p Parsed) string { return docKind(p) }

func docKind(p Parsed) string {
	switch p.AccountKind {
	case "card", "debit_card":
		return "card_txn"
	case "upi":
		return "upi"
	}
	if p.VPA != "" {
		return "upi"
	}
	return "bank_txn"
}

// Propose turns one parsed transaction into a proposal (unless the household already has it), then
// lets the gate auto-post it or nudges the member. confidence is the parser's: 1 for a device
// template, the model's validated score for the LLM fallback.
func Propose(ctx context.Context, q db.Q, c Caller, src Source, p Parsed, confidence float64, now time.Time) (Result, error) {
	var res Result
	evID := src.RawEventID
	if p.AmountPaise <= 0 || (p.Direction != "debit" && p.Direction != "credit") {
		res.Status, res.Message = "unparsed", "parsed amount or direction invalid; kept for review"
		return res, nil
	}
	occurred := OccurredAt(src.ReceivedAt, p)

	var regID, accID *int64
	var err error
	var text string
	if evID != 0 {
		if err := q.QueryRow(ctx, `SELECT body_redacted FROM raw_event WHERE id = $1`, evID).Scan(&text); err != nil {
			return res, err
		}
	}
	// What the message itself calls the digits wins over the parser's guess ("Account Number XX9260"
	// is a bank account, "RuPay Credit Card XX4250" a card), and a card the message calls a debit
	// card ("Debit Card ending 0162", "BLOCK DC 0162") is one.
	parserKind := p.AccountKind
	p.AccountKind = namedKind(text, p)
	var cardReg *int64
	if src.RegistryID != nil {
		regID = src.RegistryID
		if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1 AND household_id = $2`,
			*regID, c.HouseholdID).Scan(&accID); err != nil {
			return res, fmt.Errorf("registry account %d: %w", *regID, err)
		}
	} else if p.AccountKind == "debit_card" && keptLast4(p.AccountLast4) != "" {
		// A debit card holds no money: book it to the account it drew on (see debitcard).
		var card int64
		if card, err = ensureDebitCard(ctx, q, autoAccount{HouseholdID: c.HouseholdID, MemberID: c.MemberID,
			Sender: src.Sender, Last4: p.AccountLast4, Kind: "debit_card"}); err != nil {
			return res, fmt.Errorf("register debit card: %w", err)
		}
		cardReg = &card
		var named *int64
		if l := debitcard.BankNamed(text, p.AccountLast4); l != "" {
			r, _, err := ensureRegistry(ctx, q, autoAccount{HouseholdID: c.HouseholdID, MemberID: c.MemberID,
				Sender: src.Sender, Last4: l, Kind: "bank"})
			if err != nil {
				return res, err
			}
			named = &r
		}
		reg, err := debitcard.PaidFrom(ctx, q, c.HouseholdID, card, named, now)
		if err != nil {
			return res, err
		}
		regID = &reg
		if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg).Scan(&accID); err != nil {
			return res, err
		}
	} else if regID, accID, err = findRegistry(ctx, q, c.HouseholdID, src.Sender, p); err != nil {
		return res, err
	} else if regID == nil && parserKind != p.AccountKind {
		// The household may have set the account's kind themselves: what they said stands.
		alt := p
		alt.AccountKind = parserKind
		if regID, accID, err = findRegistry(ctx, q, c.HouseholdID, src.Sender, alt); err != nil {
			return res, err
		}
	}
	if last4 := keptLast4(p.AccountLast4); regID == nil && last4 != "" {
		// An account the registry doesn't have yet is registered from the message (with a prompt to
		// check it), so the member's answer can be posted (see ensureRegistry).
		r, a, err := ensureRegistry(ctx, q, autoAccount{HouseholdID: c.HouseholdID, MemberID: c.MemberID,
			Sender: src.Sender, Last4: last4, Kind: p.AccountKind})
		if err != nil {
			return res, fmt.Errorf("register account: %w", err)
		}
		regID, accID = &r, &a
	}
	if regID != nil {
		// An account the household said isn't theirs: its payments are ignored.
		var archived bool
		if err := q.QueryRow(ctx, `SELECT archived_at IS NOT NULL FROM account_registry WHERE id = $1`, *regID).Scan(&archived); err != nil {
			return res, err
		}
		if archived {
			res.Status, res.Message = "ignored", "the account it names was marked as not the household's"
			return res, nil
		}
	}

	// The same payment seen before (SMS and notification, or another phone)?
	ref := usableRef(p.Reference)
	// A joint account's alert reaches every holder's phone at once, and phones sync in parallel:
	// one report at a time per amount, so the second finds the first instead of racing past it.
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("capture:%d:%d:%s", c.HouseholdID, p.AmountPaise, p.Direction)); err != nil {
		return res, err
	}
	// A debit card payment still held on the card and the bank's own alert for it are one payment.
	var same []int64
	if regID != nil {
		if same, err = debitcard.Siblings(ctx, q, *regID); err != nil {
			return res, err
		}
	}
	var dup *int64
	// Without a reference on both sides, a near match is the same payment only when it was seen
	// another way (SMS against notification, or another phone): two ₹150 coffees on one card within
	// minutes, both by SMS on the same phone, are two payments. A side that knows only the day (a
	// late SMS that states the date, kept as the day's start or noon) matches any time that day:
	// HDFC's SMS for a ₹5,539 Swiggy spend came the next morning and its e-mail alert at 23:48 became
	// a second payment (2026-12-17).
	err = q.QueryRow(ctx, `SELECT p.id FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.amount_paise = $2 AND p.direction = $3
		  AND ((p.reference IS NOT NULL AND p.reference = $4)
		       OR ((p.registry_id IS NOT DISTINCT FROM $5 OR p.registry_id = ANY($10::bigint[]))
		           AND (p.occurred_at BETWEEN $6 AND $7
		                OR (p.occurred_on = $12::date AND ($11 OR p.occurred_at IN (
		                    p.occurred_on::timestamp AT TIME ZONE 'Asia/Kolkata',
		                    (p.occurred_on::timestamp + interval '12 hours') AT TIME ZONE 'Asia/Kolkata'))))
		           AND (p.reference IS NULL OR $4 = '')
		           AND (r.source <> $8 OR p.device_id IS DISTINCT FROM $9 OR p.registry_id IS DISTINCT FROM $5)))
		ORDER BY p.id LIMIT 1`,
		c.HouseholdID, p.AmountPaise, p.Direction, ref, regID, occurred.Add(-dupWindow), occurred.Add(dupWindow),
		src.Channel, src.DeviceID, same, DayOnly(occurred), occurred.In(IST).Format("2006-01-02")).Scan(&dup)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return res, err
	}
	if dup != nil {
		res.Status, res.ProposalID = "duplicate", dup
		if err := noteSource(ctx, q, c.HouseholdID, evID, *dup); err != nil {
			return res, err
		}
		if !DayOnly(occurred) {
			// The first report knew only the day; this one says when.
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET occurred_at = $2 WHERE id = $1
				AND occurred_on = ($2 AT TIME ZONE 'Asia/Kolkata')::date AND occurred_at IN (
				    occurred_on::timestamp AT TIME ZONE 'Asia/Kolkata',
				    (occurred_on::timestamp + interval '12 hours') AT TIME ZONE 'Asia/Kolkata')`, *dup, occurred); err != nil {
				return res, err
			}
		}
		if regID != nil {
			// The bank's alert names the account a payment held on its debit card came from.
			if _, err := debitcard.Settle(ctx, q, c.HouseholdID, *dup, *regID, "debit_card", now); err != nil {
				return res, err
			}
		}
		if cardReg != nil {
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET card_registry_id = COALESCE(card_registry_id, $2) WHERE id = $1`,
				*dup, *cardReg); err != nil {
				return res, err
			}
		}
		return res, suggestJoint(ctx, q, c.HouseholdID, regID, c.MemberID)
	}

	// A payment into a credit card is money moved from a household account, never income; the bank
	// tells it twice (when made, and a day later when processed), so a second message is the same one.
	cardPay, err := IsCardPayment(ctx, q, regID, p.Direction, counterparty(p), text)
	if err != nil {
		return res, err
	}
	if cardPay {
		first, err := sameCardPayment(ctx, q, c.HouseholdID, *regID, p.AmountPaise, occurred.In(IST), 0)
		if err != nil {
			return res, err
		}
		if first != nil {
			res.Status, res.ProposalID = "duplicate", first
			return res, noteSource(ctx, q, c.HouseholdID, evID, *first)
		}
	}

	key := dedupeKey(ref, regID, p, occurred)
	merchant := MerchantKey(p.Counterparty, p.VPA)
	var suggested *int64
	var suggestedName string
	if merchant != "" {
		err := q.QueryRow(ctx, `SELECT m.account_id, a.name FROM merchant_memory m JOIN account a ON a.id = m.account_id
			WHERE m.household_id = $1 AND m.merchant_key = $2`, c.HouseholdID, merchant).Scan(&suggested, &suggestedName)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return res, err
		}
	}
	if suggested == nil && p.Direction == "debit" {
		// A first payment to a well-known merchant (Swiggy, a petrol pump, an ice-cream parlour) comes
		// with its category guessed; the member confirms it and is asked only for context.
		if suggested, suggestedName, err = guessAccount(ctx, q, c.HouseholdID, p.Counterparty, p.VPA); err != nil {
			return res, err
		}
	}
	var refArg, cpArg, mkArg *string
	if ref != "" {
		refArg = &ref
	}
	if cp := counterparty(p); cp != "" {
		cpArg = &cp
	}
	if merchant != "" {
		mkArg = &merchant
	}
	var pid int64
	err = q.QueryRow(ctx, `INSERT INTO txn_proposal (household_id, member_id, raw_event_id, dedupe_key, occurred_on, occurred_at,
		amount_paise, direction, counterparty, merchant_key, suggested_account_id, confidence, registry_id, reference, device_id, place_id,
		parser_id, drafted_template_id, context_id, account_last4, account_kind, card_registry_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$16,$12,$13,$14,$15,$17,$18,$19,NULLIF($20, ''),NULLIF($21, ''),$22)
		ON CONFLICT (household_id, dedupe_key) DO NOTHING RETURNING id`,
		c.HouseholdID, c.MemberID, evID, key, occurred.In(IST).Format("2006-01-02"), occurred, p.AmountPaise, p.Direction,
		cpArg, mkArg, suggested, regID, refArg, src.DeviceID, src.PlaceID, confidence,
		src.ParserID, src.DraftedTemplateID, src.ContextID, keptLast4(p.AccountLast4), keptKind(p.AccountKind), cardReg).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		res.Status = "duplicate"
		q.QueryRow(ctx, `SELECT id FROM txn_proposal WHERE household_id = $1 AND dedupe_key = $2`, c.HouseholdID, key).Scan(&res.ProposalID)
		if res.ProposalID != nil {
			if err := noteSource(ctx, q, c.HouseholdID, evID, *res.ProposalID); err != nil {
				return res, err
			}
		}
		return res, suggestJoint(ctx, q, c.HouseholdID, regID, c.MemberID)
	}
	if err != nil {
		return res, err
	}
	res.Status, res.ProposalID, res.Suggested = "new", &pid, suggestedName
	if err := suggestJoint(ctx, q, c.HouseholdID, regID, c.MemberID); err != nil {
		return res, err
	}

	// A statement may already have posted it (to Uncategorized): attach, so the answer reclassifies.
	if accID != nil {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = (
			SELECT e.id FROM journal_entry e JOIN posting po ON po.entry_id = e.id
			JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv' AND r.source_ref LIKE 'stmt:%'
			WHERE e.household_id = $2 AND po.account_id = $3 AND po.amount_paise = $4
			  AND e.entry_date BETWEEN $5::date - 3 AND $5::date + 3 AND e.reverses_id IS NULL
			  AND NOT EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = e.id)
			  AND NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
			ORDER BY abs(e.entry_date - $5::date), e.id LIMIT 1)
			WHERE id = $1`, pid, c.HouseholdID, *accID, signed(p), occurred.In(IST).Format("2006-01-02")); err != nil {
			return res, err
		}
	}

	if regID != nil && cardReg != nil && *regID == *cardReg {
		// Held on the debit card: its bank statement may already show which account paid it.
		if _, err := debitcard.SettleFromStatement(ctx, q, c.HouseholdID, pid, now); err != nil {
			return res, err
		}
		if err := q.QueryRow(ctx, `SELECT registry_id FROM txn_proposal WHERE id = $1`, pid).Scan(&regID); err != nil {
			return res, err
		}
	}

	if cardPay {
		// Filed as a transfer into the card, waiting for the bank's debit: nothing to ask.
		if _, err := FileCardPayment(ctx, q, c.HouseholdID, pid, now); err != nil {
			return res, err
		}
		res.Message = "card bill payment: filed as a transfer from a household account"
		return res, nil
	}

	// The three facts: who paid is the account; who spent and for whom are inferred where a signal
	// is decisive (attrib), else the account's manager is asked.
	var facts *attrib.Facts
	if regID != nil && p.Direction == "debit" {
		acct, err := attrib.LoadAccount(ctx, q, *regID)
		if err != nil {
			return res, err
		}
		f, err := attrib.Infer(ctx, q, c.HouseholdID, acct, attrib.Signals{PhoneMember: c.MemberID, Channel: src.Channel, MerchantKey: merchant})
		if err != nil {
			return res, err
		}
		if src.SpentFor != "" && f.SpentBy != nil && *f.SpentBy == c.MemberID {
			f.SpentFor, f.SpentForMember = src.SpentFor, nil
			if src.SpentFor == "member" {
				m := c.MemberID
				f.SpentForMember = &m
			}
			f.Inferred["spent_for"] = attrib.Asked
		}
		if err := saveFacts(ctx, q, pid, f); err != nil {
			return res, err
		}
		facts = &f
	}

	// The gate: post without asking when the merchant is known and trusted, else nudge.
	kind := "details"
	if regID != nil {
		auto, reason, cat, err := gate.Evaluate(ctx, q, c.HouseholdID, merchant, src.DocKind, p.AmountPaise, confidence)
		if err != nil {
			return res, err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET gate_reason = $2 WHERE id = $1`, pid, reason); err != nil {
			return res, err
		}
		if auto {
			pr := proposalRow{id: pid, hh: c.HouseholdID, amount: p.AmountPaise, rawEvent: evID, direction: p.Direction,
				occurredOn: occurred.In(IST), regID: regID, counterparty: cpArg, merchant: mkArg}
			if err := q.QueryRow(ctx, `SELECT entry_id FROM txn_proposal WHERE id = $1`, pid).Scan(&pr.entryID); err != nil {
				return res, err
			}
			if _, err := Place(ctx, q, pr, *cat, "system", ""); err != nil {
				return res, err
			}
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'auto_posted', auto_posted_at = $2, decided_by = 'gate', decided_at = $2
				WHERE id = $1`, pid, now); err != nil {
				return res, err
			}
			res.AutoPosted, kind = true, "auto_posted"
		}
	}
	if res.AutoPosted && facts != nil {
		if err := recordAttribution(ctx, q, pid, false); err != nil {
			return res, err
		}
	}
	info := map[string]any{"amount_paise": p.AmountPaise, "direction": p.Direction,
		"counterparty": counterparty(p), "suggested": suggestedName, "auto_posted": res.AutoPosted}
	// Routing (spec, Who gets nudged): the details question goes to whoever spent; when that isn't
	// known, the account's manager is asked "Who made this?" first. Anything else on an account
	// (a credit) goes to its manager (the primary holder unless someone else manages it), not to
	// whichever holder's phone reported it first.
	targets := []int64{c.MemberID}
	switch {
	case facts == nil && regID != nil:
		acct, err := attrib.LoadAccount(ctx, q, *regID)
		if err != nil {
			return res, err
		}
		targets = acct.Managers
	case facts == nil:
	case facts.SpentBy != nil:
		targets = []int64{*facts.SpentBy}
		info["spent_by_member_id"], info["spent_for"] = *facts.SpentBy, facts.SpentFor
	default:
		acct, err := attrib.LoadAccount(ctx, q, *regID)
		if err != nil {
			return res, err
		}
		members, err := attrib.Members(ctx, q, c.HouseholdID)
		if err != nil {
			return res, err
		}
		kind, targets = "who_made", acct.Managers
		info["members"] = members
	}
	for _, m := range targets {
		id, err := openNudge(ctx, q, c.HouseholdID, m, kind, pid, info)
		if err != nil {
			return res, err
		}
		if res.NudgeID == nil || m == c.MemberID {
			res.NudgeID, res.NudgeKind = &id, kind
		}
	}
	return res, nil
}

func openNudge(ctx context.Context, q db.Q, hh, member int64, kind string, pid int64, payload map[string]any) (int64, error) {
	b, _ := json.Marshal(payload)
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO nudge (household_id, member_id, kind, proposal_id, payload)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, hh, member, kind, pid, b).Scan(&id)
	return id, err
}

// saveFacts keeps the facts on the proposal until it is posted.
func saveFacts(ctx context.Context, q db.Q, pid int64, f attrib.Facts) error {
	var spentFor *string
	if f.SpentFor != "" {
		spentFor = &f.SpentFor
	}
	_, err := q.Exec(ctx, `UPDATE txn_proposal SET spent_by_member_id = $2, spent_for = $3, spent_for_member_id = $4, attribution = $5
		WHERE id = $1`, pid, f.SpentBy, spentFor, f.SpentForMember, f.Inferred)
	return err
}

// loadFacts reads the facts kept on a proposal.
func loadFacts(ctx context.Context, q db.Q, pid int64) (attrib.Facts, error) {
	var f attrib.Facts
	var spentFor *string
	err := q.QueryRow(ctx, `SELECT spent_by_member_id, spent_for, spent_for_member_id, attribution FROM txn_proposal WHERE id = $1`, pid).
		Scan(&f.SpentBy, &spentFor, &f.SpentForMember, &f.Inferred)
	if spentFor != nil {
		f.SpentFor = *spentFor
	}
	if f.Inferred == nil {
		f.Inferred = map[string]string{}
	}
	return f, err
}

// recordAttribution copies a posted debit's facts into txn_attribution.
func recordAttribution(ctx context.Context, q db.Q, pid int64, answered bool) error {
	var hh int64
	var entry, reg *int64
	var dir string
	if err := q.QueryRow(ctx, `SELECT household_id, entry_id, registry_id, direction FROM txn_proposal WHERE id = $1`, pid).
		Scan(&hh, &entry, &reg, &dir); err != nil {
		return err
	}
	if entry == nil || reg == nil || dir != "debit" {
		return nil
	}
	f, err := loadFacts(ctx, q, pid)
	if err != nil {
		return err
	}
	var asked *int64
	q.QueryRow(ctx, `SELECT member_id FROM nudge WHERE proposal_id = $1 AND kind = 'who_made' ORDER BY id LIMIT 1`, pid).Scan(&asked)
	return attrib.Record(ctx, q, hh, *entry, *reg, f, asked, answered)
}

func signed(p Parsed) int64 {
	if p.Direction == "debit" {
		return -p.AmountPaise
	}
	return p.AmountPaise
}

func counterparty(p Parsed) string {
	if c := strings.TrimSpace(p.Counterparty); c != "" {
		return c
	}
	return strings.TrimSpace(p.VPA)
}

// findRegistry finds the account the event names: by last 4 digits (and kind, when the template
// knows it), preferring an account whose sender IDs include this sender.
func findRegistry(ctx context.Context, q db.Q, hh int64, sender string, p Parsed) (regID, accID *int64, err error) {
	if p.AccountLast4 == "" && p.VPA == "" {
		return nil, nil, nil
	}
	err = q.QueryRow(ctx, `SELECT id, account_id FROM account_registry
		WHERE household_id = $1
		  AND (($2 <> '' AND last4 = $2) OR ($2 = '' AND $4 <> '' AND lower(vpa) = lower($4)))
		  AND ($3 = '' OR kind = $3 OR ($3 = 'upi' AND kind = 'bank'))
		  AND (kind <> 'debit_card' OR $3 = 'debit_card')
		ORDER BY archived_at IS NOT NULL, (upper($5) = ANY (SELECT upper(s) FROM unnest(sender_ids) s)) DESC, id
		LIMIT 1`, hh, p.AccountLast4, p.AccountKind, p.VPA, normSender(sender)).Scan(&regID, &accID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	return regID, accID, err
}

// normSender drops the operator prefix of an Indian SMS header: "VM-HDFCBK" and "AD-HDFCBK-S" are HDFCBK.
func normSender(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) > 3 && s[2] == '-' {
		s = s[3:]
	}
	if i := strings.LastIndex(s, "-"); i > 0 && len(s)-i <= 2 {
		s = s[:i]
	}
	return s
}

var refChars = regexp.MustCompile(`[^A-Za-z0-9]`)

func usableRef(r string) string {
	r = strings.ToUpper(refChars.ReplaceAllString(r, ""))
	// Mail is redacted before it is read, so its reference is masked (XX0956): it can't be told
	// apart from another payment's, nor match the SMS that prints it in full.
	if strings.HasPrefix(r, "XX") {
		return ""
	}
	if len(r) < 6 || strings.Trim(r, "0") == "" {
		return ""
	}
	return r
}

func dedupeKey(ref string, regID *int64, p Parsed, at time.Time) string {
	if ref != "" {
		return fmt.Sprintf("R|%s|%d|%s", ref, p.AmountPaise, p.Direction)
	}
	acct := "?" + p.AccountLast4
	if regID != nil {
		acct = fmt.Sprint(*regID)
	}
	return fmt.Sprintf("C|%s|%d|%s|%d", acct, p.AmountPaise, p.Direction, at.Unix())
}

var merchantNoise = regexp.MustCompile(`[^a-z0-9@.]+`)

// MerchantKey is how merchant memory recognises a payee: the VPA when there is one (stable across
// SMS wordings), else the counterparty name squashed to lowercase letters and digits.
func MerchantKey(counterparty, vpa string) string {
	if v := strings.ToLower(strings.TrimSpace(vpa)); strings.Contains(v, "@") {
		return "vpa:" + v
	}
	n := merchantNoise.ReplaceAllString(strings.ToLower(counterparty), "")
	if n == "" {
		return ""
	}
	return "name:" + n
}
