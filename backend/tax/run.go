package tax

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
)

// LoadDisposals reads one owner's disposals sold in a financial year, with the facts of their
// instruments. q may be a member transaction (row-level security shows the member's own) or the
// system pool.
func LoadDisposals(ctx context.Context, q db.Q, householdID, ownerID int64, from, to time.Time) ([]Disposal, error) {
	rows, err := q.Query(ctx, `SELECT d.id, COALESCE(i.symbol, i.name), COALESCE(i.isin, ''), i.asset_class, i.listed, i.stt_paid,
			i.equity_pct::text, i.debt_pct::text, COALESCE(i.underlying, ''), i.fmv_31jan2018_paise_per_unit, i.facts_source,
			COALESCE(d.acquired_on, l.acquired_on), d.sold_on, d.qty::text, d.proceeds_paise, d.transfer_expenses_paise,
			COALESCE(d.cost_paise, 0), d.speculative
		FROM disposal d JOIN lot l ON l.id = d.lot_id JOIN instrument i ON i.id = l.instrument_id
		WHERE d.household_id = $1 AND l.owner_member_id = $2 AND d.sold_on BETWEEN $3 AND $4
		ORDER BY d.sold_on, d.id`, householdID, ownerID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Disposal
	for rows.Next() {
		var x Disposal
		var eq, debt *string
		if err := rows.Scan(&x.ID, &x.Instrument, &x.ISIN, &x.Facts.AssetClass, &x.Facts.Listed, &x.Facts.STTPaid, &eq, &debt,
			&x.Facts.Underlying, &x.Facts.FMV2018, &x.Facts.FactsSource, &x.AcquiredOn, &x.SoldOn, &x.Qty, &x.ProceedsPaise,
			&x.TransferPaise, &x.CostPaise, &x.Speculative); err != nil {
			return nil, err
		}
		if x.Facts.EquityPct, err = pctPtr(eq); err != nil {
			return nil, err
		}
		if x.Facts.DebtPct, err = pctPtr(debt); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func pctPtr(s *string) (*float64, error) {
	if s == nil {
		return nil, nil
	}
	f, err := strconv.ParseFloat(*s, 64)
	return &f, err
}

// Run is a stored, reproducible tax run.
type Run struct {
	ID     int64     `json:"id"`
	RanAt  time.Time `json:"ran_at"`
	Result *CGResult `json:"result"`
}

// RunCapitalGains computes and stores one owner's capital gains for a financial year. The run
// records the engine version, a hash of its inputs and every rule version it read, so the same
// inputs and rules always give the same output, and a changed answer can be traced to what changed.
// q must be the system pool (tax_run is written by the system).
func RunCapitalGains(ctx context.Context, q db.Q, householdID, ownerID int64, fy string) (*Run, error) {
	from, to, err := ParseFY(fy)
	if err != nil {
		return nil, err
	}
	ds, err := LoadDisposals(ctx, q, householdID, ownerID, from, to)
	if err != nil {
		return nil, err
	}
	res, err := CapitalGains(ctx, DBRules{Q: q}, fy, ds)
	if err != nil {
		return nil, err
	}
	inputs, err := json.Marshal(ds)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(inputs)
	output, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	trace, err := json.Marshal(map[string]any{"disposals": res.Disposals, "steps": res.Trace})
	if err != nil {
		return nil, err
	}
	ids := res.RuleVersionIDs
	if ids == nil {
		ids = []int64{}
	}
	run := &Run{Result: res}
	if err := q.QueryRow(ctx, `INSERT INTO tax_run (household_id, member_id, tax_year, kind, engine_version, inputs_sha256,
		rule_version_ids, output, trace) VALUES ($1, $2, $3, 'capital_gains', $4, $5, $6, $7, $8) RETURNING id, ran_at`,
		householdID, ownerID, fy, EngineVersion, hex.EncodeToString(h[:]), ids, output, trace).Scan(&run.ID, &run.RanAt); err != nil {
		return nil, fmt.Errorf("store tax run: %w", err)
	}
	return run, nil
}
