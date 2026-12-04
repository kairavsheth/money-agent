package contexts

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Proposals look back this far: an older booking, Splitwise group or cluster is history, not a
// context to confirm.
const (
	LookbackDays = 30
	HomeDays     = 60 // home city = the most frequent city of the member's debits over this window
	MinAwayDays  = 2  // consecutive days of spending in another city that make a trip
)

// Proposed counts what one Propose run did.
type Proposed struct {
	FromBookings  int `json:"from_bookings"`
	FromSplitwise int `json:"from_splitwise"`
	FromLocation  int `json:"from_location"`
	Attached      int `json:"attached"` // bookings or groups added to a context that already covered them
}

// Propose looks for new contexts in bookings, Splitwise groups and out-of-city spending. q must be
// the owner role.
func Propose(ctx context.Context, q db.Q, hh int64, today time.Time) (Proposed, error) {
	var p Proposed
	if err := fromBookings(ctx, q, hh, today, &p); err != nil {
		return p, fmt.Errorf("bookings: %w", err)
	}
	if err := fromSplitwise(ctx, q, hh, today, &p); err != nil {
		return p, fmt.Errorf("splitwise groups: %w", err)
	}
	if err := fromLocation(ctx, q, hh, today, &p); err != nil {
		return p, fmt.Errorf("location: %w", err)
	}
	return p, nil
}

type bk struct {
	id, member   int64
	kind         string
	start        time.Time
	end          *time.Time
	origin, dest string
}

func (b bk) last() time.Time {
	if b.end != nil {
		return *b.end
	}
	return b.start
}

// Cluster groups bookings (sorted by start) whose dates overlap or touch into trips.
func cluster(bs []bk) [][]bk {
	sort.Slice(bs, func(i, j int) bool {
		if !bs[i].start.Equal(bs[j].start) {
			return bs[i].start.Before(bs[j].start)
		}
		return bs[i].id < bs[j].id
	})
	var out [][]bk
	var end time.Time
	for _, b := range bs {
		if len(out) > 0 && !b.start.After(end.AddDate(0, 0, 1)) {
			out[len(out)-1] = append(out[len(out)-1], b)
		} else {
			out = append(out, []bk{b})
			end = b.last()
		}
		if b.last().After(end) {
			end = b.last()
		}
	}
	return out
}

// tripOf works out a trip from its bookings: the home is where the first journey starts; places
// are every destination (a hotel's city) that isn't home; it ends at the last date any booking
// names, unless the only booking is a one-way journey (then it is open-ended).
func tripOf(bs []bk) (start time.Time, end *time.Time, places []string, members []int64) {
	start = bs[0].start
	home := ""
	for _, b := range bs {
		if b.kind != "hotel" && b.origin != "" {
			home = strings.ToLower(b.origin)
			break
		}
	}
	seenP, seenM := map[string]bool{}, map[int64]bool{}
	last := start
	open := len(bs) == 1 && bs[0].kind != "hotel" && bs[0].end == nil
	for _, b := range bs {
		if d := strings.ToLower(b.dest); d != "" && d != home && !seenP[d] {
			seenP[d] = true
			places = append(places, b.dest)
		}
		if b.member != 0 && !seenM[b.member] {
			seenM[b.member] = true
			members = append(members, b.member)
		}
		if b.last().After(last) {
			last = b.last()
		}
	}
	if !open {
		end = &last
	}
	return
}

func fromBookings(ctx context.Context, q db.Q, hh int64, today time.Time, p *Proposed) error {
	rows, err := q.Query(ctx, `SELECT id, COALESCE(member_id, 0), kind, starts_on, ends_on, COALESCE(origin, ''), COALESCE(destination, '')
		FROM booking WHERE household_id = $1 AND context_id IS NULL AND status = 'booked' AND starts_on IS NOT NULL
		  AND starts_on >= $2::date AND kind IN ('flight','train','bus','hotel')`, hh, today.AddDate(0, 0, -LookbackDays))
	if err != nil {
		return err
	}
	bs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (bk, error) {
		var b bk
		err := r.Scan(&b.id, &b.member, &b.kind, &b.start, &b.end, &b.origin, &b.dest)
		return b, err
	})
	if err != nil {
		return err
	}
	for _, group := range cluster(bs) {
		start, end, places, members := tripOf(group)
		ids := make([]int64, len(group))
		for i, b := range group {
			ids[i] = b.id
		}
		// A context that already covers these dates for one of these members takes them.
		hi := start
		if end != nil {
			hi = *end
		}
		var existing int64
		err := q.QueryRow(ctx, `SELECT c.id FROM context c WHERE c.household_id = $1 AND c.status IN ('proposed','active')
			AND c.starts_on IS NOT NULL AND c.starts_on <= $3::date + 1 AND COALESCE(c.ends_on, c.starts_on + $5::int) >= $2::date - 1
			AND EXISTS (SELECT 1 FROM context_member m WHERE m.context_id = c.id AND m.member_id = ANY($4))
			ORDER BY c.id LIMIT 1`, hh, start.Format("2006-01-02"), hi.Format("2006-01-02"), members, OpenWindowDays).Scan(&existing)
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
		if existing != 0 {
			if _, err := q.Exec(ctx, `UPDATE booking SET context_id = $2 WHERE id = ANY($1)`, ids, existing); err != nil {
				return err
			}
			if err := addPlaces(ctx, q, hh, existing, places); err != nil {
				return err
			}
			// A proposal still being shaped grows to cover them.
			if _, err := q.Exec(ctx, `UPDATE context SET starts_on = LEAST(starts_on, $2::date),
				ends_on = CASE WHEN ends_on IS NULL OR $3::date IS NULL THEN ends_on ELSE GREATEST(ends_on, $3::date) END
				WHERE id = $1 AND status = 'proposed'`, existing, start.Format("2006-01-02"), dayArg(end)); err != nil {
				return err
			}
			p.Attached += len(ids)
			continue
		}
		name := "Trip on " + start.Format("2 Jan")
		if len(places) > 0 {
			name = "Trip to " + places[0]
		}
		if len(members) == 0 {
			continue // a booking with no member has nobody to ask
		}
		id, made, err := Create(ctx, q, hh, New{Kind: "trip", Name: name, StartsOn: &start, EndsOn: end,
			ProposedFrom: "booking", MemberIDs: members, Places: places, ProposalKey: fmt.Sprintf("booking:%d", ids[0])})
		if err != nil {
			return err
		}
		if !made {
			if err := q.QueryRow(ctx, `SELECT id FROM context WHERE household_id = $1 AND proposal_key = $2`,
				hh, fmt.Sprintf("booking:%d", ids[0])).Scan(&id); err != nil {
				return err
			}
		} else {
			p.FromBookings++
		}
		if _, err := q.Exec(ctx, `UPDATE booking SET context_id = $2 WHERE id = ANY($1)`, ids, id); err != nil {
			return err
		}
	}
	return nil
}

// fromSplitwise proposes a context for each Splitwise group the household's items show that no
// context links yet. Splitwise sync keeps only each item's group id (not the group's name or
// creation date), so a group is "new" when its first item is recent.
func fromSplitwise(ctx context.Context, q db.Q, hh int64, today time.Time, p *Proposed) error {
	rows, err := q.Query(ctx, `SELECT l.group_id, array_agg(DISTINCT l.member_id ORDER BY l.member_id), min(l.expense_date), max(l.expense_date)
		FROM splitwise_link l
		WHERE l.household_id = $1 AND l.group_id IS NOT NULL AND l.group_id <> 0 AND NOT l.remote_deleted AND l.expense_date IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM context c WHERE c.household_id = $1 AND c.splitwise_group_id = l.group_id)
		GROUP BY l.group_id HAVING min(l.expense_date) >= $2::date ORDER BY min(l.expense_date), l.group_id`,
		hh, today.AddDate(0, 0, -LookbackDays))
	if err != nil {
		return err
	}
	type grp struct {
		id         int64
		members    []int64
		start, end time.Time
	}
	gs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grp, error) {
		var g grp
		err := r.Scan(&g.id, &g.members, &g.start, &g.end)
		return g, err
	})
	if err != nil {
		return err
	}
	for _, g := range gs {
		// A context already proposed or active over these dates, for one of these members, gets the group.
		tag, err := q.Exec(ctx, `UPDATE context SET splitwise_group_id = $2 WHERE id = (
			SELECT c.id FROM context c WHERE c.household_id = $1 AND c.status IN ('proposed','active') AND c.splitwise_group_id IS NULL
			  AND c.starts_on IS NOT NULL AND c.starts_on <= $4::date + 1 AND COALESCE(c.ends_on, c.starts_on + $6::int) >= $3::date - 1
			  AND EXISTS (SELECT 1 FROM context_member m WHERE m.context_id = c.id AND m.member_id = ANY($5))
			ORDER BY c.id LIMIT 1)`, hh, g.id, g.start.Format("2006-01-02"), g.end.Format("2006-01-02"), g.members, OpenWindowDays)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			p.Attached++
			continue
		}
		gid := g.id
		// A group may be a trip, a wedding or a flat's bills: kind other, which a member can change.
		_, made, err := Create(ctx, q, hh, New{Kind: "other", Name: fmt.Sprintf("Splitwise group %d", g.id),
			StartsOn: &g.start, EndsOn: &g.end, ProposedFrom: "splitwise_group", SplitwiseGroupID: &gid,
			MemberIDs: g.members, ProposalKey: fmt.Sprintf("splitwise_group:%d", g.id)})
		if err != nil {
			return err
		}
		if made {
			p.FromSplitwise++
		}
	}
	return nil
}

// AwayRun is a stretch of consecutive days with spending in one city.
type AwayRun struct {
	City       string
	Start, End time.Time
}

// AwayRuns finds runs of at least MinAwayDays consecutive days on which the member spent in a city
// other than home. days maps a lower-cased city to the days with a debit there (any order); names
// maps it back to how it is written.
func AwayRuns(home string, days map[string][]time.Time, names map[string]string) []AwayRun {
	var out []AwayRun
	cities := make([]string, 0, len(days))
	for c := range days {
		cities = append(cities, c)
	}
	sort.Strings(cities)
	for _, c := range cities {
		if c == home {
			continue
		}
		ds := append([]time.Time(nil), days[c]...)
		sort.Slice(ds, func(i, j int) bool { return ds[i].Before(ds[j]) })
		i := 0
		for i < len(ds) {
			j := i
			for j+1 < len(ds) && ds[j+1].Sub(ds[j]) <= 24*time.Hour {
				j++
			}
			n := int(ds[j].Sub(ds[i]).Hours()/24) + 1
			if n >= MinAwayDays {
				out = append(out, AwayRun{City: names[c], Start: ds[i], End: ds[j]})
			}
			i = j + 1
		}
	}
	return out
}

func fromLocation(ctx context.Context, q db.Q, hh int64, today time.Time, p *Proposed) error {
	rows, err := q.Query(ctx, `SELECT DISTINCT tp.member_id, lower(trim(pl.city)), trim(pl.city), tp.occurred_on
		FROM txn_proposal tp JOIN place pl ON pl.id = tp.place_id
		WHERE tp.household_id = $1 AND tp.direction = 'debit' AND tp.status <> 'rejected' AND tp.member_id IS NOT NULL
		  AND pl.city IS NOT NULL AND trim(pl.city) <> '' AND tp.occurred_on >= $2::date
		ORDER BY 1, 2, 4`, hh, today.AddDate(0, 0, -HomeDays))
	if err != nil {
		return err
	}
	type row struct {
		member     int64
		city, name string
		day        time.Time
	}
	rs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.member, &x.city, &x.name, &x.day)
		return x, err
	})
	if err != nil {
		return err
	}
	// Home: the city with the most debits, counted per debit, not per day.
	homes := map[int64]string{}
	hrows, err := q.Query(ctx, `SELECT DISTINCT ON (tp.member_id) tp.member_id, lower(trim(pl.city))
		FROM txn_proposal tp JOIN place pl ON pl.id = tp.place_id
		WHERE tp.household_id = $1 AND tp.direction = 'debit' AND tp.status <> 'rejected' AND tp.member_id IS NOT NULL
		  AND pl.city IS NOT NULL AND trim(pl.city) <> '' AND tp.occurred_on >= $2::date
		GROUP BY tp.member_id, lower(trim(pl.city))
		ORDER BY tp.member_id, count(*) DESC, lower(trim(pl.city))`, hh, today.AddDate(0, 0, -HomeDays))
	if err != nil {
		return err
	}
	for hrows.Next() {
		var m int64
		var c string
		if err := hrows.Scan(&m, &c); err != nil {
			hrows.Close()
			return err
		}
		homes[m] = c
	}
	hrows.Close()
	if err := hrows.Err(); err != nil {
		return err
	}

	byMember := map[int64]map[string][]time.Time{}
	names := map[string]string{}
	for _, r := range rs {
		if byMember[r.member] == nil {
			byMember[r.member] = map[string][]time.Time{}
		}
		byMember[r.member][r.city] = append(byMember[r.member][r.city], r.day)
		names[r.city] = r.name
	}
	members := make([]int64, 0, len(byMember))
	for m := range byMember {
		members = append(members, m)
	}
	sort.Slice(members, func(i, j int) bool { return members[i] < members[j] })
	for _, m := range members {
		home, ok := homes[m]
		if !ok {
			continue
		}
		for _, run := range AwayRuns(home, byMember[m], names) {
			// Already a context (any status, a rejected one too) at that place around those dates?
			var covered bool
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM context c
				JOIN context_place cp ON cp.context_id = c.id JOIN place pl ON pl.id = cp.place_id
				WHERE c.household_id = $1 AND lower(trim(coalesce(pl.city, pl.label))) = lower($2) AND c.starts_on IS NOT NULL
				  AND c.starts_on <= $4::date + 1 AND COALESCE(c.ends_on, c.starts_on + $5::int) >= $3::date - 1)`,
				hh, run.City, run.Start.Format("2006-01-02"), run.End.Format("2006-01-02"), OpenWindowDays).Scan(&covered); err != nil {
				return err
			}
			if covered {
				continue
			}
			start := run.Start
			end := &run.End
			if !run.End.Before(today.AddDate(0, 0, -1)) {
				end = nil // still there: open-ended until someone closes it
			}
			_, made, err := Create(ctx, q, hh, New{Kind: "trip", Name: "Trip to " + run.City, StartsOn: &start, EndsOn: end,
				ProposedFrom: "location", MemberIDs: []int64{m}, Places: []string{run.City},
				ProposalKey: fmt.Sprintf("location:%d:%s:%s", m, strings.ToLower(run.City), start.Format("2006-01-02"))})
			if err != nil {
				return err
			}
			if made {
				p.FromLocation++
			}
		}
	}
	return nil
}
