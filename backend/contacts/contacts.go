// Package contacts keeps the people each member chose to link from their phone, with their UPI IDs.
// The backend never sees a phone number, only its SHA-256.
package contacts

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/upi"
)

var ErrInvalid = errors.New("invalid contact")

// MaxBatch is the most contacts one request may link.
const MaxBatch = 500

// Input is one contact the member linked on their phone.
type Input struct {
	Name            string   `json:"name"`
	PhoneSHA256     string   `json:"phone_sha256"`
	VPAs            []string `json:"vpas"`
	SplitwiseUserID *int64   `json:"splitwise_user_id,omitempty"`
	// Nicknames from the phone's contact ("Ronnie"), for finding the person by what they're called.
	Nicknames []string `json:"nicknames,omitempty"`
}

type VPA struct {
	VPA         string `json:"vpa"`
	LearnedFrom string `json:"learned_from"` // manual, sms, notification, splitwise
	Confirmed   bool   `json:"confirmed"`
}

type Contact struct {
	ID              int64    `json:"id"`
	Name            string   `json:"name"`
	PhoneSHA256     string   `json:"phone_sha256,omitempty"`
	SplitwiseUserID *int64   `json:"splitwise_user_id,omitempty"`
	Nicknames       []string `json:"nicknames,omitempty"`
	VPAs            []VPA    `json:"vpas"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validate(in *Input) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 200 {
		return fmt.Errorf("%w: name is required (at most 200 characters)", ErrInvalid)
	}
	in.PhoneSHA256 = strings.ToLower(strings.TrimSpace(in.PhoneSHA256))
	if !sha256Hex.MatchString(in.PhoneSHA256) {
		return fmt.Errorf("%w: phone_sha256 must be 64 hex characters (the SHA-256 of the number, never the number)", ErrInvalid)
	}
	if len(in.VPAs) > 20 {
		return fmt.Errorf("%w: at most 20 UPI IDs per contact", ErrInvalid)
	}
	for i, v := range in.VPAs {
		v = upi.NormalizeVPA(v)
		if !upi.ValidVPA(v) {
			return fmt.Errorf("%w: %q is not a UPI ID", ErrInvalid, in.VPAs[i])
		}
		in.VPAs[i] = v
	}
	var nicks []string
	for _, n := range in.Nicknames {
		n = strings.TrimSpace(n)
		if n != "" && len(n) <= 100 && !strings.EqualFold(n, in.Name) && len(nicks) < 10 {
			nicks = append(nicks, n)
		}
	}
	in.Nicknames = nicks
	if in.SplitwiseUserID != nil && *in.SplitwiseUserID <= 0 {
		return fmt.Errorf("%w: splitwise_user_id must be positive", ErrInvalid)
	}
	return nil
}

// Upsert links contacts for the member, keyed by phone hash: the name and Splitwise user are
// updated, and each UPI ID is saved as confirmed (it came from the member). UPI IDs already known
// keep where they were first learned and become confirmed. Nothing is removed. It returns the
// member's contacts as stored after the change, in input order.
func Upsert(ctx context.Context, q db.Q, householdID, memberID int64, in []Input) ([]Contact, error) {
	if len(in) == 0 || len(in) > MaxBatch {
		return nil, fmt.Errorf("%w: send between 1 and %d contacts", ErrInvalid, MaxBatch)
	}
	for i := range in {
		if err := validate(&in[i]); err != nil {
			return nil, fmt.Errorf("contact %d: %w", i, err)
		}
	}
	ids := make([]int64, 0, len(in))
	for _, c := range in {
		var id int64
		nicks := c.Nicknames
		if nicks == nil {
			nicks = []string{}
		}
		if err := q.QueryRow(ctx, `INSERT INTO contact (household_id, member_id, name, phone_sha256, splitwise_user_id, nicknames)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (member_id, phone_sha256) DO UPDATE SET name = EXCLUDED.name,
			  splitwise_user_id = COALESCE(EXCLUDED.splitwise_user_id, contact.splitwise_user_id),
			  nicknames = CASE WHEN cardinality(EXCLUDED.nicknames) > 0 THEN EXCLUDED.nicknames ELSE contact.nicknames END
			RETURNING id`, householdID, memberID, c.Name, c.PhoneSHA256, c.SplitwiseUserID, nicks).Scan(&id); err != nil {
			return nil, err
		}
		for _, v := range c.VPAs {
			if _, err := q.Exec(ctx, `INSERT INTO contact_vpa (contact_id, vpa, learned_from, confirmed)
				VALUES ($1, $2, 'manual', true) ON CONFLICT (contact_id, vpa) DO UPDATE SET confirmed = true`, id, v); err != nil {
				return nil, err
			}
		}
		ids = append(ids, id)
	}
	all, err := load(ctx, q, householdID, memberID, ids)
	if err != nil {
		return nil, err
	}
	byID := map[int64]Contact{}
	for _, c := range all {
		byID[c.ID] = c
	}
	out := make([]Contact, 0, len(ids))
	seen := map[int64]bool{}
	for _, id := range ids {
		if !seen[id] {
			out = append(out, byID[id])
			seen[id] = true
		}
	}
	return out, nil
}

// List returns the member's contacts with their UPI IDs, by name.
func List(ctx context.Context, q db.Q, householdID, memberID int64) ([]Contact, error) {
	return load(ctx, q, householdID, memberID, nil)
}

func load(ctx context.Context, q db.Q, householdID, memberID int64, only []int64) ([]Contact, error) {
	rows, err := q.Query(ctx, `SELECT c.id, c.name, COALESCE(c.phone_sha256, ''), c.splitwise_user_id, c.nicknames, v.vpa, v.learned_from, v.confirmed
		FROM contact c LEFT JOIN contact_vpa v ON v.contact_id = c.id
		WHERE c.household_id = $1 AND c.member_id = $2 AND ($3::bigint[] IS NULL OR c.id = ANY($3))
		ORDER BY lower(c.name), c.id, v.confirmed DESC, v.id`, householdID, memberID, only)
	if err != nil {
		return nil, err
	}
	var out []Contact
	var (
		c      Contact
		nicks  []string
		vpa    *string
		from   *string
		conf   *bool
		lastID int64 = -1
	)
	_, err = pgx.ForEachRow(rows, []any{&c.ID, &c.Name, &c.PhoneSHA256, &c.SplitwiseUserID, &nicks, &vpa, &from, &conf}, func() error {
		if c.ID != lastID {
			out = append(out, Contact{ID: c.ID, Name: c.Name, PhoneSHA256: c.PhoneSHA256, SplitwiseUserID: c.SplitwiseUserID,
				Nicknames: append([]string(nil), nicks...), VPAs: []VPA{}})
			lastID = c.ID
		}
		if vpa != nil {
			cur := &out[len(out)-1]
			cur.VPAs = append(cur.VPAs, VPA{VPA: *vpa, LearnedFrom: *from, Confirmed: *conf})
		}
		return nil
	})
	if out == nil {
		out = []Contact{}
	}
	return out, err
}

// honorifics are dropped before comparing names.
var honorifics = map[string]bool{"mr": true, "mrs": true, "ms": true, "miss": true, "dr": true, "shri": true,
	"sri": true, "smt": true, "kumari": true}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// NameKey normalises a person's name for comparison: lowercase words, honorifics dropped, in
// sorted order (bank SMS often print "SHAH PRIYA" for Priya Shah).
func NameKey(s string) string {
	var ws []string
	for _, w := range nonName.Split(strings.ToLower(s), -1) {
		if w != "" && !honorifics[w] {
			ws = append(ws, w)
		}
	}
	sort.Strings(ws)
	return strings.Join(ws, " ")
}

// Learn saves the payee's UPI ID from a confirmed debit, unconfirmed, on the member's contact of
// the same name. It does nothing (and reports false) unless the proposal is a confirmed debit
// captured from an SMS or notification, the payee has both a name and a UPI ID, exactly one of the
// member's contacts has that name, and none of the member's contacts already has that UPI ID. The
// member confirms it later (POST /contacts with the ID).
func Learn(ctx context.Context, q db.Q, proposalID int64) (bool, error) {
	var (
		hh, member, rawEvent int64
		memberID             *int64
		status, direction    string
		counterparty, mkey   *string
		source               string
	)
	err := q.QueryRow(ctx, `SELECT p.household_id, p.member_id, p.status, p.direction, p.counterparty, p.merchant_key,
		  p.raw_event_id, r.source
		FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id WHERE p.id = $1`, proposalID).
		Scan(&hh, &memberID, &status, &direction, &counterparty, &mkey, &rawEvent, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if memberID == nil || direction != "debit" || (status != "confirmed" && status != "edited") ||
		(source != "sms" && source != "notification") || counterparty == nil || mkey == nil {
		return false, nil
	}
	member = *memberID
	vpa, ok := strings.CutPrefix(*mkey, "vpa:")
	if !ok || !upi.ValidVPA(vpa) {
		return false, nil
	}
	name := NameKey(*counterparty)
	if name == "" || strings.Contains(*counterparty, "@") {
		return false, nil // the counterparty is the UPI ID itself: no name to go by
	}
	var known bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM contact_vpa v JOIN contact c ON c.id = v.contact_id
		WHERE c.member_id = $1 AND v.vpa = $2)`, member, vpa).Scan(&known); err != nil || known {
		return false, err
	}
	rows, err := q.Query(ctx, `SELECT id, name FROM contact WHERE household_id = $1 AND member_id = $2`, hh, member)
	if err != nil {
		return false, err
	}
	var match []int64
	var id int64
	var cname string
	if _, err := pgx.ForEachRow(rows, []any{&id, &cname}, func() error {
		if NameKey(cname) == name {
			match = append(match, id)
		}
		return nil
	}); err != nil {
		return false, err
	}
	if len(match) != 1 {
		return false, nil
	}
	tag, err := q.Exec(ctx, `INSERT INTO contact_vpa (contact_id, vpa, learned_from, raw_event_id, confirmed)
		VALUES ($1, $2, $3, $4, false) ON CONFLICT (contact_id, vpa) DO NOTHING`, match[0], vpa, source, rawEvent)
	return tag.RowsAffected() == 1, err
}

// Person is someone a member can name: a household member, a Splitwise friend or a contact.
type Person struct {
	Name      string
	Nicknames []string
	Member    bool
}

// Match finds who a said name means ("rohan", "Ronnie"): an exact name or nickname wins (a household
// member first); otherwise every person with a word of their name, or a nickname, starting with it.
// Several results mean the member must pick one.
func Match(said string, people []Person) []string {
	q := strings.ToLower(strings.TrimSpace(said))
	if q == "" {
		return nil
	}
	var exact, member, partial []string
	seen := map[string]bool{}
	add := func(list *[]string, name string) {
		k := strings.ToLower(name)
		if !seen[k] {
			seen[k] = true
			*list = append(*list, name)
		}
	}
	for _, p := range people {
		hit := strings.EqualFold(p.Name, q)
		for _, n := range p.Nicknames {
			hit = hit || strings.EqualFold(n, q)
		}
		if hit && p.Member {
			add(&member, p.Name)
		} else if hit {
			add(&exact, p.Name)
		}
	}
	if len(member) > 0 {
		return member
	}
	if len(exact) > 0 {
		return exact
	}
	for _, p := range people {
		words := strings.Fields(strings.ToLower(p.Name))
		for _, n := range p.Nicknames {
			words = append(words, strings.ToLower(n))
		}
		for _, w := range words {
			if strings.HasPrefix(w, q) || strings.HasPrefix(q, w+" ") || strings.HasPrefix(strings.ToLower(p.Name), q) {
				add(&partial, p.Name)
				break
			}
		}
	}
	return partial
}
