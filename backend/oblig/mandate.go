package oblig

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Autopay mandates (package C2): every UPI AutoPay, e-mandate / NACH, standing instruction or card
// autopay the household's messages and statements show, kept in the mandate table. A set-up or
// charge message records (or refreshes) one; a revoke, cancel or pause message marks it; statement
// and alert narrations of past mandate debits (NACH, ACH, ECS, AutoPay, SI) fill it from the ledger.
// Context only: no money moves here.

var (
	// A mandate was revoked, cancelled or paused (not a failed charge: the mandate still runs).
	mandateRevokedRe = regexp.MustCompile(`(?i)\b(?:revoked|cancell?ed|canceled|deactivated|deleted|expired|disabled|stopped|discontinued|de-?registered)\b`)
	mandatePausedRe  = regexp.MustCompile(`(?i)\bpaused\b`)
	mandateChargedRe = regexp.MustCompile(`(?i)\b(?:debited|deducted|charged|paid|executed|processed)\b`)
	// Narrations of mandate debits on statements and alerts.
	mandateNarrRe = regexp.MustCompile(`(?i)(?:\bnach\b|\bach[\s/-]*d\b|\bach\b|\becs\b|auto\s?pay|e-?mandate|\bmandate\b|standing\s+instruction|\bsi[\s/-])`)
	mandateNoise  = regexp.MustCompile(`(?i)\b(?:nach|ach|d|ecs|upi|autopay|auto|pay|e-?mandate|mandate|standing|instruction|si|tp|dr|debit|recurring)\b`)
)

// mandateKind names the kind of autopay a text describes.
func mandateKind(text string) string {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "upi"):
		return "upi_autopay"
	case regexp.MustCompile(`\b(?:nach|ach|ecs|e-?mandate|emandate)\b`).MatchString(t):
		return "emandate"
	case strings.Contains(t, "standing instruction") || regexp.MustCompile(`\bsi\b`).MatchString(t):
		return "standing_instruction"
	case strings.Contains(t, "card"):
		return "card"
	}
	return "autopay"
}

// Mandate is one autopay to record.
type Mandate struct {
	HouseholdID  int64
	MemberID     *int64
	RegistryID   *int64
	Payee        string
	MerchantKey  string
	Kind         string
	AmountPaise  *int64
	Recurrence   string
	Status       string // active | paused | revoked
	Seen         time.Time
	Charged      bool // the message (or entry) is a charge on it
	ObligationID *int64
	RawEventID   *int64
}

// mandateKey is one mandate per account and payee.
func mandateKey(reg *int64, mk, payee string) string {
	id := int64(0)
	if reg != nil {
		id = *reg
	}
	name := mk
	if name == "" {
		name = "words:" + strings.Join(Words(payee), " ")
	}
	return fmt.Sprintf("mandate:%d:%s", id, name)
}

// RecordMandate inserts or refreshes a mandate. A later sighting wins for status, amount and the
// subscription it pays; a charge bumps the count and the last charge date.
func RecordMandate(ctx context.Context, q db.Q, m Mandate) (int64, error) {
	if strings.TrimSpace(m.Payee) == "" && m.MerchantKey == "" {
		return 0, nil
	}
	if m.Status == "" {
		m.Status = "active"
	}
	if m.MerchantKey == "" {
		m.MerchantKey = merchantKey(m.Payee, "")
	}
	key := mandateKey(m.RegistryID, m.MerchantKey, m.Payee)
	// The same payee seen with and without the account (an SMS that names none, a statement line).
	var known string
	err := q.QueryRow(ctx, `SELECT dedupe_key FROM mandate WHERE household_id = $1 AND merchant_key = $2
		AND (registry_id IS NULL OR $3::bigint IS NULL OR registry_id = $3) ORDER BY id LIMIT 1`,
		m.HouseholdID, m.MerchantKey, m.RegistryID).Scan(&known)
	switch {
	case err == nil:
		key = known
	case !isNoRows(err):
		return 0, err
	}
	var charged *time.Time
	n := 0
	if m.Charged {
		charged, n = &m.Seen, 1
	}
	var id int64
	err = q.QueryRow(ctx, `INSERT INTO mandate (household_id, member_id, registry_id, payee, merchant_key, kind, amount_paise,
		  recurrence, status, first_seen_on, last_seen_on, last_charged_on, charges, obligation_id, source_raw_event_id, dedupe_key)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, NULLIF($8, ''), $9, $10, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (household_id, dedupe_key) DO UPDATE SET
		  status = CASE WHEN EXCLUDED.last_seen_on >= mandate.last_seen_on THEN EXCLUDED.status ELSE mandate.status END,
		  amount_paise = COALESCE(EXCLUDED.amount_paise, mandate.amount_paise),
		  recurrence = COALESCE(EXCLUDED.recurrence, mandate.recurrence),
		  kind = CASE WHEN mandate.kind = 'autopay' THEN EXCLUDED.kind ELSE mandate.kind END,
		  obligation_id = COALESCE(EXCLUDED.obligation_id, mandate.obligation_id),
		  registry_id = COALESCE(mandate.registry_id, EXCLUDED.registry_id),
		  first_seen_on = LEAST(mandate.first_seen_on, EXCLUDED.first_seen_on),
		  last_seen_on = GREATEST(mandate.last_seen_on, EXCLUDED.last_seen_on),
		  last_charged_on = GREATEST(mandate.last_charged_on, EXCLUDED.last_charged_on),
		  charges = mandate.charges + EXCLUDED.charges
		RETURNING id`,
		m.HouseholdID, m.MemberID, m.RegistryID, strings.TrimSpace(m.Payee), m.MerchantKey, m.Kind, m.AmountPaise,
		m.Recurrence, m.Status, today(m.Seen), charged, n, m.ObligationID, m.RawEventID, key).Scan(&id)
	return id, err
}

// mandateOff handles a message that says a mandate was revoked, cancelled or paused: the mandate is
// marked, and the subscription it paid stops expecting charges (cancelled) when revoked. ok is false
// when the text isn't such a message.
func mandateOff(ctx context.Context, q db.Q, m Message) (bool, error) {
	if !mandateRe.MatchString(m.Text) {
		return false, nil
	}
	status := ""
	switch {
	case mandateRevokedRe.MatchString(m.Text):
		status = "revoked"
	case mandatePausedRe.MatchString(m.Text):
		status = "paused"
	default:
		return false, nil
	}
	payee := strings.TrimSpace(m.Counterparty)
	if payee == "" {
		payee = counterpartyOf(m.Text)
	}
	mk := merchantKey(payee, m.VPA)
	if payee == "" && mk == "" {
		return true, nil
	}
	member, raw := m.MemberID, m.RawEventID
	key := mandateKey(m.RegistryID, mk, payee)
	// The mandate may have been recorded without the account (or with it): find it by payee.
	var id int64
	var obl *int64
	err := q.QueryRow(ctx, `SELECT id, obligation_id FROM mandate WHERE household_id = $1 AND (dedupe_key = $2
		  OR (merchant_key = NULLIF($3, '') AND ($4::bigint IS NULL OR registry_id IS NULL OR registry_id = $4)))
		ORDER BY last_seen_on DESC LIMIT 1`, m.HouseholdID, key, mk, m.RegistryID).Scan(&id, &obl)
	switch {
	case isNoRows(err):
		_, err = RecordMandate(ctx, q, Mandate{HouseholdID: m.HouseholdID, MemberID: &member, RegistryID: m.RegistryID,
			Payee: payee, MerchantKey: mk, Kind: mandateKind(m.Text), Status: status, Seen: m.ReceivedAt, RawEventID: &raw})
		return true, err
	case err != nil:
		return true, err
	}
	if _, err := q.Exec(ctx, `UPDATE mandate SET status = $2, last_seen_on = GREATEST(last_seen_on, $3) WHERE id = $1`,
		id, status, today(m.ReceivedAt)); err != nil {
		return true, err
	}
	if status == "revoked" && obl != nil {
		return true, Cancel(ctx, q, m.HouseholdID, *obl)
	}
	return true, nil
}

// MandatesFromLedger records mandates from the past year's debits whose narration names a mandate
// debit (NACH, ACH, ECS, AutoPay, SI): one per account and payee, with the latest amount and the
// subscription that matched it, if any. Idempotent (only debits not yet counted are added).
func MandatesFromLedger(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	t := today(now)
	rows, err := q.Query(ctx, `SELECT e.id, e.entry_date, -p.amount_paise, r.id, COALESCE((SELECT a.member_id FROM account_access a WHERE a.registry_id = r.id
		    AND a.role = 'manager' ORDER BY a.member_id LIMIT 1), r.legal_owner_member_id), e.narration,
		  (SELECT m.obligation_id FROM obligation_match m JOIN obligation o ON o.id = m.obligation_id
		    WHERE m.entry_id = e.id AND o.kind = 'subscription' LIMIT 1)
		FROM posting p
		JOIN account_registry r ON r.account_id = p.account_id
		JOIN journal_entry e ON e.id = p.entry_id
		WHERE e.household_id = $1 AND r.household_id = $1 AND p.amount_paise < 0 AND e.entry_date >= $2
		  AND e.reverses_id IS NULL AND e.narration ~* '(nach|ach|ecs|auto ?pay|mandate|standing instruction|(^|[^a-z])si[ /-])'
		  AND NOT EXISTS (SELECT 1 FROM mandate_entry_seen s WHERE s.entry_id = e.id)
		ORDER BY e.entry_date, e.id`, hh, t.AddDate(-1, 0, 0))
	if err != nil {
		return 0, err
	}
	type found struct {
		id, paise, reg int64
		member         *int64
		date           time.Time
		narr           string
		obl            *int64
	}
	var fs []found
	var f found
	if _, err := pgx.ForEachRow(rows, []any{&f.id, &f.date, &f.paise, &f.reg, &f.member, &f.narr, &f.obl}, func() error {
		if mandateNarrRe.MatchString(f.narr) {
			fs = append(fs, f)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	n := 0
	for _, f := range fs {
		payee := payeeOfNarration(f.narr)
		if payee != "" {
			reg, paise := f.reg, f.paise
			if _, err := RecordMandate(ctx, q, Mandate{HouseholdID: hh, MemberID: f.member, RegistryID: &reg, Payee: payee,
				Kind: mandateKind(f.narr), AmountPaise: &paise, Seen: f.date, Charged: true, ObligationID: f.obl}); err != nil {
				return n, err
			}
			n++
		}
		if _, err := q.Exec(ctx, `INSERT INTO mandate_entry_seen (entry_id, household_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			f.id, hh); err != nil {
			return n, err
		}
	}
	return n, nil
}

// payeeOfNarration is a narration without the mandate words, digits and references: "ACH D- TP ACH
// ICICIPRULIFE-123456" -> "ICICIPRULIFE".
func payeeOfNarration(narr string) string {
	s := regexp.MustCompile(`[^A-Za-z ]+`).ReplaceAllString(narr, " ")
	s = mandateNoise.ReplaceAllString(s, " ")
	var words []string
	for _, w := range strings.Fields(s) {
		if len(w) > 1 {
			words = append(words, w)
		}
		if len(words) == 3 {
			break
		}
	}
	return strings.Join(words, " ")
}
