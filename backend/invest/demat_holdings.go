package invest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
)

// DematHolding is one security a depository statement shows in a demat account.
type DematHolding struct {
	ISIN string
	Name string
	Qty  string // decimal text
}

// DematHoldingsRequest records a depository statement's holdings (NSDL / CDSL CAS) for one demat
// account of the registry.
type DematHoldingsRequest struct {
	HouseholdID int64
	ImporterID  int64
	RegistryID  int64
	FileName    string
	Data        []byte    // the statement file, for idempotency
	AsOf        time.Time // the holdings date
	DPName      string    // the depository participant, used as the broker when the pool is new
	Holdings    []DematHolding
}

type DematHoldingsResult struct {
	Account     string `json:"account"`
	AlreadyDone bool   `json:"already_imported"`
	Holdings    int    `json:"holdings"`
	// Mismatches counts the securities whose units differ from the trades on record (each an open
	// holdings_mismatch item).
	Mismatches int `json:"mismatches"`
}

// ImportDematHoldings records what a depository statement says the account held on its date, for
// every security it lists and as zero for every security the account's trades say it held but the
// statement does not list, and checks each against the trades (see checkHoldings). Nothing is
// posted: the statement is evidence, never a trade. q must be the system pool's transaction, after
// the caller has checked the importer may see the account. Idempotent by file and account.
func ImportDematHoldings(ctx context.Context, q db.Q, req DematHoldingsRequest) (*DematHoldingsResult, error) {
	res := &DematHoldingsResult{}
	var accID, ownerID int64
	var kind, institution string
	var last4 *string
	err := q.QueryRow(ctx, `SELECT r.account_id, r.legal_owner_member_id, r.kind, r.institution, r.last4, a.name
		FROM account_registry r JOIN account a ON a.id = r.account_id WHERE r.id = $1 AND r.household_id = $2`,
		req.RegistryID, req.HouseholdID).Scan(&accID, &ownerID, &kind, &institution, &last4, &res.Account)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotVisible
	}
	if err != nil {
		return nil, err
	}
	if kind != "demat" {
		return nil, fmt.Errorf("%w: depository holdings go to a demat account, not a %s account", ErrBadDocument, kind)
	}
	if req.AsOf.IsZero() {
		return nil, fmt.Errorf("%w: the statement has no date", ErrBadDocument)
	}
	sum := sha256.Sum256(req.Data)
	fileSHA := hex.EncodeToString(sum[:])
	ev, err := insertEvent(ctx, q, req.HouseholdID, req.ImporterID, "pdf", fmt.Sprintf("depository-cas-v2:%s:%d", fileSHA, req.RegistryID),
		fmt.Sprintf("depository holdings on %s (%d securities)", req.AsOf.Format("2006-01-02"), len(req.Holdings)), "")
	if err != nil {
		return nil, err
	}
	if ev == 0 {
		res.AlreadyDone = true
		return res, nil
	}
	broker := contractnote.BrokerSlug(req.DPName)
	if broker == "" {
		broker = contractnote.BrokerSlug(institution)
	}
	pool, err := dematPool(ctx, q, req.HouseholdID, req.RegistryID, ownerID, accID, institution, last4, broker, "")
	if err != nil {
		return nil, err
	}
	listed := map[int64]bool{}
	for _, h := range req.Holdings {
		qty, err := Qty(h.Qty)
		if err != nil || qty.Sign() < 0 {
			return nil, fmt.Errorf("%w: %s quantity %q", ErrBadDocument, h.ISIN, h.Qty)
		}
		spec := guessFacts(h.ISIN, strings.TrimSpace(h.Name), true)
		id, err := ensureInstrument(ctx, q, spec)
		if err != nil {
			return nil, err
		}
		if listed[id] {
			return nil, fmt.Errorf("%w: %s is listed twice", ErrBadDocument, h.ISIN)
		}
		listed[id] = true
		if err := assertHolding(ctx, q, req.HouseholdID, pool.ID, id, req.AsOf, QtyText(qty), ev); err != nil {
			return nil, err
		}
	}
	// Securities the trades put in this account but the statement doesn't show: held nil.
	rows, err := q.Query(ctx, `SELECT DISTINCT instrument_id FROM trade WHERE pool_id = $1 AND trade_date <= $2`, pool.ID, req.AsOf)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if listed[id] {
			continue
		}
		listed[id] = true
		if err := assertHolding(ctx, q, req.HouseholdID, pool.ID, id, req.AsOf, "0", ev); err != nil {
			return nil, err
		}
	}
	res.Holdings = len(req.Holdings)
	for id := range listed {
		if err := Rebuild(ctx, q, pool.ID, id); err != nil {
			return nil, err
		}
	}
	err = q.QueryRow(ctx, `SELECT count(*) FROM inbox_item WHERE household_id = $1 AND kind = 'holdings_mismatch' AND status = 'open'
		AND (payload->>'pool_id')::bigint = $2 AND payload->>'as_of' = $3`,
		req.HouseholdID, pool.ID, req.AsOf.Format("2006-01-02")).Scan(&res.Mismatches)
	return res, err
}

// assertHolding records a statement's units; a second statement for the same day replaces them.
func assertHolding(ctx context.Context, q db.Q, hh, poolID, instrumentID int64, asOf time.Time, qty string, ev int64) error {
	_, err := q.Exec(ctx, `INSERT INTO holding_assertion (household_id, pool_id, instrument_id, as_of, qty, raw_event_id)
		VALUES ($1, $2, $3, $4, $5::numeric, $6)
		ON CONFLICT (pool_id, instrument_id, as_of) DO UPDATE SET qty = EXCLUDED.qty, raw_event_id = EXCLUDED.raw_event_id`,
		hh, poolID, instrumentID, asOf, qty, ev)
	return err
}
