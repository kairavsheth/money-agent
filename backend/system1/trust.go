package system1

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
)

// Stage C: a slot is filled without asking once System 1's sure answers for it have been right.
const (
	// TrustWindow: the latest sure answers per slot that are checked.
	TrustWindow = 60
	// TrustMin sure answers must have been checked, and TrustRight of them right.
	TrustMin   = 30
	TrustRight = 0.95
)

// outcome is what the filing trigger stores on a decision.
type outcome struct {
	CategoryName string   `json:"category_name"`
	SpentFor     *string  `json:"spent_for"`
	ForMember    *int64   `json:"spent_for_member_id"`
	GroupID      *int64   `json:"split_group_id"`
	SplitWith    []string `json:"split_with"`
	ContextID    *int64   `json:"context_id"`
	Direction    string   `json:"direction"`
}

// fills is what the member filed, as chips name it.
func (o outcome) fills(member int64) home.Fills {
	f := home.Fills{home.SlotCategory: o.CategoryName}
	if o.Direction == "credit" {
		return f
	}
	f[home.SlotFor] = "me"
	if o.SpentFor != nil {
		switch *o.SpentFor {
		case "family", "shared":
			f[home.SlotFor] = *o.SpentFor
		case "member":
			if o.ForMember != nil && *o.ForMember != member {
				f[home.SlotFor] = "member:" + strconv.FormatInt(*o.ForMember, 10)
			}
		}
	}
	var keys []string
	if o.GroupID != nil {
		keys = append(keys, fmt.Sprintf("group:%d", *o.GroupID))
	}
	for _, n := range o.SplitWith {
		keys = append(keys, "person:"+n)
	}
	f[home.SlotSplit] = strings.Join(keys, "|")
	f[home.SlotContext] = ""
	if o.ContextID != nil {
		f[home.SlotContext] = strconv.FormatInt(*o.ContextID, 10)
	}
	return f
}

// Tally is one slot's record: sure answers checked and how many were right.
type Tally struct{ N, Right int }

// Trusted: enough sure answers, and nearly all of them right.
func (t Tally) Trusted() bool {
	return t.N >= TrustMin && float64(t.Right) >= TrustRight*float64(t.N)
}

// tally checks the decisions (newest first) slot by slot: each sure slot answer against what was filed.
func tally(ds []checked) map[string]Tally {
	out := map[string]Tally{}
	for _, d := range ds {
		filed := d.out.fills(d.member)
		for slot, a := range home.SlotMarginals(d.pay) {
			if a.P < home.S1Auto {
				continue
			}
			want, asked := filed[slot]
			if !asked {
				continue
			}
			t := out[slot]
			if t.N >= TrustWindow {
				continue
			}
			t.N++
			if a.Value == want {
				t.Right++
			}
			out[slot] = t
		}
	}
	return out
}

type checked struct {
	member int64
	pay    home.S1Payment
	out    outcome
}

// UpdateTrust re-counts the household's sure answers against what was filed and stores the tallies.
func (e *Engine) UpdateTrust(ctx context.Context, hh int64) (map[string]Tally, error) {
	rows, err := e.Sys.Query(ctx, `SELECT COALESCE(member_id, 0), candidates, result, outcome FROM s1_decision
		WHERE household_id = $1 AND model IS NOT NULL AND outcome IS NOT NULL AND outcome ? 'category_name'
		ORDER BY outcome_at DESC, id DESC LIMIT 1000`, hh)
	if err != nil {
		return nil, err
	}
	var ds []checked
	for rows.Next() {
		var c candidates
		var r map[string]map[string]float64
		var cb, rb, ob []byte
		var d checked
		if err := rows.Scan(&d.member, &cb, &rb, &ob); err != nil {
			rows.Close()
			return nil, err
		}
		if json.Unmarshal(cb, &c) != nil || json.Unmarshal(rb, &r) != nil || json.Unmarshal(ob, &d.out) != nil {
			continue
		}
		d.pay = toPayment(c, r)
		ds = append(ds, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	t := tally(ds)
	now := e.now()
	slots := make([]string, 0, len(t))
	for s := range t {
		slots = append(slots, s)
	}
	sort.Strings(slots)
	for _, s := range slots {
		if _, err := e.Sys.Exec(ctx, `INSERT INTO s1_trust (household_id, slot, n, right_n, computed_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (household_id, slot) DO UPDATE SET n = EXCLUDED.n, right_n = EXCLUDED.right_n, computed_at = EXCLUDED.computed_at`,
			hh, s, t[s].N, t[s].Right, now); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// LoadTrust: the slots System 1 may fill without asking in this household.
func LoadTrust(ctx context.Context, q db.Q, hh int64) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT slot, n, right_n FROM s1_trust WHERE household_id = $1`, hh)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		var t Tally
		if err := rows.Scan(&s, &t.N, &t.Right); err != nil {
			return nil, err
		}
		if t.Trusted() {
			out[s] = true
		}
	}
	return out, rows.Err()
}
