package plan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid")
)

func invalid(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

// Goal is a savings goal or a sinking fund with its progress, worked out in code.
type Goal struct {
	ID            int64     `json:"id"`
	Kind          string    `json:"kind"` // savings | sinking
	Name          string    `json:"name"`
	TargetPaise   int64     `json:"target_paise"`
	DueOn         *string   `json:"due_on,omitempty"`
	OwnerMemberID int64     `json:"owner_member_id"`
	Owner         string    `json:"owner"`
	Shared        bool      `json:"shared"`
	AccountID     *int64    `json:"account_id,omitempty"`
	Account       string    `json:"account,omitempty"`
	Recurrence    string    `json:"recurrence"`
	CycleStart    string    `json:"cycle_start"`
	Source        string    `json:"source"`
	SourceKey     *string   `json:"source_key,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`

	SavedPaise int64 `json:"saved_paise"`
	LeftPaise  int64 `json:"left_paise"`
	// MonthsLeft counts this month; MonthlyPaise is what each of them needs to reach the target.
	MonthsLeft   int   `json:"months_left"`
	MonthlyPaise int64 `json:"monthly_paise"`
	// ThisMonthPaise is set aside since the 1st; DueThisMonthPaise what this month still wants.
	ThisMonthPaise    int64 `json:"this_month_paise"`
	DueThisMonthPaise int64 `json:"due_this_month_paise"`
	// ExpectedByNowPaise: where a steady pace from cycle_start would be today.
	ExpectedByNowPaise int64          `json:"expected_by_now_paise"`
	OnTrack            bool           `json:"on_track"`
	ByMember           []MemberShare  `json:"by_member"`
	Recent             []Contribution `json:"recent"`
}

type MemberShare struct {
	MemberID int64  `json:"member_id"`
	Name     string `json:"name"`
	Paise    int64  `json:"paise"`
}

type Contribution struct {
	ID          int64   `json:"id"`
	MemberID    int64   `json:"member_id"`
	Member      string  `json:"member"`
	AmountPaise int64   `json:"amount_paise"`
	On          string  `json:"on"`
	How         string  `json:"how"`
	EntryID     *int64  `json:"entry_id,omitempty"`
	Note        *string `json:"note,omitempty"`
}

const goalCols = `g.id, g.kind, g.name, g.target_paise, to_char(g.due_on, 'YYYY-MM-DD'), g.owner_member_id, m.display_name,
	g.shared, g.account_id, (SELECT COALESCE(NULLIF(r.nickname, ''), a.name) FROM account a
	  LEFT JOIN account_registry r ON r.account_id = a.id WHERE a.id = g.account_id),
	g.recurrence, to_char(g.cycle_start, 'YYYY-MM-DD'), g.source, g.source_key, g.status, g.created_at`

func scanGoal(row pgx.Row) (Goal, error) {
	var g Goal
	var acct *string
	err := row.Scan(&g.ID, &g.Kind, &g.Name, &g.TargetPaise, &g.DueOn, &g.OwnerMemberID, &g.Owner, &g.Shared, &g.AccountID,
		&acct, &g.Recurrence, &g.CycleStart, &g.Source, &g.SourceKey, &g.Status, &g.CreatedAt)
	if acct != nil {
		g.Account = short(*acct)
	}
	return g, err
}

// Viewer is who is asking: goals are seen by their owner, and shared ones by everyone.
type Viewer struct{ HouseholdID, MemberID int64 }

// List returns the goals the member can see: active and suggested first, then reached and closed.
func List(ctx context.Context, q db.Q, v Viewer, now time.Time, all bool) ([]Goal, error) {
	rows, err := q.Query(ctx, `SELECT `+goalCols+` FROM goal g JOIN member m ON m.id = g.owner_member_id
		WHERE g.household_id = $1 AND (g.shared OR g.owner_member_id = $2)
		  AND ($3 OR g.status IN ('active','suggested','reached'))
		ORDER BY CASE g.status WHEN 'active' THEN 0 WHEN 'suggested' THEN 1 WHEN 'reached' THEN 2 ELSE 3 END,
		  g.due_on NULLS LAST, g.id`, v.HouseholdID, v.MemberID, all)
	if err != nil {
		return nil, err
	}
	var out []Goal
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := fill(ctx, q, &out[i], now); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = []Goal{}
	}
	return out, nil
}

// Get returns one goal the member can see.
func Get(ctx context.Context, q db.Q, v Viewer, id int64, now time.Time) (Goal, error) {
	g, err := scanGoal(q.QueryRow(ctx, `SELECT `+goalCols+` FROM goal g JOIN member m ON m.id = g.owner_member_id
		WHERE g.id = $1 AND g.household_id = $2 AND (g.shared OR g.owner_member_id = $3)`, id, v.HouseholdID, v.MemberID))
	if errors.Is(err, pgx.ErrNoRows) {
		return g, ErrNotFound
	}
	if err != nil {
		return g, err
	}
	return g, fill(ctx, q, &g, now)
}

// fill works out progress: saved this cycle, per member, months left and the monthly need.
func fill(ctx context.Context, q db.Q, g *Goal, now time.Time) error {
	today := Today(now)
	rows, err := q.Query(ctx, `SELECT c.id, c.member_id, m.display_name, c.amount_paise, to_char(c.on_date, 'YYYY-MM-DD'), c.how,
			c.entry_id, c.note
		FROM goal_contribution c JOIN member m ON m.id = c.member_id
		WHERE c.goal_id = $1 AND c.on_date >= $2::date ORDER BY c.on_date DESC, c.id DESC`, g.ID, g.CycleStart)
	if err != nil {
		return err
	}
	var cs []Contribution
	for rows.Next() {
		var c Contribution
		if err := rows.Scan(&c.ID, &c.MemberID, &c.Member, &c.AmountPaise, &c.On, &c.How, &c.EntryID, &c.Note); err != nil {
			rows.Close()
			return err
		}
		cs = append(cs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	monthStart := ymd(time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC))
	share := map[int64]int{}
	g.ByMember = []MemberShare{}
	for _, c := range cs {
		g.SavedPaise += c.AmountPaise
		if c.On >= monthStart {
			g.ThisMonthPaise += c.AmountPaise
		}
		i, ok := share[c.MemberID]
		if !ok {
			i = len(g.ByMember)
			share[c.MemberID] = i
			g.ByMember = append(g.ByMember, MemberShare{MemberID: c.MemberID, Name: c.Member})
		}
		g.ByMember[i].Paise += c.AmountPaise
	}
	if len(cs) > 5 {
		cs = cs[:5]
	}
	g.Recent = cs
	if g.Recent == nil {
		g.Recent = []Contribution{}
	}
	g.LeftPaise = max(g.TargetPaise-g.SavedPaise, 0)
	p := Progress(g.TargetPaise, g.SavedPaise, g.ThisMonthPaise, g.CycleStart, g.DueOn, today)
	g.MonthsLeft, g.MonthlyPaise, g.DueThisMonthPaise, g.ExpectedByNowPaise, g.OnTrack = p.MonthsLeft, p.Monthly, p.DueThisMonth, p.ExpectedByNow, p.OnTrack
	return nil
}

// Pace is a goal's schedule worked out from its numbers.
type Pace struct {
	MonthsLeft    int
	Monthly       int64
	DueThisMonth  int64
	ExpectedByNow int64
	OnTrack       bool
}

// Progress: months left counts this month and the due month when the date falls after the 1st
// (at least 1); the monthly need is what is left (as of the 1st of this month) spread over them,
// rounded up to the rupee. On track means saved at least the steady pace from cycleStart to today.
func Progress(target, saved, thisMonth int64, cycleStart string, dueOn *string, today time.Time) Pace {
	var p Pace
	left := max(target-saved, 0)
	if dueOn == nil {
		p.OnTrack = true
		return p
	}
	due, err := time.Parse("2006-01-02", *dueOn)
	if err != nil {
		return p
	}
	months := (due.Year()-today.Year())*12 + int(due.Month()-today.Month())
	if due.Day() > 1 || months <= 0 {
		months++
	}
	if months < 1 {
		months = 1
	}
	p.MonthsLeft = months
	atMonthStart := max(target-(saved-thisMonth), 0)
	p.Monthly = ceilRupee((atMonthStart + int64(months) - 1) / int64(months))
	p.DueThisMonth = max(min(p.Monthly-thisMonth, left), 0)
	start, err := time.Parse("2006-01-02", cycleStart)
	if err != nil || !due.After(start) {
		p.ExpectedByNow = target
	} else {
		total := int64(due.Sub(start).Hours() / 24)
		gone := int64(today.Sub(start).Hours() / 24)
		gone = max(min(gone, total), 0)
		p.ExpectedByNow = target * gone / total
	}
	// A month's slack: being one month's set-aside behind is still on track.
	p.OnTrack = saved+p.Monthly >= p.ExpectedByNow || left == 0
	return p
}

func ceilRupee(p int64) int64 {
	if p <= 0 {
		return 0
	}
	return (p + 99) / 100 * 100
}

// Input creates or changes a goal. Amounts in paise.
type Input struct {
	Kind        *string `json:"kind"`
	Name        *string `json:"name"`
	TargetPaise *int64  `json:"target_paise"`
	DueOn       *string `json:"due_on"`
	Shared      *bool   `json:"shared"`
	AccountID   *int64  `json:"account_id"`
	Recurrence  *string `json:"recurrence"`
	// OwnerMemberID: who it is for (default the caller).
	OwnerMemberID *int64 `json:"owner_member_id"`
}

var recurrences = map[string]bool{"none": true, "monthly": true, "quarterly": true, "half_yearly": true, "yearly": true}

func (in Input) check(creating bool) error {
	if creating && (in.Name == nil || in.TargetPaise == nil) {
		return invalid("name and target_paise are required")
	}
	if in.Kind != nil && *in.Kind != "savings" && *in.Kind != "sinking" {
		return invalid("kind is savings or sinking")
	}
	if in.Name != nil && (strings.TrimSpace(*in.Name) == "" || len(*in.Name) > 80) {
		return invalid("name is 1 to 80 characters")
	}
	if in.TargetPaise != nil && (*in.TargetPaise <= 0 || *in.TargetPaise > 100_000_000_00) {
		return invalid("target must be above zero")
	}
	if in.DueOn != nil && *in.DueOn != "" {
		if _, err := time.Parse("2006-01-02", *in.DueOn); err != nil {
			return invalid("due_on is YYYY-MM-DD")
		}
	}
	if in.Recurrence != nil && !recurrences[*in.Recurrence] {
		return invalid("recurrence is none, monthly, quarterly, half_yearly or yearly")
	}
	return nil
}

func inHousehold(ctx context.Context, q db.Q, hh, member int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM member WHERE id = $1 AND household_id = $2)`, member, hh).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return invalid("no such member")
	}
	return nil
}

// ownAccount: a goal's account must be one the owner (or, shared, anyone) holds in this household.
func ownAccount(ctx context.Context, q db.Q, hh int64, acct int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account_registry WHERE household_id = $1 AND account_id = $2
		AND kind IN ('bank','wallet','cash') AND archived_at IS NULL)`, hh, acct).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return invalid("account_id is not one of the household's bank, wallet or cash accounts")
	}
	return nil
}

// Create adds a goal the member asked for.
func Create(ctx context.Context, q db.Q, v Viewer, in Input, now time.Time) (Goal, error) {
	if err := in.check(true); err != nil {
		return Goal{}, err
	}
	kind, rec, owner, shared := "savings", "none", v.MemberID, false
	if in.Kind != nil {
		kind = *in.Kind
	}
	if in.Recurrence != nil {
		rec = *in.Recurrence
	}
	if in.Shared != nil {
		shared = *in.Shared
	}
	if in.OwnerMemberID != nil {
		if err := inHousehold(ctx, q, v.HouseholdID, *in.OwnerMemberID); err != nil {
			return Goal{}, err
		}
		owner = *in.OwnerMemberID
		if owner != v.MemberID {
			shared = true // a goal for someone else is one both can see
		}
	}
	if in.AccountID != nil {
		if err := ownAccount(ctx, q, v.HouseholdID, *in.AccountID); err != nil {
			return Goal{}, err
		}
	}
	var due *string
	if in.DueOn != nil && *in.DueOn != "" {
		due = in.DueOn
	}
	var id int64
	if err := q.QueryRow(ctx, `INSERT INTO goal (household_id, kind, name, target_paise, due_on, owner_member_id, shared, account_id,
			recurrence, cycle_start, source, status, created_by)
		VALUES ($1, $2, $3, $4, $5::date, $6, $7, $8, $9, $10, 'member', 'active', 'member') RETURNING id`,
		v.HouseholdID, kind, strings.TrimSpace(*in.Name), *in.TargetPaise, due, owner, shared, in.AccountID, rec, Today(now)).Scan(&id); err != nil {
		return Goal{}, err
	}
	return Get(ctx, q, v, id, now)
}

// Update changes a goal; only its owner (or, shared, anyone in the household) may.
func Update(ctx context.Context, q db.Q, v Viewer, id int64, in Input, now time.Time) (Goal, error) {
	if err := in.check(false); err != nil {
		return Goal{}, err
	}
	if _, err := Get(ctx, q, v, id, now); err != nil {
		return Goal{}, err
	}
	if in.AccountID != nil && *in.AccountID != 0 {
		if err := ownAccount(ctx, q, v.HouseholdID, *in.AccountID); err != nil {
			return Goal{}, err
		}
	}
	clearDue := in.DueOn != nil && *in.DueOn == ""
	clearAcct := in.AccountID != nil && *in.AccountID == 0
	var name *string
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		name = &n
	}
	_, err := q.Exec(ctx, `UPDATE goal SET name = COALESCE($2, name), target_paise = COALESCE($3, target_paise),
			due_on = CASE WHEN $4 THEN NULL ELSE COALESCE($5::date, due_on) END, shared = COALESCE($6, shared),
			account_id = CASE WHEN $7 THEN NULL ELSE COALESCE($8, account_id) END,
			recurrence = COALESCE($9, recurrence), kind = COALESCE($10, kind),
			status = CASE WHEN status = 'reached' AND COALESCE($3, target_paise) > target_paise THEN 'active' ELSE status END,
			updated_at = now()
		WHERE id = $1`, id, name, in.TargetPaise, clearDue, nonEmpty(in.DueOn), in.Shared, clearAcct, nonZero(in.AccountID),
		in.Recurrence, in.Kind)
	if err != nil {
		return Goal{}, err
	}
	return Get(ctx, q, v, id, now)
}

func nonEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

func nonZero(p *int64) *int64 {
	if p == nil || *p == 0 {
		return nil
	}
	return p
}

// SetStatus accepts a suggested goal (active), dismisses it, or closes one the member is done with.
func SetStatus(ctx context.Context, q db.Q, v Viewer, id int64, status string, now time.Time) (Goal, error) {
	g, err := Get(ctx, q, v, id, now)
	if err != nil {
		return g, err
	}
	switch status {
	case "active", "dismissed", "closed":
	default:
		return g, invalid("status is active, dismissed or closed")
	}
	cycle := g.CycleStart
	if g.Status == "suggested" && status == "active" {
		cycle = ymd(Today(now)) // saving starts now
	}
	if _, err := q.Exec(ctx, `UPDATE goal SET status = $2, cycle_start = $3::date, updated_at = now() WHERE id = $1`, id, status, cycle); err != nil {
		return g, err
	}
	if status != "active" {
		if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND status = 'open' AND kind IN ('goal_found','goal_checkin') AND (payload->>'goal_id')::bigint = $2`,
			v.HouseholdID, id); err != nil {
			return g, err
		}
	}
	return Get(ctx, q, v, id, now)
}

// Contribute records money set aside towards a goal (negative: taken back out). It moves no money
// and posts nothing: it is the member's own earmark.
func Contribute(ctx context.Context, q db.Q, v Viewer, id int64, amount int64, member *int64, note string, now time.Time) (Goal, error) {
	g, err := Get(ctx, q, v, id, now)
	if err != nil {
		return g, err
	}
	if amount == 0 || amount > 100_000_000_00 || amount < -100_000_000_00 {
		return g, invalid("amount_paise must not be zero")
	}
	if g.Status == "suggested" || g.Status == "dismissed" {
		if g, err = SetStatus(ctx, q, v, id, "active", now); err != nil {
			return g, err
		}
	}
	who := v.MemberID
	if member != nil && *member != v.MemberID {
		if !g.Shared {
			return g, invalid("only a shared goal takes money from someone else")
		}
		if err := inHousehold(ctx, q, v.HouseholdID, *member); err != nil {
			return g, err
		}
		who = *member
	}
	how := "set_aside"
	if amount < 0 {
		how = "taken_out"
	}
	var n *string
	if s := strings.TrimSpace(note); s != "" {
		if len(s) > 200 {
			s = s[:200]
		}
		n = &s
	}
	if _, err := q.Exec(ctx, `INSERT INTO goal_contribution (household_id, goal_id, member_id, amount_paise, on_date, how, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, v.HouseholdID, id, who, amount, Today(now), how, n); err != nil {
		return g, err
	}
	// This month's set-aside is done once it reaches the month's need.
	g, err = Get(ctx, q, v, id, now)
	if err == nil && g.DueThisMonthPaise == 0 {
		_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND status = 'open' AND kind = 'goal_checkin' AND (payload->>'goal_id')::bigint = $2`, v.HouseholdID, id)
	}
	return g, err
}

// SetAsideThisMonth is what the member's active goals still want set aside this month (shared
// goals count for their owner).
func SetAsideThisMonth(ctx context.Context, q db.Q, hh, member int64, now time.Time) (int64, error) {
	gs, err := List(ctx, q, Viewer{HouseholdID: hh, MemberID: member}, now, false)
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, g := range gs {
		if g.Status == "active" && g.OwnerMemberID == member {
			sum += g.DueThisMonthPaise
		}
	}
	return sum, nil
}
