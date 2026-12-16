package invest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/money"
)

// Errors callers map to 400 / 404.
var (
	ErrBadDocument = errors.New("bad investment document")
	ErrNotVisible  = errors.New("account not found")
)

// Pool is one holding pool: a demat account or a fund folio.
type Pool struct {
	ID          int64
	HouseholdID int64
	OwnerID     int64
	Kind        string // demat, folio
	Key         string
	Label       string
	AccountID   int64 // holdings at cost
	ClearingID  int64 // broker or fund-house settlement
	ownerName   string
}

// ownerComponent is the Beancount account component for a member.
func ownerComponent(ctx context.Context, q db.Q, householdID, memberID int64) (string, error) {
	var name string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`,
		memberID, householdID).Scan(&name); err != nil {
		return "", fmt.Errorf("member %d: %w", memberID, err)
	}
	return ledger.Component(name), nil
}

// ownerAccount creates (once) an account that belongs to one member, so row-level security keeps it
// private to them.
func ownerAccount(ctx context.Context, q db.Q, householdID, ownerID int64, name, kind string) (int64, error) {
	return ledger.EnsureAccount(ctx, q, householdID, name, kind, &ownerID)
}

type poolSpec struct {
	HouseholdID int64
	OwnerID     int64
	Kind        string
	Key         string
	Label       string
	RegistryID  *int64
	AccountID   int64  // 0: create HoldingsName
	Holdings    string // account name under Assets:Investments:<Owner>: when AccountID is 0
	Clearing    string // account name under Assets:Clearing:
	ClearingID  int64  // the clearing account itself, instead of Clearing (a broker's funds account)
}

func ensurePool(ctx context.Context, q db.Q, s poolSpec) (*Pool, error) {
	p := &Pool{HouseholdID: s.HouseholdID, OwnerID: s.OwnerID, Kind: s.Kind, Key: s.Key, Label: s.Label}
	err := q.QueryRow(ctx, `SELECT id, account_id, clearing_account_id FROM holding_pool
		WHERE household_id = $1 AND owner_member_id = $2 AND pool_key = $3`, s.HouseholdID, s.OwnerID, s.Key).
		Scan(&p.ID, &p.AccountID, &p.ClearingID)
	owner, oerr := ownerComponent(ctx, q, s.HouseholdID, s.OwnerID)
	if oerr != nil {
		return nil, oerr
	}
	p.ownerName = owner
	if err == nil {
		if s.ClearingID != 0 && p.ClearingID != s.ClearingID {
			// A pool made before its funds account existed: later entries post to the funds account.
			if _, err := q.Exec(ctx, `UPDATE holding_pool SET clearing_account_id = $2 WHERE id = $1`, p.ID, s.ClearingID); err != nil {
				return nil, err
			}
			p.ClearingID = s.ClearingID
		}
		return p, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	p.AccountID = s.AccountID
	if p.AccountID == 0 {
		if p.AccountID, err = ownerAccount(ctx, q, s.HouseholdID, s.OwnerID,
			"Assets:Investments:"+owner+":"+s.Holdings, "asset"); err != nil {
			return nil, err
		}
	}
	if p.ClearingID = s.ClearingID; p.ClearingID == 0 {
		if p.ClearingID, err = ownerAccount(ctx, q, s.HouseholdID, s.OwnerID,
			"Assets:Clearing:"+s.Clearing, "asset"); err != nil {
			return nil, err
		}
	}
	if err := q.QueryRow(ctx, `INSERT INTO holding_pool (household_id, owner_member_id, kind, pool_key, label, registry_id,
		account_id, clearing_account_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		s.HouseholdID, s.OwnerID, s.Kind, s.Key, s.Label, s.RegistryID, p.AccountID, p.ClearingID).Scan(&p.ID); err != nil {
		return nil, err
	}
	return p, nil
}

// Instrument facts as an importer learns them (see migration 030, instrument.facts_source).
type InstrumentSpec struct {
	ISIN, Symbol, Name string
	AssetClass         string
	Listed, STTPaid    bool
	FactsSource        string // guess, statement
}

// ensureInstrument finds an instrument by ISIN, creating it with the importer's facts. Facts the
// owner confirmed are never overwritten; a guess is replaced by facts a statement states.
func ensureInstrument(ctx context.Context, q db.Q, s InstrumentSpec) (int64, error) {
	if !isISIN(s.ISIN) {
		return 0, fmt.Errorf("%w: %q is not an ISIN", ErrBadDocument, s.ISIN)
	}
	var id int64
	var source string
	err := q.QueryRow(ctx, `SELECT id, facts_source FROM instrument WHERE isin = $1`, s.ISIN).Scan(&id, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		name := s.Name
		if name == "" {
			name = s.Symbol
		}
		err = q.QueryRow(ctx, `INSERT INTO instrument (isin, symbol, name, asset_class, listed, stt_paid, facts_source)
			VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6, $7)
			ON CONFLICT (isin) DO UPDATE SET isin = EXCLUDED.isin RETURNING id`,
			s.ISIN, s.Symbol, name, s.AssetClass, s.Listed, s.STTPaid, s.FactsSource).Scan(&id)
		return id, err
	}
	if err != nil {
		return 0, err
	}
	if source == "guess" && s.FactsSource == "statement" {
		_, err = q.Exec(ctx, `UPDATE instrument SET asset_class = $2, listed = $3, stt_paid = $4, facts_source = 'statement'
			WHERE id = $1`, id, s.AssetClass, s.Listed, s.STTPaid)
	}
	if s.Symbol != "" {
		if _, err := q.Exec(ctx, `UPDATE instrument SET symbol = $2 WHERE id = $1 AND symbol IS NULL`, id, s.Symbol); err != nil {
			return 0, err
		}
	}
	return id, err
}

func isISIN(s string) bool {
	if len(s) != 12 {
		return false
	}
	for i, c := range s {
		switch {
		case i < 2 && c >= 'A' && c <= 'Z':
		case i >= 2 && ((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')):
		default:
			return false
		}
	}
	return true
}

// guessFacts reads what an ISIN and a name say about an instrument. Only INE... equity shares bought
// on an exchange are certain enough to call "statement" facts; a fund unit's type is a guess the
// owner confirms before a tax run uses it.
func guessFacts(isin, name string, exchange bool) InstrumentSpec {
	s := InstrumentSpec{ISIN: isin, Name: name, FactsSource: "guess"}
	n := strings.ToLower(name)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(n, w) {
				return true
			}
		}
		return false
	}
	switch {
	case strings.HasPrefix(isin, "INE") && exchange:
		s.AssetClass, s.Listed, s.STTPaid, s.FactsSource = "equity_share", true, true, "statement"
	case strings.HasPrefix(isin, "INE"):
		s.AssetClass, s.Listed = "equity_share", true
	case has("gold"):
		s.AssetClass, s.Listed = "gold_etf", exchange
	case has("silver"):
		s.AssetClass, s.Listed = "silver_etf", exchange
	case has("liquid", "overnight", "gilt", "bond", "debt", "money market", "credit risk", "corporate", "duration", "banking and psu", "floater"):
		s.AssetClass, s.Listed = "debt_mf", exchange
	case has("nasdaq", "s&p", "international", "global", "us equity", "fang", "overseas"):
		s.AssetClass, s.Listed = "international_fof", exchange
	case has("hybrid", "balanced", "arbitrage", "multi asset", "equity savings"):
		s.AssetClass, s.Listed = "hybrid_mf", exchange
	default:
		s.AssetClass, s.Listed, s.STTPaid = "equity_mf", exchange, true
	}
	return s
}

type tradeRow struct {
	HouseholdID, OwnerID, PoolID, InstrumentID int64
	Side                                       string
	Date                                       time.Time
	Seq                                        int
	Qty                                        *big.Rat
	Gross, Deductible, Other                   int64
	Source                                     string
	ContractNoteID, CASImportID, RawEventID    *int64
	DedupeKey                                  string
}

// insertTrade stores a trade once; it returns 0 when its dedupe key is already there.
func insertTrade(ctx context.Context, q db.Q, t tradeRow) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO trade (household_id, owner_member_id, pool_id, instrument_id, side, trade_date, seq, qty,
		gross_paise, deductible_paise, other_paise, source, contract_note_id, cas_import_id, dedupe_key, raw_event_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (household_id, dedupe_key) DO NOTHING RETURNING id`,
		t.HouseholdID, t.OwnerID, t.PoolID, t.InstrumentID, t.Side, t.Date, t.Seq, QtyText(t.Qty), t.Gross, t.Deductible, t.Other,
		t.Source, t.ContractNoteID, t.CASImportID, t.DedupeKey, t.RawEventID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// insertEvent stores a raw event once; it returns 0 when it already exists.
func insertEvent(ctx context.Context, q db.Q, householdID, memberID int64, source, ref, redacted, sha string) (int64, error) {
	if sha == "" {
		s := sha256.Sum256([]byte(ref + "\x00" + redacted))
		sha = hex.EncodeToString(s[:])
	}
	id, err := db.NextID(ctx, q, "raw_event")
	if err != nil {
		return 0, err
	}
	tag, err := q.Exec(ctx, `INSERT INTO raw_event (id, household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, $3, $4, $5, now(), 'investments', $6, $7) ON CONFLICT DO NOTHING`,
		id, householdID, memberID, source, ref, redacted, sha)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, nil
	}
	return id, nil
}

type key struct{ pool, instrument int64 }

// Rebuild replays one pool's trades in one instrument, rewrites its lots and disposals, and brings
// each sale's realised-gain entry in line with the FIFO cost: an entry whose figure changed is
// reversed and posted again. A sale the known acquisitions cannot cover gets no gain entry and an
// inbox item instead. Statement holdings recorded for the pool are checked against the trades.
func Rebuild(ctx context.Context, q db.Q, poolID, instrumentID int64) error {
	var p Pool
	if err := q.QueryRow(ctx, `SELECT id, household_id, owner_member_id, kind, label, account_id
		FROM holding_pool WHERE id = $1 FOR UPDATE`, poolID).
		Scan(&p.ID, &p.HouseholdID, &p.OwnerID, &p.Kind, &p.Label, &p.AccountID); err != nil {
		return fmt.Errorf("pool %d: %w", poolID, err)
	}
	var instName string
	if err := q.QueryRow(ctx, `SELECT COALESCE(symbol, name) FROM instrument WHERE id = $1`, instrumentID).Scan(&instName); err != nil {
		return err
	}
	rows, err := q.Query(ctx, `SELECT id, side, trade_date, seq, qty::text, gross_paise, deductible_paise, raw_event_id
		FROM trade WHERE pool_id = $1 AND instrument_id = $2`, poolID, instrumentID)
	if err != nil {
		return err
	}
	type meta struct{ raw *int64 }
	metas := map[int64]meta{}
	var trades []Trade
	var qtyText string
	for rows.Next() {
		var t Trade
		var raw *int64
		if err := rows.Scan(&t.ID, &t.Side, &t.Date, &t.Seq, &qtyText, &t.GrossPaise, &t.DeductiblePaise, &raw); err != nil {
			rows.Close()
			return err
		}
		if t.Qty, err = Qty(qtyText); err != nil {
			rows.Close()
			return err
		}
		trades = append(trades, t)
		metas[t.ID] = meta{raw}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	res, err := Replay(trades, p.Kind == "demat")
	if err != nil {
		return err
	}

	if _, err := q.Exec(ctx, `DELETE FROM disposal WHERE lot_id IN (SELECT id FROM lot WHERE pool_id = $1 AND instrument_id = $2)`,
		poolID, instrumentID); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM lot WHERE pool_id = $1 AND instrument_id = $2`, poolID, instrumentID); err != nil {
		return err
	}
	lotIDs := map[int64]int64{}
	for _, l := range res.Lots {
		var id int64
		if err := q.QueryRow(ctx, `INSERT INTO lot (household_id, owner_member_id, instrument_id, broker, acquired_on, qty_original,
			qty_remaining, cost_paise, raw_event_id, pool_id, trade_id)
			VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8, $9, $10, $11) RETURNING id`,
			p.HouseholdID, p.OwnerID, instrumentID, p.Label, l.AcquiredOn, QtyText(l.QtyOriginal), QtyText(l.QtyRemaining),
			l.CostPaise, metas[l.TradeID].raw, poolID, l.TradeID).Scan(&id); err != nil {
			return err
		}
		lotIDs[l.TradeID] = id
	}
	type sale struct{ cost, proceeds, transfer int64 }
	sales := map[int64]*sale{}
	for _, d := range res.Disposals {
		if _, err := q.Exec(ctx, `INSERT INTO disposal (household_id, lot_id, sold_on, qty, proceeds_paise, transfer_expenses_paise,
			raw_event_id, trade_id, cost_paise, acquired_on, speculative)
			VALUES ($1, $2, $3, $4::numeric, $5, $6, $7, $8, $9, $10, $11)`,
			p.HouseholdID, lotIDs[d.LotTradeID], d.SoldOn, QtyText(d.Qty), d.ProceedsPaise, d.TransferPaise,
			metas[d.SellTradeID].raw, d.SellTradeID, d.CostPaise, d.AcquiredOn, d.Speculative); err != nil {
			return err
		}
		s := sales[d.SellTradeID]
		if s == nil {
			s = &sale{}
			sales[d.SellTradeID] = s
		}
		s.cost += d.CostPaise
	}
	short := map[int64]Short{}
	// A sale the records now cover (its earlier contract notes were read since) is no longer short.
	shortIDs := make([]int64, 0, len(res.Shorts))
	for _, s := range res.Shorts {
		shortIDs = append(shortIDs, s.TradeID)
	}
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'missing_acquisition' AND status = 'open'
		  AND (payload->>'pool_id')::bigint = $2 AND (payload->>'instrument_id')::bigint = $3
		  AND NOT ((payload->>'trade_id')::bigint = ANY($4))`, p.HouseholdID, poolID, instrumentID, shortIDs); err != nil {
		return err
	}
	for _, s := range res.Shorts {
		short[s.TradeID] = s
		owner := p.OwnerID
		if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: p.HouseholdID, MemberID: &owner, Kind: "missing_acquisition",
			DedupeKey: fmt.Sprintf("missing_acquisition:%d", s.TradeID),
			Title: fmt.Sprintf("%s: sold %s more units of %s on %s than the records show were bought; import the earlier contract notes or statement",
				p.Label, QtyText(s.Missing), instName, s.Date.Format("2 Jan 2006")),
			Payload: map[string]any{"trade_id": s.TradeID, "pool_id": poolID, "instrument_id": instrumentID, "missing_qty": QtyText(s.Missing)}}); err != nil {
			return err
		}
	}

	gainsAcc, err := ownerAccount(ctx, q, p.HouseholdID, p.OwnerID, "Income:Capital-Gains:"+mustOwner(ctx, q, p), "income")
	if err != nil {
		return err
	}
	for _, t := range trades {
		if t.Side != "sell" {
			continue
		}
		want, book := int64(0), true
		if _, isShort := short[t.ID]; isShort {
			book = false
		} else {
			cost := int64(0)
			if s := sales[t.ID]; s != nil {
				cost = s.cost
			}
			want = t.GrossPaise - t.DeductiblePaise - cost
		}
		var entryID, have, haveCost int64
		err := q.QueryRow(ctx, `SELECT entry_id, gain_paise, cost_paise FROM sale_booking WHERE trade_id = $1`, t.ID).Scan(&entryID, &have, &haveCost)
		exists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if exists && book && have == want {
			continue
		}
		if !exists && (!book || want == 0) {
			continue
		}
		if exists {
			if _, err := ledger.Reverse(ctx, q, p.HouseholdID, entryID,
				fmt.Sprintf("Reversed: realised gain on %s re-costed by FIFO", instName), "system"); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `DELETE FROM sale_booking WHERE trade_id = $1`, t.ID); err != nil {
				return err
			}
		}
		if !book || want == 0 {
			continue
		}
		raw := metas[t.ID].raw
		id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: p.HouseholdID, Date: t.Date, RawEventID: raw, CreatedBy: "system",
			Narration: fmt.Sprintf("Realised gain: %s %s sold from %s", QtyText(t.Qty), instName, p.Label),
			Postings:  []ledger.Posting{{AccountID: p.AccountID, Paise: want}, {AccountID: gainsAcc, Paise: -want}}})
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO sale_booking (trade_id, household_id, entry_id, cost_paise, gain_paise)
			VALUES ($1, $2, $3, $4, $5)`, t.ID, p.HouseholdID, id, t.GrossPaise-t.DeductiblePaise-want, want); err != nil {
			return err
		}
	}
	return checkHoldings(ctx, q, p, instrumentID, instName, trades)
}

func mustOwner(ctx context.Context, q db.Q, p Pool) string {
	if p.ownerName != "" {
		return p.ownerName
	}
	n, err := ownerComponent(ctx, q, p.HouseholdID, p.OwnerID)
	if err != nil {
		return "X"
	}
	return n
}

// checkHoldings compares each statement holding with the one before it: the units should have moved
// by exactly the trades recorded in between. The first statement is where the records start (history
// is read from a date, so units bought before then are simply there), and a change with no trade on
// record in between is activity the records never saw (a SIP allotment, a bonus, a transfer), not a
// question for a security the records don't trade (a fund bought by SIP, shares held from before).
// For a security the records do trade, a change the trades between two statements don't explain is
// asked, once per security (the newest such gap); a question the statements no longer raise comes
// down. Prod 2026-12-16 had 696 open, nearly all statements compared with empty records.
func checkHoldings(ctx context.Context, q db.Q, p Pool, instrumentID int64, instName string, trades []Trade) error {
	rows, err := q.Query(ctx, `SELECT as_of, qty::text FROM holding_assertion WHERE pool_id = $1 AND instrument_id = $2
		ORDER BY as_of, opening DESC`, p.ID, instrumentID)
	if err != nil {
		return err
	}
	type assertion struct {
		asOf time.Time
		qty  string
	}
	var as []assertion
	for rows.Next() {
		var a assertion
		if err := rows.Scan(&a.asOf, &a.qty); err != nil {
			rows.Close()
			return err
		}
		if len(as) > 0 && as[len(as)-1].asOf.Equal(a.asOf) {
			continue // the opening and closing line of one day: the opening one came first
		}
		as = append(as, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	keep := ""
	var item *inbox.Item
	for i := 1; i < len(as); i++ {
		prev, cur := as[i-1], as[i]
		before, err := Qty(prev.qty)
		if err != nil {
			return err
		}
		want, err := Qty(cur.qty)
		if err != nil {
			return err
		}
		have := new(big.Rat).Set(before)
		for _, t := range trades {
			if !t.Date.After(prev.asOf) || t.Date.After(cur.asOf) {
				continue
			}
			if t.Side == "buy" {
				have.Add(have, t.Qty)
			} else {
				have.Sub(have, t.Qty)
			}
		}
		if len(trades) == 0 || have.Cmp(want) == 0 {
			continue
		}
		owner := p.OwnerID
		keep = fmt.Sprintf("holdings_mismatch:%d:%d:%s:%s", p.ID, instrumentID, cur.asOf.Format("2006-01-02"), QtyText(have))
		item = &inbox.Item{HouseholdID: p.HouseholdID, MemberID: &owner, Kind: "holdings_mismatch", DedupeKey: keep,
			Title: fmt.Sprintf("%s: the statement shows %s units of %s on %s; the %s on %s and the trades since make it %s",
				p.Label, QtyText(want), instName, cur.asOf.Format("2 Jan 2006"), QtyText(before), prev.asOf.Format("2 Jan"), QtyText(have)),
			Payload: map[string]any{"pool_id": p.ID, "instrument_id": instrumentID, "as_of": cur.asOf.Format("2006-01-02"),
				"previous_as_of": prev.asOf.Format("2006-01-02"), "previous_qty": QtyText(before),
				"statement_qty": QtyText(want), "records_qty": QtyText(have)}}
	}
	if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
		WHERE household_id = $1 AND kind = 'holdings_mismatch' AND status = 'open'
		  AND (payload->>'pool_id')::bigint = $2 AND (payload->>'instrument_id')::bigint = $3 AND dedupe_key <> $4`,
		p.HouseholdID, p.ID, instrumentID, keep); err != nil {
		return err
	}
	if item != nil {
		if _, err := inbox.Open(ctx, q, *item); err != nil {
			return err
		}
	}
	return nil
}

func rupees(p int64) string { return money.Format(p) }

// FactsUpdate is the owner's confirmation of an instrument's tax facts. Nil fields keep the stored
// value; the instrument's facts_source becomes 'owner', which importers never overwrite.
type FactsUpdate struct {
	AssetClass *string
	Listed     *bool
	STTPaid    *bool
	EquityPct  *string // a percentage as text, e.g. "72.5"
	Underlying *string
	FMV2018    *int64 // paise per unit on 31 Jan 2018
}

// ConfirmFacts records the owner's facts for an instrument, by ISIN. q must be the system pool.
func ConfirmFacts(ctx context.Context, q db.Q, isin string, u FactsUpdate) error {
	tag, err := q.Exec(ctx, `UPDATE instrument SET asset_class = COALESCE($2, asset_class), listed = COALESCE($3, listed),
		stt_paid = COALESCE($4, stt_paid), equity_pct = COALESCE($5::numeric, equity_pct),
		underlying = COALESCE($6, underlying), fmv_31jan2018_paise_per_unit = COALESCE($7, fmv_31jan2018_paise_per_unit),
		facts_source = 'owner' WHERE isin = $1`, isin, u.AssetClass, u.Listed, u.STTPaid, u.EquityPct, u.Underlying, u.FMV2018)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: no instrument with ISIN %s", ErrBadDocument, isin)
	}
	return nil
}
