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

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/gate"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ingest"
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
	Template     string     `json:"template,omitempty"` // the device template that matched
}

type Event struct {
	ClientID     string    `json:"client_id"`
	Source       string    `json:"source"` // sms | notification
	Sender       string    `json:"sender"`
	TextRedacted string    `json:"text_redacted"`
	Parsed       *Parsed   `json:"parsed"`
	ReceivedAt   time.Time `json:"received_at"`
	PlaceID      *int64    `json:"place_id,omitempty"`
}

type Result struct {
	ClientID   string `json:"client_id"`
	Status     string `json:"status"` // new | duplicate | unparsed | rejected
	ProposalID *int64 `json:"proposal_id,omitempty"`
	NudgeID    *int64 `json:"nudge_id,omitempty"`
	// Suggested is the category the phone can offer on its nudge ("Confirm guess").
	Suggested string `json:"suggested,omitempty"`
	// AutoPosted: the gate posted it to Suggested; the phone shows a silent notification with Change.
	AutoPosted bool   `json:"auto_posted,omitempty"`
	Message    string `json:"message,omitempty"`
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
	if ev.Parsed == nil {
		// Kept for the server's templates and then the LLM fallback (parsers.Fallback).
		if _, err := q.Exec(ctx, `INSERT INTO parse_attempt (raw_event_id, household_id, member_id, device_id)
			VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, evID, c.HouseholdID, c.MemberID, c.DeviceID); err != nil {
			return res, err
		}
		res.Status = "unparsed"
		return res, nil
	}
	src := Source{RawEventID: evID, Sender: ev.Sender, ReceivedAt: ev.ReceivedAt, PlaceID: ev.PlaceID,
		DeviceID: &c.DeviceID, DocKind: docKind(*ev.Parsed)}
	if id, err := strconv.ParseInt(ev.Parsed.Template, 10, 64); err == nil {
		var active bool
		if err := q.QueryRow(ctx, `SELECT status = 'active' FROM parser_template WHERE id = $1`, id).Scan(&active); err == nil && active {
			src.ParserID = &id
		}
	}
	r, err := Propose(ctx, q, c, src, *ev.Parsed, 1, time.Now())
	r.ClientID = ev.ClientID
	return r, err
}

// Source is where a parsed transaction came from.
type Source struct {
	RawEventID int64
	Sender     string
	ReceivedAt time.Time
	PlaceID    *int64
	DeviceID   *int64
	DocKind    string // bank_txn | card_txn | upi: the gate may hold a kind to stricter terms
	// ParserID is the active template that read the text; DraftedTemplateID the candidate an LLM
	// parse drafted. The member's answer counts for or against that template.
	ParserID, DraftedTemplateID *int64
}

// DocKind is the parser_template kind of a parsed transaction.
func DocKind(p Parsed) string { return docKind(p) }

func docKind(p Parsed) string {
	switch p.AccountKind {
	case "card":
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
	occurred := src.ReceivedAt
	if p.OccurredAt != nil && !p.OccurredAt.IsZero() {
		occurred = *p.OccurredAt
	}

	regID, accID, err := findRegistry(ctx, q, c.HouseholdID, src.Sender, p)
	if err != nil {
		return res, err
	}
	if regID == nil && p.AccountLast4 != "" {
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &c.MemberID, Kind: "registry_prompt",
			DedupeKey: fmt.Sprintf("registry:%s:%s", strings.ToUpper(src.Sender), p.AccountLast4),
			Title:     fmt.Sprintf("Which account ends in %s? (%s)", p.AccountLast4, src.Sender),
			Payload:   map[string]any{"sender": src.Sender, "last4": p.AccountLast4, "kind": p.AccountKind}}); err != nil {
			return res, err
		}
	}

	// The same payment seen before (SMS and notification, or another phone)?
	ref := usableRef(p.Reference)
	var dup *int64
	err = q.QueryRow(ctx, `SELECT id FROM txn_proposal
		WHERE household_id = $1 AND amount_paise = $2 AND direction = $3
		  AND ((reference IS NOT NULL AND reference = $4)
		       OR (registry_id IS NOT DISTINCT FROM $5 AND occurred_at BETWEEN $6 AND $7
		           AND (reference IS NULL OR $4 = '' OR reference = $4)))
		ORDER BY id LIMIT 1`,
		c.HouseholdID, p.AmountPaise, p.Direction, ref, regID, occurred.Add(-dupWindow), occurred.Add(dupWindow)).Scan(&dup)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return res, err
	}
	if dup != nil {
		res.Status, res.ProposalID = "duplicate", dup
		return res, nil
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
		parser_id, drafted_template_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$16,$12,$13,$14,$15,$17,$18)
		ON CONFLICT (household_id, dedupe_key) DO NOTHING RETURNING id`,
		c.HouseholdID, c.MemberID, evID, key, occurred.In(IST).Format("2006-01-02"), occurred, p.AmountPaise, p.Direction,
		cpArg, mkArg, suggested, regID, refArg, src.DeviceID, src.PlaceID, confidence,
		src.ParserID, src.DraftedTemplateID).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		res.Status = "duplicate"
		q.QueryRow(ctx, `SELECT id FROM txn_proposal WHERE household_id = $1 AND dedupe_key = $2`, c.HouseholdID, key).Scan(&res.ProposalID)
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.Status, res.ProposalID, res.Suggested = "new", &pid, suggestedName

	// A statement may already have posted it (to Uncategorized): attach, so the answer reclassifies.
	if accID != nil {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET entry_id = (
			SELECT e.id FROM journal_entry e JOIN posting po ON po.entry_id = e.id
			JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv'
			WHERE e.household_id = $2 AND po.account_id = $3 AND po.amount_paise = $4
			  AND e.entry_date BETWEEN $5::date - 3 AND $5::date + 3
			  AND NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
			ORDER BY abs(e.entry_date - $5::date), e.id LIMIT 1)
			WHERE id = $1`, pid, c.HouseholdID, *accID, signed(p), occurred.In(IST).Format("2006-01-02")); err != nil {
			return res, err
		}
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
	payload, _ := json.Marshal(map[string]any{"amount_paise": p.AmountPaise, "direction": p.Direction,
		"counterparty": counterparty(p), "suggested": suggestedName, "auto_posted": res.AutoPosted})
	var nid int64
	if err := q.QueryRow(ctx, `INSERT INTO nudge (household_id, member_id, kind, proposal_id, payload)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, c.HouseholdID, c.MemberID, kind, pid, payload).Scan(&nid); err != nil {
		return res, err
	}
	res.NudgeID = &nid
	return res, nil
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
		ORDER BY (upper($5) = ANY (SELECT upper(s) FROM unnest(sender_ids) s)) DESC, id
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
