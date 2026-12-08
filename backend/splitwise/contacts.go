package splitwise

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
)

// The member's Splitwise groups and friends, kept so a payment marked split can ask "Split with
// who?" with them as one-tap answers. Read from Splitwise at most every ContactsEvery; a failure
// only leaves the old list.

// Group is a Splitwise group as get_groups returns it. With SimplifyByDefault on, Splitwise nets
// debts across the group, so who owes whom inside it no longer follows the expenses one by one;
// each member's balance in the group stays the same either way.
type Group struct {
	ID                int64         `json:"id"`
	Name              string        `json:"name"`
	UpdatedAt         time.Time     `json:"updated_at"`
	SimplifyByDefault bool          `json:"simplify_by_default"`
	Members           []GroupMember `json:"members"`
}

// GroupMember is a group member with their balance in the group (positive: they are owed).
type GroupMember struct {
	User
	Balance []Amount `json:"balance"`
}

// Amount is one currency's balance.
type Amount struct {
	CurrencyCode string `json:"currency_code"`
	Amount       string `json:"amount"`
}

// GroupLister is an API that can list the member's groups.
type GroupLister interface {
	Groups(ctx context.Context) ([]Group, error)
}

var (
	_ GroupLister = (*Client)(nil)
	_ GroupLister = (*MCP)(nil)
	_ GroupLister = (*ComposioAPI)(nil)
)

// ContactsEvery is how often groups and friends are read again.
const ContactsEvery = 6 * time.Hour

// Contact is one group or friend offered on the split question.
type Contact struct {
	Kind   string   `json:"kind"` // group | friend
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	People []string `json:"people,omitempty"` // a group's other members
	// PeopleIDs: their Splitwise ids, in the same order (empty until the next refresh).
	PeopleIDs []int64 `json:"-"`
}

// RefreshContacts reads the member's groups and friends again when the last read is older than
// ContactsEvery. It returns how many were kept, or 0 when it wasn't due.
func RefreshContacts(ctx context.Context, sys *pgxpool.Pool, c Connection, api API, now time.Time) (int, error) {
	var last *time.Time
	if err := sys.QueryRow(ctx, `SELECT max(updated_at) FROM splitwise_contact WHERE member_id = $1`, c.MemberID).Scan(&last); err != nil {
		return 0, err
	}
	if last != nil && now.Sub(*last) < ContactsEvery {
		return 0, nil
	}
	var list []Contact
	var active = map[int64]time.Time{}
	friends, ferr := api.Friends(ctx)
	for _, f := range friends {
		name := strings.TrimSpace(User{FirstName: f.FirstName, LastName: f.LastName}.Name())
		if f.ID != 0 && name != "" {
			list = append(list, Contact{Kind: "friend", ID: f.ID, Name: name})
		}
	}
	var gerr error
	if gl, ok := api.(GroupLister); ok {
		var groups []Group
		groups, gerr = gl.Groups(ctx)
		for _, g := range groups {
			if g.ID == 0 || strings.TrimSpace(g.Name) == "" { // 0 is "Non-group expenses"
				continue
			}
			var people []string
			var ids []int64
			for _, m := range g.Members {
				if m.ID != c.SplitwiseUserID && m.FirstName != "" {
					people = append(people, m.FirstName)
					ids = append(ids, m.ID)
				}
			}
			list = append(list, Contact{Kind: "group", ID: g.ID, Name: strings.TrimSpace(g.Name), People: people, PeopleIDs: ids})
			active[g.ID] = g.UpdatedAt
		}
	}
	if ferr != nil && gerr != nil {
		return 0, fmt.Errorf("splitwise friends: %v; groups: %v", ferr, gerr)
	}
	err := db.InTx(ctx, sys, func(tx pgx.Tx) error {
		kinds := []string{}
		if ferr == nil {
			kinds = append(kinds, "friend")
		}
		if gerr == nil {
			kinds = append(kinds, "group")
		}
		if _, err := tx.Exec(ctx, `DELETE FROM splitwise_contact WHERE member_id = $1 AND kind = ANY($2)`, c.MemberID, kinds); err != nil {
			return err
		}
		for _, k := range list {
			var at *time.Time
			if t, ok := active[k.ID]; ok && k.Kind == "group" && !t.IsZero() {
				at = &t
			}
			people := k.People
			if people == nil {
				people = []string{}
			}
			ids := k.PeopleIDs
			if ids == nil || len(ids) != len(people) {
				ids = []int64{}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO splitwise_contact (member_id, household_id, kind, splitwise_id, name, people, people_ids, last_active, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (member_id, kind, splitwise_id) DO UPDATE
				SET name = EXCLUDED.name, people = EXCLUDED.people, people_ids = EXCLUDED.people_ids, last_active = EXCLUDED.last_active,
				  updated_at = EXCLUDED.updated_at`,
				c.MemberID, c.HouseholdID, k.Kind, k.ID, k.Name, people, ids, at, now); err != nil {
				return err
			}
		}
		return nil
	})
	return len(list), err
}

// Contacts lists the member's groups (most recently active first) and friends (by how often they
// share expenses with the member, then by name).
func Contacts(ctx context.Context, q db.Q, memberID int64) ([]Contact, error) {
	rows, err := q.Query(ctx, `SELECT k.kind, k.splitwise_id, k.name, k.people,
			(SELECT count(*) FROM splitwise_link l WHERE l.member_id = k.member_id AND k.kind = 'group' AND l.group_id = k.splitwise_id) AS uses,
			k.last_active
		FROM splitwise_contact k WHERE k.member_id = $1`, memberID)
	if err != nil {
		return nil, err
	}
	type row struct {
		Contact
		uses int64
		at   *time.Time
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.Kind, &r.ID, &r.Name, &r.People, &r.uses, &r.at); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.Kind != b.Kind {
			return a.Kind == "group"
		}
		if a.uses != b.uses {
			return a.uses > b.uses
		}
		if (a.at == nil) != (b.at == nil) {
			return a.at != nil
		}
		if a.at != nil && !a.at.Equal(*b.at) {
			return a.at.After(*b.at)
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	out := make([]Contact, len(all))
	for i, r := range all {
		out[i] = r.Contact
	}
	return out, nil
}
