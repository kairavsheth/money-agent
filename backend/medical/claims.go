package medical

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Claim is one medical bill or claim as the app and the agent read it.
type Claim struct {
	ID            int64      `json:"id"`
	MemberID      *int64     `json:"member_id,omitempty"`
	Member        string     `json:"member,omitempty"`
	ClaimRef      string     `json:"claim_ref,omitempty"` // empty while it is only a payment
	Insurer       string     `json:"insurer,omitempty"`
	Patient       string     `json:"patient,omitempty"`
	Hospital      string     `json:"hospital,omitempty"`
	Kind          string     `json:"kind"`
	Status        string     `json:"status"`
	TreatedOn     *time.Time `json:"treated_on,omitempty"`
	StatusOn      *time.Time `json:"status_on,omitempty"`
	BillPaise     *int64     `json:"bill_paise,omitempty"`
	ClaimedPaise  *int64     `json:"claimed_paise,omitempty"`
	ApprovedPaise *int64     `json:"approved_paise,omitempty"`
	SettledPaise  *int64     `json:"settled_paise,omitempty"`
	OwedPaise     *int64     `json:"owed_paise,omitempty"` // still expected from the insurer
	OwedBy        *time.Time `json:"owed_by,omitempty"`
	EntryID       *int64     `json:"entry_id,omitempty"`
	Notes         string     `json:"notes,omitempty"`
}

const claimSelect = `SELECT c.id, c.member_id, COALESCE(m.display_name, ''), CASE WHEN c.claim_ref LIKE '%:%' THEN '' ELSE c.claim_ref END,
	c.insurer, c.patient, c.hospital, c.kind, c.status, c.treated_on, c.status_on, c.bill_paise, c.claimed_paise, c.approved_paise,
	c.settled_paise, CASE WHEN o.status IN ('open','escalated') THEN o.expected_paise END, CASE WHEN o.status IN ('open','escalated') THEN o.due_by END,
	c.entry_id, c.notes
	FROM medical_claim c LEFT JOIN member m ON m.id = c.member_id LEFT JOIN obligation o ON o.id = c.obligation_id`

func scanClaims(rows pgx.Rows) ([]Claim, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Claim, error) {
		var c Claim
		return c, r.Scan(&c.ID, &c.MemberID, &c.Member, &c.ClaimRef, &c.Insurer, &c.Patient, &c.Hospital, &c.Kind, &c.Status,
			&c.TreatedOn, &c.StatusOn, &c.BillPaise, &c.ClaimedPaise, &c.ApprovedPaise, &c.SettledPaise, &c.OwedPaise, &c.OwedBy,
			&c.EntryID, &c.Notes)
	})
}

// Claims lists the household's claims and hospital bills: everything still open, and the last two
// years of the rest, newest first.
func Claims(ctx context.Context, q db.Q, hh int64) ([]Claim, error) {
	rows, err := q.Query(ctx, claimSelect+` WHERE c.household_id = $1
		AND (c.status IN ('asked','to_file','filed','query','approved') OR COALESCE(c.status_on, c.treated_on, c.created_at::date) > current_date - 730)
		AND c.status <> 'dropped'
		ORDER BY COALESCE(c.status_on, c.treated_on) DESC NULLS LAST, c.id DESC LIMIT 100`, hh)
	if err != nil {
		return nil, err
	}
	return scanClaims(rows)
}

// GetClaim reads one claim.
func GetClaim(ctx context.Context, q db.Q, hh, id int64) (Claim, error) {
	rows, err := q.Query(ctx, claimSelect+` WHERE c.household_id = $1 AND c.id = $2`, hh, id)
	if err != nil {
		return Claim{}, err
	}
	list, err := scanClaims(rows)
	if err != nil {
		return Claim{}, err
	}
	if len(list) == 0 {
		return Claim{}, ErrNotFound
	}
	return list[0], nil
}

// ClaimInput adds a claim by hand, or changes one: nil fields are left as they are.
type ClaimInput struct {
	ClaimRef      *string `json:"claim_ref"`
	Insurer       *string `json:"insurer"`
	Patient       *string `json:"patient"`
	Hospital      *string `json:"hospital"`
	Kind          *string `json:"kind"`   // reimbursement | cashless
	Status        *string `json:"status"` // to_file | filed | query | approved | settled | rejected | dropped
	TreatedOn     *string `json:"treated_on"`
	BillPaise     *int64  `json:"bill_paise"`
	ClaimedPaise  *int64  `json:"claimed_paise"`
	ApprovedPaise *int64  `json:"approved_paise"`
	SettledPaise  *int64  `json:"settled_paise"`
	Notes         *string `json:"notes"`
}

func (in *ClaimInput) check() error {
	if in.Kind != nil && *in.Kind != "reimbursement" && *in.Kind != "cashless" {
		return errors.New("kind: reimbursement or cashless")
	}
	if in.Status != nil {
		if _, ok := rank[*in.Status]; !ok || *in.Status == Asked {
			return errors.New("status: to_file, filed, query, approved, settled, rejected or dropped")
		}
	}
	if in.TreatedOn != nil {
		if _, err := time.Parse("2006-01-02", *in.TreatedOn); err != nil {
			return errors.New("treated_on: YYYY-MM-DD")
		}
	}
	for _, p := range []*int64{in.BillPaise, in.ClaimedPaise, in.ApprovedPaise, in.SettledPaise} {
		if p != nil && *p < 0 {
			return errors.New("amounts are paise, not below 0")
		}
	}
	if in.ClaimRef != nil {
		r := NormRef(*in.ClaimRef)
		if r == "" || len(r) > 40 {
			return errors.New("claim_ref: the claim number")
		}
		in.ClaimRef = &r
	}
	for _, s := range []*string{in.Insurer, in.Patient, in.Hospital} {
		if s != nil && len(*s) > 120 {
			return errors.New("insurer, patient, hospital: at most 120 characters")
		}
	}
	return nil
}

// AddClaim records a claim a member tells us about.
func AddClaim(ctx context.Context, q db.Q, hh, by int64, in ClaimInput, now time.Time) (Claim, error) {
	if err := in.check(); err != nil {
		return Claim{}, errors.Join(ErrInvalid, err)
	}
	ref := ""
	if in.ClaimRef != nil {
		ref = *in.ClaimRef
	}
	status := Filed
	if in.Status != nil {
		status = *in.Status
	} else if ref == "" {
		status = ToFile
	}
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO medical_claim (household_id, member_id, claim_ref, kind, status, treated_on, status_on)
		VALUES ($1, $2, CASE WHEN $3 = '' THEN 'own:' || nextval('medical_claim_id_seq') ELSE $3 END, 'reimbursement', $4, $5, $5)
		ON CONFLICT (household_id, claim_ref) DO NOTHING RETURNING id`,
		hh, by, ref, status, day(now).Format("2006-01-02")).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Claim{}, errors.Join(ErrInvalid, fmt.Errorf("claim %s is already tracked", ref))
	}
	if err != nil {
		return Claim{}, err
	}
	in.ClaimRef = nil
	return UpdateClaim(ctx, q, hh, by, id, in, now)
}

// UpdateClaim changes a claim and keeps the money owed in step.
func UpdateClaim(ctx context.Context, q db.Q, hh, by, id int64, in ClaimInput, now time.Time) (Claim, error) {
	if err := in.check(); err != nil {
		return Claim{}, errors.Join(ErrInvalid, err)
	}
	tag, err := q.Exec(ctx, `UPDATE medical_claim SET claim_ref = COALESCE($3, claim_ref), insurer = COALESCE($4, insurer),
		patient = COALESCE($5, patient), hospital = COALESCE($6, hospital), kind = COALESCE($7, kind),
		status_on = CASE WHEN $8::text IS NOT NULL AND $8 <> status THEN $14::date ELSE status_on END, status = COALESCE($8, status),
		treated_on = COALESCE($9::date, treated_on), bill_paise = COALESCE(NULLIF($10::bigint, 0), bill_paise),
		claimed_paise = COALESCE(NULLIF($11::bigint, 0), claimed_paise), approved_paise = COALESCE($12, approved_paise),
		settled_paise = COALESCE($13, settled_paise), notes = COALESCE($15, notes), updated_at = now()
		WHERE household_id = $1 AND id = $2`,
		hh, id, in.ClaimRef, trim(in.Insurer), trim(in.Patient), trim(in.Hospital), in.Kind, in.Status, in.TreatedOn, in.BillPaise,
		in.ClaimedPaise, in.ApprovedPaise, in.SettledPaise, day(now).Format("2006-01-02"), trim(in.Notes))
	if err != nil {
		if strings.Contains(err.Error(), "medical_claim_household_id_claim_ref_key") {
			return Claim{}, errors.Join(ErrInvalid, errors.New("that claim number is already tracked"))
		}
		return Claim{}, err
	}
	if tag.RowsAffected() == 0 {
		return Claim{}, ErrNotFound
	}
	if in.Status != nil {
		if _, err := q.Exec(ctx, `INSERT INTO medical_claim_event (household_id, claim_id, event, amount_paise, on_date)
			SELECT $1, $2, 'member', COALESCE(settled_paise, approved_paise, claimed_paise), $3 FROM medical_claim WHERE id = $2`,
			hh, id, day(now).Format("2006-01-02")); err != nil {
			return Claim{}, err
		}
	}
	if err := Owe(ctx, q, hh, id, now, &Result{}); err != nil {
		return Claim{}, err
	}
	if in.Status != nil && *in.Status == Settled {
		// Said settled by hand: stop watching for the money.
		if _, err := q.Exec(ctx, `UPDATE obligation SET status = 'closed', closed_at = now() WHERE id = (SELECT obligation_id FROM medical_claim WHERE id = $1)
			AND status IN ('open','escalated')`, id); err != nil {
			return Claim{}, err
		}
	}
	return GetClaim(ctx, q, hh, id)
}

// Answers to the "Claim it from insurance?" card on a hospital payment.
const (
	AnswerClaim    = "claim"    // they will claim it: a claim to file
	AnswerCashless = "cashless" // insurance paid the hospital; this was the part not covered
	AnswerNo       = "no"       // not claiming
)

// AnswerBill files the answer to an asked hospital payment.
func AnswerBill(ctx context.Context, q db.Q, hh, id int64, answer string, now time.Time) (Claim, error) {
	status, kind := ToFile, "reimbursement"
	switch answer {
	case AnswerClaim:
	case AnswerCashless:
		status, kind = Settled, "cashless"
	case AnswerNo:
		status = Dropped
	default:
		return Claim{}, ErrInvalid
	}
	tag, err := q.Exec(ctx, `UPDATE medical_claim SET status = $3, kind = $4, status_on = $5, updated_at = now()
		WHERE household_id = $1 AND id = $2 AND status = 'asked'`, hh, id, status, kind, day(now).Format("2006-01-02"))
	if err != nil {
		return Claim{}, err
	}
	if tag.RowsAffected() == 0 {
		if _, err := GetClaim(ctx, q, hh, id); err != nil {
			return Claim{}, err
		}
		return Claim{}, errors.Join(ErrInvalid, errors.New("already answered"))
	}
	return GetClaim(ctx, q, hh, id)
}
