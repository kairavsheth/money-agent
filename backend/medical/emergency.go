package medical

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Emergency information: what the household has and where it is, open to every member.

// Item kinds (emergency_item.kind).
var ItemKinds = []string{"account", "card", "investment", "policy", "loan", "locker", "property", "document", "contact", "note"}

// Item is one emergency_item.
type Item struct {
	ID            int64     `json:"id"`
	Kind          string    `json:"kind"`
	Title         string    `json:"title"`
	Institution   string    `json:"institution,omitempty"`
	RefHint       string    `json:"ref_hint,omitempty"`
	HolderID      *int64    `json:"holder_member_id,omitempty"`
	Holder        string    `json:"holder,omitempty"`
	Nominee       string    `json:"nominee,omitempty"`
	NomineeStatus string    `json:"nominee_status"`
	KeptWhere     string    `json:"kept_where,omitempty"`
	Contact       string    `json:"contact,omitempty"`
	Notes         string    `json:"notes,omitempty"`
	Found         bool      `json:"found"` // found from the household's records, not added by hand
	UpdatedBy     string    `json:"updated_by,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// SyncEmergency lists what the household's records already show: every registry account (bank,
// card, demat, loan), every insurance policy and FD among the deadlines, and every insurer on a
// claim. One row per source; what members wrote on it is kept. Returns rows added or changed.
func SyncEmergency(ctx context.Context, q db.Q, hh int64) (int, error) {
	n := 0
	run := func(sql string, args ...any) error {
		tag, err := q.Exec(ctx, sql, args...)
		n += int(tag.RowsAffected())
		return err
	}
	// Accounts and cards in the registry. A closed or "not ours" account is hidden.
	if err := run(`INSERT INTO emergency_item (household_id, kind, title, institution, ref_hint, holder_member_id, source_ref, hidden)
		SELECT r.household_id,
		  CASE r.kind WHEN 'card' THEN 'card' WHEN 'demat' THEN 'investment' WHEN 'loan' THEN 'loan' ELSE 'account' END,
		  left(COALESCE(NULLIF(r.nickname, ''), NULLIF(r.institution, ''), 'Account') || ' ' ||
		    CASE r.kind WHEN 'bank' THEN 'bank account' WHEN 'card' THEN 'card' WHEN 'demat' THEN 'demat / broking account'
		      WHEN 'loan' THEN 'loan' ELSE 'account' END, 120),
		  r.institution, r.last4, r.legal_owner_member_id, 'registry:' || r.id, r.archived_at IS NOT NULL
		FROM account_registry r WHERE r.household_id = $1 AND r.kind IN ('bank','card','demat','loan','other')
		ON CONFLICT (household_id, source_ref) DO UPDATE SET hidden = (EXCLUDED.hidden OR (emergency_item.hidden AND emergency_item.updated_by IS NOT NULL)), ref_hint = EXCLUDED.ref_hint,
		  institution = EXCLUDED.institution, holder_member_id = EXCLUDED.holder_member_id, updated_at = now()
		WHERE (emergency_item.hidden, emergency_item.ref_hint, emergency_item.institution, emergency_item.holder_member_id)
		  IS DISTINCT FROM (EXCLUDED.hidden, EXCLUDED.ref_hint, EXCLUDED.institution, EXCLUDED.holder_member_id)`, hh); err != nil {
		return n, err
	}
	// Insurance policies and FDs the household tracks as deadlines.
	if err := run(`INSERT INTO emergency_item (household_id, kind, title, holder_member_id, source_ref, hidden)
		SELECT d.household_id, CASE WHEN d.kind = 'fd_maturity' THEN 'investment' ELSE 'policy' END, left(d.title, 120),
		  d.responsible_member_id, 'deadline:' || d.id, d.status = 'cancelled'
		FROM family_deadline d WHERE d.household_id = $1 AND d.kind IN ('insurance_renewal','insurance_premium','vehicle_insurance','fd_maturity')
		ON CONFLICT (household_id, source_ref) DO UPDATE SET hidden = EXCLUDED.hidden, updated_at = now()
		WHERE emergency_item.hidden IS DISTINCT FROM EXCLUDED.hidden AND NOT (emergency_item.hidden AND emergency_item.updated_by IS NOT NULL)`, hh); err != nil {
		return n, err
	}
	// Health insurers seen on claims, unless a policy already names them.
	if err := run(`INSERT INTO emergency_item (household_id, kind, title, institution, holder_member_id, source_ref)
		SELECT DISTINCT ON (c.insurer) c.household_id, 'policy', left('Health insurance, ' || c.insurer, 120), c.insurer, c.member_id,
		  'insurer:' || lower(c.insurer)
		FROM medical_claim c WHERE c.household_id = $1 AND c.insurer <> ''
		  AND NOT EXISTS (SELECT 1 FROM emergency_item e WHERE e.household_id = c.household_id AND e.kind = 'policy'
		    AND position(lower(split_part(c.insurer, ' ', 1)) in lower(e.title || ' ' || e.institution)) > 0)
		ORDER BY c.insurer, c.id
		ON CONFLICT (household_id, source_ref) DO NOTHING`, hh); err != nil {
		return n, err
	}
	return n, nil
}

const itemSelect = `SELECT e.id, e.kind, e.title, e.institution, COALESCE(e.ref_hint, ''), e.holder_member_id, COALESCE(h.display_name, ''),
	e.nominee, e.nominee_status, e.kept_where, e.contact, e.notes, e.source_ref IS NOT NULL, COALESCE(u.display_name, ''), e.updated_at
	FROM emergency_item e LEFT JOIN member h ON h.id = e.holder_member_id LEFT JOIN member u ON u.id = e.updated_by`

func scanItems(rows pgx.Rows) ([]Item, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Item, error) {
		var i Item
		return i, r.Scan(&i.ID, &i.Kind, &i.Title, &i.Institution, &i.RefHint, &i.HolderID, &i.Holder, &i.Nominee, &i.NomineeStatus,
			&i.KeptWhere, &i.Contact, &i.Notes, &i.Found, &i.UpdatedBy, &i.UpdatedAt)
	})
}

// Items is the household's emergency list (hidden rows left out), kinds in ItemKinds order.
func Items(ctx context.Context, q db.Q, hh int64) ([]Item, error) {
	rows, err := q.Query(ctx, itemSelect+` WHERE e.household_id = $1 AND NOT e.hidden
		ORDER BY array_position($2::text[], e.kind), h.display_name NULLS LAST, e.title, e.id`, hh, ItemKinds)
	if err != nil {
		return nil, err
	}
	return scanItems(rows)
}

// GetItem reads one row.
func GetItem(ctx context.Context, q db.Q, hh, id int64) (Item, error) {
	rows, err := q.Query(ctx, itemSelect+` WHERE e.household_id = $1 AND e.id = $2`, hh, id)
	if err != nil {
		return Item{}, err
	}
	list, err := scanItems(rows)
	if err != nil {
		return Item{}, err
	}
	if len(list) == 0 {
		return Item{}, ErrNotFound
	}
	return list[0], nil
}

// ItemInput adds or changes an item: nil fields are left as they are.
type ItemInput struct {
	Kind          *string `json:"kind"`
	Title         *string `json:"title"`
	Institution   *string `json:"institution"`
	RefHint       *string `json:"ref_hint"`
	HolderID      *int64  `json:"holder_member_id"`
	Nominee       *string `json:"nominee"`
	NomineeStatus *string `json:"nominee_status"`
	KeptWhere     *string `json:"kept_where"`
	Contact       *string `json:"contact"`
	Notes         *string `json:"notes"`
}

var refHintRe = regexp.MustCompile(`^[0-9A-Za-z]{1,6}$`)

func (in *ItemInput) check() error {
	if in.Kind != nil && !contains(ItemKinds, *in.Kind) {
		return errors.New("kind must be one of " + strings.Join(ItemKinds, ", "))
	}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" || len(t) > 120 {
			return errors.New("title: 1 to 120 characters")
		}
		in.Title = &t
	}
	if in.RefHint != nil {
		h := strings.TrimSpace(*in.RefHint)
		if len(h) > 4 && strings.Trim(h, "0123456789") == "" {
			h = h[len(h)-4:] // only the last 4 digits are kept, never a full number
		}
		if h != "" && !refHintRe.MatchString(h) {
			return errors.New("ref_hint: the last few letters or digits only")
		}
		in.RefHint = &h
	}
	if in.NomineeStatus != nil && !contains([]string{"unknown", "set", "none", "not_sure"}, *in.NomineeStatus) {
		return errors.New("nominee_status: unknown, set, none or not_sure")
	}
	for _, s := range []*string{in.Institution, in.Nominee, in.KeptWhere, in.Contact} {
		if s != nil && len(*s) > 300 {
			return errors.New("each field: at most 300 characters")
		}
	}
	if in.Notes != nil && len(*in.Notes) > 1000 {
		return errors.New("notes: at most 1000 characters")
	}
	if in.Nominee != nil && strings.TrimSpace(*in.Nominee) != "" && in.NomineeStatus == nil {
		set := "set"
		in.NomineeStatus = &set
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// AddItem adds an item by hand.
func AddItem(ctx context.Context, q db.Q, hh, by int64, in ItemInput) (Item, error) {
	if in.Kind == nil || in.Title == nil {
		return Item{}, errors.Join(ErrInvalid, errors.New("kind and title are needed"))
	}
	if err := in.check(); err != nil {
		return Item{}, errors.Join(ErrInvalid, err)
	}
	if err := holderOK(ctx, q, hh, in.HolderID); err != nil {
		return Item{}, err
	}
	var id int64
	if err := q.QueryRow(ctx, `INSERT INTO emergency_item (household_id, kind, title, updated_by) VALUES ($1, $2, $3, $4) RETURNING id`,
		hh, *in.Kind, *in.Title, by).Scan(&id); err != nil {
		return Item{}, err
	}
	return UpdateItem(ctx, q, hh, by, id, in)
}

func holderOK(ctx context.Context, q db.Q, hh int64, holder *int64) error {
	if holder == nil {
		return nil
	}
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE household_id = $1 AND id = $2)`, hh, *holder).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.Join(ErrInvalid, errors.New("holder is not in the household"))
	}
	return nil
}

// UpdateItem changes what is given. Anyone in the household may.
func UpdateItem(ctx context.Context, q db.Q, hh, by, id int64, in ItemInput) (Item, error) {
	if err := in.check(); err != nil {
		return Item{}, errors.Join(ErrInvalid, err)
	}
	if err := holderOK(ctx, q, hh, in.HolderID); err != nil {
		return Item{}, err
	}
	tag, err := q.Exec(ctx, `UPDATE emergency_item SET kind = COALESCE($3, kind), title = COALESCE($4, title),
		institution = COALESCE($5, institution), ref_hint = CASE WHEN $6::text IS NULL THEN ref_hint ELSE NULLIF($6, '') END,
		holder_member_id = COALESCE($7, holder_member_id), nominee = COALESCE($8, nominee), nominee_status = COALESCE($9, nominee_status),
		kept_where = COALESCE($10, kept_where), contact = COALESCE($11, contact), notes = COALESCE($12, notes),
		updated_by = $13, updated_at = now() WHERE household_id = $1 AND id = $2 AND NOT hidden`,
		hh, id, in.Kind, in.Title, trim(in.Institution), in.RefHint, in.HolderID, trim(in.Nominee), in.NomineeStatus,
		trim(in.KeptWhere), trim(in.Contact), trim(in.Notes), by)
	if err != nil {
		return Item{}, err
	}
	if tag.RowsAffected() == 0 {
		return Item{}, ErrNotFound
	}
	return GetItem(ctx, q, hh, id)
}

func trim(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	return &t
}

// RemoveItem deletes an item added by hand, and hides a found one (so it isn't found again).
func RemoveItem(ctx context.Context, q db.Q, hh, by, id int64) error {
	tag, err := q.Exec(ctx, `DELETE FROM emergency_item WHERE household_id = $1 AND id = $2 AND source_ref IS NULL`, hh, id)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	tag, err = q.Exec(ctx, `UPDATE emergency_item SET hidden = true, updated_by = $3, updated_at = now()
		WHERE household_id = $1 AND id = $2`, hh, id, by)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrNotFound
	}
	return err
}
