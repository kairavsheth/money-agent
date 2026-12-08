package taxplan

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/ais"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/tax"
)

// ScheduleRow is one sale (one lot, or part of one) as a capital-gains schedule lists it.
type ScheduleRow struct {
	DisposalID     int64     `json:"disposal_id"`
	Instrument     string    `json:"instrument"`
	ISIN           string    `json:"isin,omitempty"`
	Qty            string    `json:"qty"`
	AcquiredOn     time.Time `json:"acquired_on"`
	SoldOn         time.Time `json:"sold_on"`
	Category       string    `json:"category,omitempty"`
	Term           string    `json:"term"`              // short, long, blocked
	Section        string    `json:"section,omitempty"` // the cited source of the rate rule
	SaleValuePaise int64     `json:"sale_value_paise"`
	TransferPaise  int64     `json:"transfer_expenses_paise"`
	CostPaidPaise  int64     `json:"cost_paid_paise"`
	CostUsedPaise  int64     `json:"cost_used_paise"` // after grandfathering
	FMV2018Paise   *int64    `json:"fmv_31jan2018_paise_per_unit,omitempty"`
	GainPaise      int64     `json:"gain_paise"`
	Blocked        string    `json:"blocked,omitempty"`
}

// PeriodAmount is income received in one advance-tax period (the periods the return asks dividends
// by, so interest on late advance tax can be worked out).
type PeriodAmount struct {
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	AmountPaise int64     `json:"amount_paise"`
}

// Issue is an open inbox item that may change the pack's figures.
type Issue struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
}

// Pack is one legal owner's year-end filing pack: what a CA (or the owner) needs to fill the
// capital-gains and other-income schedules, with the tax run it came from.
type Pack struct {
	RunID              int64          `json:"tax_run_id"`
	RanAt              time.Time      `json:"ran_at"`
	FY                 string         `json:"fy"`
	Owner              string         `json:"owner"`
	Complete           bool           `json:"complete"`
	CapitalGains       *tax.CGResult  `json:"capital_gains"`
	Schedule           []ScheduleRow  `json:"schedule"`
	Speculative        []tax.Excluded `json:"speculative,omitempty"`
	Dividends          []PeriodAmount `json:"dividends"`
	DividendTotalPaise int64          `json:"dividend_total_paise"`
	TDSPaise           int64          `json:"tds_paise"`
	STTPaise           int64          `json:"stt_paise"`
	OpenIssues         []Issue        `json:"open_issues,omitempty"`
	// AIS: the tax department's figures for the year against the books, and which side the owner
	// said is right where they differ (N3).
	AIS *ais.Summary `json:"ais"`
	Warnings           []string       `json:"warnings,omitempty"`
}

// FilingPack builds and stores (as a tax_run of kind itr_summary) one owner's pack for a year. q
// must be the system pool.
func FilingPack(ctx context.Context, q db.Q, hh, owner int64, fy string) (*Pack, error) {
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return nil, err
	}
	var name string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, owner, hh).Scan(&name); err != nil {
		return nil, fmt.Errorf("member %d: %w", owner, err)
	}
	ds, err := tax.LoadDisposals(ctx, q, hh, owner, from, to)
	if err != nil {
		return nil, err
	}
	rec := tax.DBRules{Q: q}
	cg, err := tax.CapitalGains(ctx, rec, fy, ds)
	if err != nil {
		return nil, err
	}
	p := &Pack{FY: fy, Owner: name, Complete: cg.Complete, CapitalGains: cg, Speculative: cg.Excluded,
		Warnings: append([]string(nil), cg.Warnings...)}
	results := map[int64]tax.DisposalResult{}
	for _, r := range cg.Disposals {
		results[r.DisposalID] = r
	}
	blocked := map[int64]string{}
	for _, b := range cg.Blocked {
		blocked[b.DisposalID] = b.Reason
	}
	for _, d := range ds {
		if d.Speculative {
			continue
		}
		row := ScheduleRow{DisposalID: d.ID, Instrument: d.Instrument, ISIN: d.ISIN, Qty: d.Qty, AcquiredOn: d.AcquiredOn,
			SoldOn: d.SoldOn, SaleValuePaise: d.ProceedsPaise, TransferPaise: d.TransferPaise, CostPaidPaise: d.CostPaise,
			FMV2018Paise: d.Facts.FMV2018}
		if r, ok := results[d.ID]; ok {
			row.Category, row.Term, row.CostUsedPaise, row.GainPaise = r.Category, r.Term, r.CostUsedPaise, r.GainPaise
			for _, s := range r.Trace {
				if strings.HasPrefix(s.RuleKey, "cg.rate.") {
					row.Section = s.SourceRef
				}
			}
		} else {
			row.Term, row.Blocked = "blocked", blocked[d.ID]
			row.CostUsedPaise, row.GainPaise = d.CostPaise, d.ProceedsPaise-d.TransferPaise-d.CostPaise
		}
		p.Schedule = append(p.Schedule, row)
	}

	// Dividends by advance-tax period, from the approved schedule.
	ruleIDs := cg.RuleVersionIDs
	periods := []PeriodAmount{{From: from, To: to}}
	if ins, r, err := tax.Instalments(ctx, rec, fy); err == nil {
		periods = periods[:0]
		start := from
		for _, x := range ins {
			if x.Due.After(to) || x.Due.Before(start) {
				continue
			}
			periods = append(periods, PeriodAmount{From: start, To: x.Due})
			start = x.Due.AddDate(0, 0, 1)
		}
		if !start.After(to) {
			periods = append(periods, PeriodAmount{From: start, To: to})
		}
		ruleIDs = append(ruleIDs, r.ID)
	} else if errors.Is(err, tax.ErrNoRule) {
		p.Warnings = append(p.Warnings, "dividends are given for the whole year: no approved advance-tax schedule to split them by period")
	} else {
		return nil, err
	}
	comp := ledger.Component(name)
	for i := range periods {
		v, err := sumPostings(ctx, q, hh, "Income:Dividends:"+comp, periods[i].From, periods[i].To)
		if err != nil {
			return nil, err
		}
		periods[i].AmountPaise = -v // income is a credit
		p.DividendTotalPaise += periods[i].AmountPaise
	}
	p.Dividends = periods
	if p.TDSPaise, err = sumPostings(ctx, q, hh, "Assets:Tax-Credits:"+comp+":TDS", from, to); err != nil {
		return nil, err
	}
	if p.STTPaise, err = sumPostings(ctx, q, hh, "Expenses:Investments:"+comp+":STT", from, to); err != nil {
		return nil, err
	}

	rows, err := q.Query(ctx, `SELECT kind, title FROM inbox_item WHERE household_id = $1 AND status = 'open'
		AND (member_id = $2 OR member_id IS NULL)
		AND kind IN ('missing_acquisition','holdings_mismatch','cas_unhandled') ORDER BY created_at, id`, hh, owner)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var it Issue
		if err := rows.Scan(&it.Kind, &it.Title); err != nil {
			rows.Close()
			return nil, err
		}
		p.OpenIssues = append(p.OpenIssues, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(p.OpenIssues) > 0 {
		p.Complete = false
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d open item(s) may change these figures", len(p.OpenIssues)))
	}

	if p.AIS, err = ais.Load(ctx, q, hh, owner, fy); err != nil {
		return nil, err
	}
	switch {
	case !p.AIS.Imported:
		p.Warnings = append(p.Warnings, "no AIS for "+fy+" yet: download it from the tax portal (or let it arrive by mail) so the return can be checked against it")
	case p.AIS.Open > 0:
		p.Complete = false
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d AIS figure(s) differ from the books and need an answer", p.AIS.Open))
	}

	inputs := map[string]any{"disposals": ds, "dividends": p.Dividends, "tds": p.TDSPaise, "stt": p.STTPaise, "issues": p.OpenIssues, "ais": p.AIS}
	p.RunID, p.RanAt, err = tax.StoreRun(ctx, q, hh, owner, fy, "itr_summary", inputs, p,
		map[string]any{"disposals": cg.Disposals, "steps": cg.Trace}, ruleIDs)
	return p, err
}

// sumPostings adds the postings in a year (or period) to an account and its sub-accounts.
func sumPostings(ctx context.Context, q db.Q, hh int64, account string, from, to time.Time) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(p.amount_paise), 0)::bigint FROM posting p
		JOIN account a ON a.id = p.account_id JOIN journal_entry e ON e.id = p.entry_id
		WHERE a.household_id = $1 AND (a.name = $2 OR a.name LIKE $2 || ':%') AND e.entry_date BETWEEN $3 AND $4`,
		hh, account, from, to).Scan(&v)
	return v, err
}

// WriteScheduleCSV writes the capital-gains schedule as CSV, amounts in rupees.
func (p *Pack) WriteScheduleCSV(w io.Writer) error {
	cw := csv.NewWriter(w)
	cw.Write([]string{"isin", "instrument", "qty", "acquired_on", "sold_on", "category", "term", "section",
		"sale_value", "transfer_expenses", "cost_paid", "cost_used", "fmv_31jan2018_per_unit", "gain", "blocked"})
	for _, r := range p.Schedule {
		fmv := ""
		if r.FMV2018Paise != nil {
			fmv = rupees(*r.FMV2018Paise)
		}
		cw.Write([]string{r.ISIN, r.Instrument, r.Qty, r.AcquiredOn.Format("2006-01-02"), r.SoldOn.Format("2006-01-02"),
			r.Category, r.Term, r.Section, rupees(r.SaleValuePaise), rupees(r.TransferPaise), rupees(r.CostPaidPaise),
			rupees(r.CostUsedPaise), fmv, rupees(r.GainPaise), r.Blocked})
	}
	cw.Flush()
	return cw.Error()
}

func rupees(p int64) string {
	sign := ""
	if p < 0 {
		sign, p = "-", -p
	}
	return sign + strconv.FormatInt(p/100, 10) + "." + fmt.Sprintf("%02d", p%100)
}
