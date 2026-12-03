// Package floats keeps cash floats (spec, Family features): cash one member hands another ("gave
// Mom ₹5,000 cash"). The cash moves in the ledger from the giver's wallet (or a named account) to a
// per-holder float account, Assets:Cash:Float:<holder>, registered as a cash account the holder
// owns. The holder's dictated cash spends are ordinary proposals paid from that account, so they
// draw the float down through the normal gate, nudge and attribution path.
//
// A float's balance is the ledger's. When what is left (after spends still waiting for an answer)
// falls under 10% of what was given, or below zero, the givers get a float_low inbox item. Closing
// a float returns the remainder to the giver, writes it off with a note, or (when the holder spent
// more than they were given) books the shortfall from the holder's own wallet.
//
// Everything here runs on the owner role: a float moves money between two members' accounts.
package floats

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

var IST = time.FixedZone("IST", 5*3600+1800)

var (
	ErrNotFound = errors.New("float not found")
	ErrInvalid  = errors.New("invalid float request")
)

// LowShare: a float is low when less than this share (percent) of what was given is left.
const LowShare = 10

// Float is one float with its live balance.
type Float struct {
	ID             int64   `json:"id"`
	GiverMemberID  int64   `json:"giver_member_id"`
	HolderMemberID int64   `json:"holder_member_id"`
	RegistryID     int64   `json:"account_id"`
	AmountPaise    int64   `json:"amount_paise"`  // given, top-ups included
	BalancePaise   int64   `json:"balance_paise"` // in the float account now (posted spends only)
	DrawnPaise     int64   `json:"drawn_paise"`   // posted spends
	PendingPaise   int64   `json:"pending_paise"` // dictated spends still waiting for an answer
	LeftPaise      int64   `json:"left_paise"`    // balance less pending
	Low            bool    `json:"low"`
	OpenedOn       string  `json:"opened_on"`
	Status         string  `json:"status"`
	ClosedOn       *string `json:"closed_on,omitempty"`
	CloseAction    *string `json:"close_action,omitempty"`
	CloseNote      *string `json:"close_note,omitempty"`
	Givers         []int64 `json:"givers"`

	accountID, opening int64
}

func memberName(ctx context.Context, q db.Q, hh, member int64) (string, error) {
	var name string
	err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: member %d is not in this household", ErrInvalid, member)
	}
	return name, err
}

// ensureCashRegistry returns the registry account (kind cash, owned by member) behind a ledger
// account name, creating both when needed.
func ensureCashRegistry(ctx context.Context, q db.Q, hh, member int64, name, institution, spendDefault string) (int64, error) {
	accID, err := ledger.EnsureAccount(ctx, q, hh, name, "asset", nil)
	if err != nil {
		return 0, err
	}
	var id int64
	err = q.QueryRow(ctx, `SELECT id FROM account_registry WHERE account_id = $1`, accID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	err = q.QueryRow(ctx, `INSERT INTO account_registry (household_id, account_id, kind, institution, legal_owner_member_id,
		purpose, spend_default, visibility) VALUES ($1, $2, 'cash', $3, $4, 'personal', $5, 'private') RETURNING id`,
		hh, accID, institution, member, spendDefault).Scan(&id)
	return id, err
}

// Wallet is the member's own cash: the cash registry account they own (Assets:Cash:<name>), created
// on first use.
func Wallet(ctx context.Context, q db.Q, hh, member int64) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT r.id FROM account_registry r JOIN account a ON a.id = r.account_id
		WHERE r.household_id = $1 AND r.kind = 'cash' AND r.legal_owner_member_id = $2 AND a.name NOT LIKE 'Assets:Cash:Float:%'
		ORDER BY r.id LIMIT 1`, hh, member).Scan(&id)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	name, err := memberName(ctx, q, hh, member)
	if err != nil {
		return 0, err
	}
	return ensureCashRegistry(ctx, q, hh, member, "Assets:Cash:"+ledger.Component(name), "Cash", "owner")
}

// floatAccount is the holder's float registry account (Assets:Cash:Float:<name>), created on first use.
func floatAccount(ctx context.Context, q db.Q, hh, holder int64) (int64, error) {
	name, err := memberName(ctx, q, hh, holder)
	if err != nil {
		return 0, err
	}
	// Float cash is household cash in the holder's hands: spends default to the family.
	return ensureCashRegistry(ctx, q, hh, holder, "Assets:Cash:Float:"+ledger.Component(name), "Cash float", "family")
}

const cols = `f.id, f.giver_member_id, f.holder_member_id, f.registry_id, f.amount_paise, f.opening_balance_paise,
	to_char(f.opened_on, 'YYYY-MM-DD'), f.status, to_char(f.closed_on, 'YYYY-MM-DD'), f.close_action, f.close_note, r.account_id`

func scan(row pgx.Row) (Float, error) {
	var f Float
	err := row.Scan(&f.ID, &f.GiverMemberID, &f.HolderMemberID, &f.RegistryID, &f.AmountPaise, &f.opening,
		&f.OpenedOn, &f.Status, &f.ClosedOn, &f.CloseAction, &f.CloseNote, &f.accountID)
	return f, err
}

// fill computes the live balance, what was drawn and what is waiting, and the givers.
func fill(ctx context.Context, q db.Q, f *Float) error {
	bal, err := ledger.Balance(ctx, q, f.accountID, time.Time{})
	if err != nil {
		return err
	}
	if f.Status == "closed" {
		// After a close the account is back where it started; what was drawn is the close's record.
		var drawn int64
		if err := q.QueryRow(ctx, `SELECT drawn_paise FROM cash_float WHERE id = $1`, f.ID).Scan(&drawn); err != nil {
			return err
		}
		f.DrawnPaise, f.BalancePaise = drawn, f.AmountPaise-drawn
	} else {
		f.BalancePaise = bal - f.opening
		f.DrawnPaise = f.AmountPaise - f.BalancePaise
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount_paise), 0)::bigint FROM txn_proposal
			WHERE registry_id = $1 AND status = 'pending' AND entry_id IS NULL AND direction = 'debit'`, f.RegistryID).Scan(&f.PendingPaise); err != nil {
			return err
		}
	}
	f.LeftPaise = f.BalancePaise - f.PendingPaise
	f.Low = f.Status == "open" && (f.LeftPaise < 0 || f.LeftPaise*100 < f.AmountPaise*LowShare)
	rows, err := q.Query(ctx, `SELECT DISTINCT giver_member_id FROM cash_float_funding WHERE float_id = $1 ORDER BY 1`, f.ID)
	if err != nil {
		return err
	}
	f.Givers, err = pgx.CollectRows(rows, pgx.RowTo[int64])
	return err
}

// Get reads one float of the household.
func Get(ctx context.Context, q db.Q, hh, id int64) (Float, error) {
	f, err := scan(q.QueryRow(ctx, `SELECT `+cols+` FROM cash_float f JOIN account_registry r ON r.id = f.registry_id
		WHERE f.id = $1 AND f.household_id = $2`, id, hh))
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	if err != nil {
		return f, err
	}
	return f, fill(ctx, q, &f)
}

// OpenFor returns the holder's open float, nil when there is none.
func OpenFor(ctx context.Context, q db.Q, hh, holder int64) (*Float, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM cash_float WHERE household_id = $1 AND holder_member_id = $2 AND status = 'open'`,
		hh, holder).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := Get(ctx, q, hh, id)
	return &f, err
}

// List returns the floats a member holds or funded, open first.
func List(ctx context.Context, q db.Q, hh, member int64) ([]Float, error) {
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM cash_float f JOIN account_registry r ON r.id = f.registry_id
		WHERE f.household_id = $1 AND ($2 IN (f.holder_member_id, f.giver_member_id)
		  OR EXISTS (SELECT 1 FROM cash_float_funding x WHERE x.float_id = f.id AND x.giver_member_id = $2))
		ORDER BY f.status = 'open' DESC, f.opened_on DESC, f.id DESC LIMIT 100`, hh, member)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Float, error) { return scan(r) })
	if err != nil {
		return nil, err
	}
	for i := range list {
		if err := fill(ctx, q, &list[i]); err != nil {
			return nil, err
		}
	}
	if list == nil {
		list = []Float{}
	}
	return list, nil
}

// Funding is one hand-over of cash.
type Funding struct {
	HouseholdID, Giver, Holder int64
	AmountPaise                int64
	// SourceRegistryID is where the cash came from; nil: the giver's wallet. It must be an account
	// the giver owns, manages or uses.
	SourceRegistryID *int64
	On               time.Time
	DictationID      *int64
}

// Give moves cash from the giver to the holder's float: a top-up of the holder's open float, else a
// new float. It returns the float and whether it was new.
func Give(ctx context.Context, q db.Q, g Funding) (Float, bool, error) {
	if g.AmountPaise <= 0 {
		return Float{}, false, fmt.Errorf("%w: amount must be positive", ErrInvalid)
	}
	if g.Giver == g.Holder {
		return Float{}, false, fmt.Errorf("%w: a member can't give a float to themselves", ErrInvalid)
	}
	giverName, err := memberName(ctx, q, g.HouseholdID, g.Giver)
	if err != nil {
		return Float{}, false, err
	}
	holderName, err := memberName(ctx, q, g.HouseholdID, g.Holder)
	if err != nil {
		return Float{}, false, err
	}
	src := g.SourceRegistryID
	if src == nil {
		w, err := Wallet(ctx, q, g.HouseholdID, g.Giver)
		if err != nil {
			return Float{}, false, err
		}
		src = &w
	} else {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account_registry r WHERE r.id = $1 AND r.household_id = $2
			AND (r.legal_owner_member_id = $3 OR EXISTS (SELECT 1 FROM account_access a WHERE a.registry_id = r.id
			AND a.member_id = $3 AND a.role IN ('manager','user'))))`, *src, g.HouseholdID, g.Giver).Scan(&ok); err != nil {
			return Float{}, false, err
		}
		if !ok {
			return Float{}, false, fmt.Errorf("%w: account %d isn't the giver's", ErrInvalid, *src)
		}
	}
	reg, err := floatAccount(ctx, q, g.HouseholdID, g.Holder)
	if err != nil {
		return Float{}, false, err
	}
	var srcAcc, floatAcc int64
	if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, *src).Scan(&srcAcc); err != nil {
		return Float{}, false, err
	}
	if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, reg).Scan(&floatAcc); err != nil {
		return Float{}, false, err
	}
	if srcAcc == floatAcc {
		return Float{}, false, fmt.Errorf("%w: the float can't fund itself", ErrInvalid)
	}
	on := g.On.In(IST)
	day := time.Date(on.Year(), on.Month(), on.Day(), 0, 0, 0, 0, time.UTC)
	before, err := ledger.Balance(ctx, q, floatAcc, time.Time{})
	if err != nil {
		return Float{}, false, err
	}
	entry, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: g.HouseholdID, Date: day, CreatedBy: "user",
		Narration: fmt.Sprintf("Cash float: %s gave %s %s", giverName, holderName, splitwise.Rupees(g.AmountPaise)),
		Postings:  []ledger.Posting{{AccountID: srcAcc, Paise: -g.AmountPaise}, {AccountID: floatAcc, Paise: g.AmountPaise}}})
	if err != nil {
		return Float{}, false, err
	}
	open, err := OpenFor(ctx, q, g.HouseholdID, g.Holder)
	if err != nil {
		return Float{}, false, err
	}
	var id int64
	created := open == nil
	if open != nil {
		id = open.ID
		if _, err := q.Exec(ctx, `UPDATE cash_float SET amount_paise = amount_paise + $2, low_alerted_at = NULL WHERE id = $1`,
			id, g.AmountPaise); err != nil {
			return Float{}, false, err
		}
		// Topped up: a low warning no longer holds.
		if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND kind = 'float_low' AND status = 'open' AND payload->>'float_id' = $2`,
			g.HouseholdID, fmt.Sprint(id)); err != nil {
			return Float{}, false, err
		}
	} else if err := q.QueryRow(ctx, `INSERT INTO cash_float (household_id, giver_member_id, holder_member_id, registry_id,
		amount_paise, opening_balance_paise, opened_on) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
		g.HouseholdID, g.Giver, g.Holder, reg, g.AmountPaise, before, day).Scan(&id); err != nil {
		return Float{}, false, err
	}
	// The giver may see the float account (a viewer: not a spender, so the holder stays its sole user).
	if _, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role) VALUES ($1, $2, 'viewer')
		ON CONFLICT DO NOTHING`, reg, g.Giver); err != nil {
		return Float{}, false, err
	}
	if _, err := q.Exec(ctx, `UPDATE account_registry SET visibility = 'members' WHERE id = $1 AND visibility = 'private'`, reg); err != nil {
		return Float{}, false, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO cash_float_funding (float_id, household_id, giver_member_id, holder_member_id,
		source_registry_id, amount_paise, entry_id, dictation_id, funded_on) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		id, g.HouseholdID, g.Giver, g.Holder, *src, g.AmountPaise, entry, g.DictationID, day); err != nil {
		return Float{}, false, err
	}
	f, err := Get(ctx, q, g.HouseholdID, id)
	return f, created, err
}

// Close actions.
const (
	Return   = "return"    // the remainder goes back to whoever opened it
	WriteOff = "write_off" // the remainder was spent on things nobody recorded
)

// Close closes a float. Only its holder or a giver may. A positive remainder is returned to the
// opener's source account or written off to Expenses:Cash:Unrecorded; a negative one (the holder
// spent more than given) is booked from the holder's own wallet. The note is required for a
// write-off.
func Close(ctx context.Context, q db.Q, hh, member, id int64, action, note string, now time.Time) (Float, error) {
	f, err := Get(ctx, q, hh, id)
	if err != nil {
		return f, err
	}
	if member != f.HolderMemberID && member != f.GiverMemberID {
		isGiver := false
		for _, g := range f.Givers {
			isGiver = isGiver || g == member
		}
		if !isGiver {
			return f, ErrNotFound
		}
	}
	if f.Status != "open" {
		return f, fmt.Errorf("%w: the float is already closed", ErrInvalid)
	}
	if action != Return && action != WriteOff {
		return f, fmt.Errorf("%w: action must be return or write_off", ErrInvalid)
	}
	if action == WriteOff && note == "" {
		return f, fmt.Errorf("%w: a write-off needs a note", ErrInvalid)
	}
	if f.PendingPaise > 0 {
		return f, fmt.Errorf("%w: answer the float's %s of pending spends first", ErrInvalid, splitwise.Rupees(f.PendingPaise))
	}
	l := now.In(IST)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	rem := f.BalancePaise
	closeAction := "settled"
	var entry *int64
	if rem != 0 {
		var other int64
		narr := "Cash float closed"
		switch {
		case rem < 0:
			// Spent more than given: the extra came from the holder's own cash.
			w, err := Wallet(ctx, q, hh, f.HolderMemberID)
			if err != nil {
				return f, err
			}
			if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, w).Scan(&other); err != nil {
				return f, err
			}
			narr += ": overspend from the holder's own cash"
		case action == Return:
			var src int64
			if err := q.QueryRow(ctx, `SELECT r.account_id FROM cash_float_funding x JOIN account_registry r ON r.id = x.source_registry_id
				WHERE x.float_id = $1 ORDER BY x.id LIMIT 1`, f.ID).Scan(&src); err != nil {
				return f, err
			}
			other, closeAction = src, "returned"
			narr += ": remainder returned"
		default:
			if other, err = ledger.EnsureAccount(ctx, q, hh, "Expenses:Cash:Unrecorded", "expense", nil); err != nil {
				return f, err
			}
			closeAction = "written_off"
			narr += ": remainder written off"
		}
		if note != "" {
			narr += " — " + note
		}
		id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: day, Narration: narr, CreatedBy: "user",
			Postings: []ledger.Posting{{AccountID: f.accountID, Paise: -rem}, {AccountID: other, Paise: rem}}})
		if err != nil {
			return f, err
		}
		entry = &id
	}
	var notePtr *string
	if note != "" {
		notePtr = &note
	}
	if _, err := q.Exec(ctx, `UPDATE cash_float SET status = 'closed', closed_on = $2, close_action = $3, close_note = $4,
		close_entry_id = $5, drawn_paise = $6 WHERE id = $1`, id, day, closeAction, notePtr, entry, f.DrawnPaise); err != nil {
		return f, err
	}
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'float_low' AND status = 'open' AND payload->>'float_id' = $2`, hh, fmt.Sprint(id)); err != nil {
		return f, err
	}
	return Get(ctx, q, hh, id)
}

// CheckLow refreshes every open float's drawn amount and opens a float_low item for each giver of a
// float that is low (one per float per funding level: a top-up re-arms it). It returns how many
// items it opened.
func CheckLow(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT id FROM cash_float WHERE household_id = $1 AND status = 'open' ORDER BY id`, hh)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		f, err := Get(ctx, q, hh, id)
		if err != nil {
			return n, err
		}
		if _, err := q.Exec(ctx, `UPDATE cash_float SET drawn_paise = $2 WHERE id = $1`, id, f.DrawnPaise); err != nil {
			return n, err
		}
		if !f.Low {
			continue
		}
		holder, err := memberName(ctx, q, hh, f.HolderMemberID)
		if err != nil {
			return n, err
		}
		title := fmt.Sprintf("%s's cash float is low: %s left of %s", holder, splitwise.Rupees(f.LeftPaise), splitwise.Rupees(f.AmountPaise))
		if f.LeftPaise < 0 {
			title = fmt.Sprintf("%s has spent %s more than the cash float", holder, splitwise.Rupees(-f.LeftPaise))
		}
		for _, g := range f.Givers {
			g := g
			ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &g, Kind: "float_low",
				DedupeKey: fmt.Sprintf("float_low:%d:%d:%d", f.ID, f.AmountPaise, g), Title: title,
				Payload: map[string]any{"float_id": fmt.Sprint(f.ID), "holder_member_id": f.HolderMemberID,
					"amount_paise": f.AmountPaise, "left_paise": f.LeftPaise, "drawn_paise": f.DrawnPaise}})
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
		if _, err := q.Exec(ctx, `UPDATE cash_float SET low_alerted_at = COALESCE(low_alerted_at, $2) WHERE id = $1`, id, now); err != nil {
			return n, err
		}
	}
	return n, nil
}
