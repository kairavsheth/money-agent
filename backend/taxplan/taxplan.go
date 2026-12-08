// Package taxplan turns the tax engine's planning figures into reminders and the year-end filing
// pack, per legal owner. Every figure comes from backend/tax and approved rules; this package only
// loads inputs, decides when to remind, and stores the runs.
package taxplan

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/tax"
)

var IST = time.FixedZone("IST", 5*3600+1800)

// today is the IST calendar day of now, as a UTC midnight (the engine's date convention).
func today(now time.Time) time.Time {
	y, m, d := now.In(IST).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// harvestCheckpoints are the days in a year's last weeks on which a harvesting reminder is opened
// (each at most once): enough time to sell and for the sale to count before 31 March.
var harvestCheckpoints = [][2]int{{2, 15}, {3, 1}, {3, 15}, {3, 24}}

// HarvestCheckpoint is the latest checkpoint on or before day, if day is in the harvesting window.
func HarvestCheckpoint(day time.Time) (time.Time, bool) {
	var cp time.Time
	for _, c := range harvestCheckpoints {
		t := time.Date(day.Year(), time.Month(c[0]), c[1], 0, 0, 0, 0, time.UTC)
		if !t.After(day) {
			cp = t
		}
	}
	end := time.Date(day.Year(), time.March, 31, 0, 0, 0, 0, time.UTC)
	return cp, !cp.IsZero() && !day.After(end)
}

// Plan computes one owner's harvesting plan for a day.
func Plan(ctx context.Context, q db.Q, hh, owner int64, day time.Time) (*tax.HarvestPlan, error) {
	from, _, err := tax.ParseFY(tax.FYLabel(day))
	if err != nil {
		return nil, err
	}
	realised, err := tax.LoadDisposals(ctx, q, hh, owner, from, day)
	if err != nil {
		return nil, err
	}
	lots, err := tax.LoadOpenLots(ctx, q, hh, owner)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, l := range lots {
		if !seen[l.InstrumentID] {
			seen[l.InstrumentID] = true
			ids = append(ids, l.InstrumentID)
		}
	}
	prices, err := tax.LoadPrices(ctx, q, ids, day)
	if err != nil {
		return nil, err
	}
	return tax.Harvest(ctx, tax.DBRules{Q: q}, day, realised, lots, prices)
}

// owners are the members of a household with open lots or sales this financial year.
func owners(ctx context.Context, q db.Q, hh int64, from, to time.Time) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT owner_member_id FROM lot WHERE household_id = $1 AND qty_remaining > 0
		UNION SELECT l.owner_member_id FROM disposal d JOIN lot l ON l.id = d.lot_id
		WHERE d.household_id = $1 AND d.sold_on BETWEEN $2 AND $3 ORDER BY 1`, hh, from, to)
	if err != nil {
		return nil, err
	}
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, id)
	}
	rows.Close()
	return out, rows.Err()
}

// RemindResult says what a reminder pass did.
type RemindResult struct {
	HarvestItems  int      `json:"harvest_items"`
	AdvanceItems  int      `json:"advance_tax_items"`
	AdvanceRunIDs []int64  `json:"advance_tax_runs,omitempty"`
	Notes         []string `json:"notes,omitempty"`
}

// HarvestNudges turns the year-end harvesting reminders on. Off: the owner dropped tax-harvesting
// nudges from scope (2026-12-07). The plan itself (GET /tax/harvest) is still there.
var HarvestNudges = false

// Remind opens each owner's harvesting reminder (in the year's last weeks) and advance-tax
// reminder (in the week before an instalment). Re-running on the same day opens nothing new. q must
// be the system pool.
func Remind(ctx context.Context, q db.Q, hh int64, now time.Time) (*RemindResult, error) {
	day := today(now)
	fy := tax.FYLabel(day)
	from, _, err := tax.ParseFY(fy)
	if err != nil {
		return nil, err
	}
	ms, err := owners(ctx, q, hh, from, day)
	if err != nil {
		return nil, err
	}
	res := &RemindResult{}
	cp, inWindow := HarvestCheckpoint(day)
	inWindow = inWindow && HarvestNudges
	for _, m := range ms {
		if inWindow {
			opened, err := harvestReminder(ctx, q, hh, m, day, fy, cp)
			if err != nil {
				return nil, err
			}
			if opened {
				res.HarvestItems++
			}
		}
		runID, note, err := advanceReminder(ctx, q, hh, m, day, fy)
		if err != nil {
			return nil, err
		}
		if note != "" {
			res.Notes = append(res.Notes, note)
		}
		if runID != 0 {
			res.AdvanceItems++
			res.AdvanceRunIDs = append(res.AdvanceRunIDs, runID)
		}
	}
	return res, nil
}

func harvestReminder(ctx context.Context, q db.Q, hh, owner int64, day time.Time, fy string, cp time.Time) (bool, error) {
	plan, err := Plan(ctx, q, hh, owner, day)
	if err != nil {
		return false, err
	}
	it := inbox.Item{HouseholdID: hh, MemberID: &owner, Kind: "tax_harvest", Payload: plan}
	switch {
	case !plan.Complete:
		// Once a year: the plan can't be made until the blocked sales are sorted out.
		it.DedupeKey = fmt.Sprintf("harvest_blocked:%d:%s", owner, fy)
		it.Title = "Year-end tax planning is blocked: " + first(plan.Blocked)
	case len(plan.Gains) > 0:
		it.DedupeKey = fmt.Sprintf("harvest:%d:%s:%s", owner, fy, cp.Format("01-02"))
		it.Title = fmt.Sprintf("%s of long-term gains can still be taken tax-free before 31 March", money.Format(plan.ExemptionLeftPaise))
	case len(plan.Losses) > 0:
		it.DedupeKey = fmt.Sprintf("harvest:%d:%s:%s", owner, fy, cp.Format("01-02"))
		it.Title = fmt.Sprintf("Selling %s at a loss would cut this year's tax by %s", plan.Losses[0].Instrument,
			money.Format(-plan.Losses[0].ExtraTaxPaise))
	default:
		return false, nil
	}
	return inbox.Open(ctx, q, it)
}

// RemindDays is how many days before an advance-tax instalment its reminder opens.
const RemindDays = 7

func advanceReminder(ctx context.Context, q db.Q, hh, owner int64, day time.Time, fy string) (int64, string, error) {
	from, _, _ := tax.ParseFY(fy)
	ds, err := tax.LoadDisposals(ctx, q, hh, owner, from, day)
	if err != nil {
		return 0, "", err
	}
	if len(ds) == 0 {
		return 0, "", nil
	}
	st, err := tax.AdvanceTax(ctx, tax.DBRules{Q: q}, day, ds)
	if errors.Is(err, tax.ErrNoRule) {
		return 0, "no approved advance-tax schedule: " + err.Error(), nil
	}
	if err != nil {
		return 0, "", err
	}
	if st.Next == nil || st.Next.Due.Sub(day) > RemindDays*24*time.Hour {
		return 0, "", nil
	}
	cg := st.CapitalGains
	if cg.Complete && (cg.TotalTaxPaise == nil || *cg.TotalTaxPaise == 0) {
		return 0, "", nil
	}
	key := fmt.Sprintf("advance_tax:%d:%s:%s", owner, fy, st.Next.Due.Format("01-02"))
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2)`,
		hh, key).Scan(&exists); err != nil || exists {
		return 0, "", err
	}
	runID, _, err := tax.StoreRun(ctx, q, hh, owner, fy, "advance_tax", ds, st,
		map[string]any{"steps": st.Trace, "capital_gains": cg.Trace, "disposals": cg.Disposals}, st.RuleVersionIDs)
	if err != nil {
		return 0, "", err
	}
	title := fmt.Sprintf("Advance tax: %d%% of this year's tax is due by %s; %s", st.Next.CumulativePct,
		st.Next.Due.Format("2 Jan"), st.Summary())
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &owner, Kind: "advance_tax", DedupeKey: key,
		Title: title, Payload: map[string]any{"tax_run_id": runID, "status": st}})
	return runID, "", err
}

func first(s []string) string {
	if len(s) == 0 {
		return "see the details"
	}
	return s[0]
}
