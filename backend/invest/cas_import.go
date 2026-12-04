package invest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// CASRequest imports one mutual-fund CAS for its legal owner.
type CASRequest struct {
	HouseholdID int64
	ImporterID  int64 // the member who uploaded it
	OwnerID     int64 // the investor: tax is per legal owner
	OwnerPAN    string
	FileName    string
	Data        []byte
	Statement   *cas.Statement
}

type CASResult struct {
	ImportID      int64    `json:"import_id"`
	AlreadyDone   bool     `json:"already_imported"`
	Folios        int      `json:"folios"`
	Schemes       int      `json:"schemes"`
	RowsTotal     int      `json:"rows_total"`
	RowsNew       int      `json:"rows_new"`
	TradesNew     int      `json:"trades_new"`
	Unhandled     int      `json:"unhandled"`
	PeriodFrom    string   `json:"period_from"`
	PeriodTo      string   `json:"period_to"`
	Warnings      []string `json:"warnings,omitempty"`
	OpenInboxKeys []string `json:"-"`
}

// ImportCAS posts a CAS's transactions and records its closing units as holdings to check against.
// q must be the system pool's transaction; the caller has checked the importer may act for the
// owner. Idempotent: the file is recognised by its hash, and each line by its folio, scheme, date,
// kind, units, amount and occurrence, so overlapping statements never double-count.
//
// Ledger: a purchase moves its amount plus stamp duty from the fund-house clearing account into the
// folio's holdings at cost; a redemption moves the gross amount out at sale value (its realised
// gain is booked by Rebuild from FIFO) and STT to an expense; a dividend payout is income; a
// reinvested dividend is income that buys units; TDS is a tax credit. Lines the importer does not
// understand open an inbox item and post nothing.
func ImportCAS(ctx context.Context, q db.Q, req CASRequest) (*CASResult, error) {
	st := req.Statement
	res := &CASResult{PeriodFrom: st.PeriodFrom.Format("2006-01-02"), PeriodTo: st.PeriodTo.Format("2006-01-02"),
		Warnings: append([]string(nil), st.Warnings...)}
	if req.OwnerPAN != "" && st.PAN != "" && st.PAN != req.OwnerPAN {
		return nil, fmt.Errorf("%w: this CAS is for PAN ending %s, not the chosen member's", ErrBadDocument, st.PAN[len(st.PAN)-4:])
	}
	sum := sha256.Sum256(req.Data)
	fileSHA := hex.EncodeToString(sum[:])
	fileEvent, err := insertEvent(ctx, q, req.HouseholdID, req.ImporterID, "pdf", "cas-file:"+fileSHA,
		fmt.Sprintf("CAS %s to %s, %d folios", res.PeriodFrom, res.PeriodTo, len(st.Folios)), fileSHA)
	if err != nil {
		return nil, err
	}
	if fileEvent == 0 {
		res.AlreadyDone = true
		err := q.QueryRow(ctx, `SELECT c.id FROM cas_import c JOIN raw_event e ON e.id = c.raw_event_id
			WHERE e.household_id = $1 AND e.source = 'pdf' AND e.source_ref = $2`, req.HouseholdID, "cas-file:"+fileSHA).Scan(&res.ImportID)
		return res, err
	}
	if err := q.QueryRow(ctx, `INSERT INTO cas_import (household_id, owner_member_id, raw_event_id, kind, period_from, period_to,
		rows_total, rows_new, imported_by_member_id) VALUES ($1, $2, $3, $4, $5, $6, 0, 0, $7) RETURNING id`,
		req.HouseholdID, req.OwnerID, fileEvent, st.Kind, st.PeriodFrom, st.PeriodTo, req.ImporterID).Scan(&res.ImportID); err != nil {
		return nil, err
	}
	owner, err := ownerComponent(ctx, q, req.HouseholdID, req.OwnerID)
	if err != nil {
		return nil, err
	}
	acc := func(name, kind string) (int64, error) {
		return ownerAccount(ctx, q, req.HouseholdID, req.OwnerID, name, kind)
	}
	sttAcc, err := acc("Expenses:Investments:"+owner+":STT", "expense")
	if err != nil {
		return nil, err
	}
	divAcc, err := acc("Income:Dividends:"+owner, "income")
	if err != nil {
		return nil, err
	}
	tdsAcc, err := acc("Assets:Tax-Credits:"+owner+":TDS", "asset")
	if err != nil {
		return nil, err
	}
	touched := map[key]bool{}
	for _, f := range st.Folios {
		res.Folios++
		amc := ledger.Component(f.AMC)
		pool, err := ensurePool(ctx, q, poolSpec{HouseholdID: req.HouseholdID, OwnerID: req.OwnerID, Kind: "folio",
			Key: "folio:" + f.AMC + ":" + f.FolioNo, Label: f.AMC + " folio " + f.FolioNo,
			Holdings: "MF:" + amc + ":" + ledger.Component(f.FolioNo), Clearing: "Funds:" + owner + ":" + amc})
		if err != nil {
			return nil, err
		}
		for _, s := range f.Schemes {
			res.Schemes++
			instID, err := ensureInstrument(ctx, q, guessFacts(s.ISIN, s.Name, false))
			if err != nil {
				return nil, err
			}
			k := key{pool.ID, instID}
			if s.Opening > 0 {
				var known bool
				if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM trade WHERE pool_id = $1 AND instrument_id = $2 AND trade_date < $3)`,
					pool.ID, instID, st.PeriodFrom).Scan(&known); err != nil {
					return nil, err
				}
				if _, err := q.Exec(ctx, `INSERT INTO holding_assertion (household_id, pool_id, instrument_id, as_of, qty, opening, raw_event_id)
					VALUES ($1, $2, $3, $4, $5::numeric, $6, $7) ON CONFLICT (pool_id, instrument_id, as_of) DO NOTHING`,
					req.HouseholdID, pool.ID, instID, st.PeriodFrom.AddDate(0, 0, -1), units4(s.Opening), !known, fileEvent); err != nil {
					return nil, err
				}
				if !known {
					o := req.OwnerID
					if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: req.HouseholdID, MemberID: &o, Kind: "missing_acquisition",
						DedupeKey: fmt.Sprintf("cas_opening:%d:%d", pool.ID, instID),
						Title: fmt.Sprintf("%s: %s opens with %s units bought before %s; import a CAS from the folio's start so their cost is known",
							pool.Label, s.Name, units4(s.Opening), st.PeriodFrom.Format("2 Jan 2006")),
						Payload: map[string]any{"pool_id": pool.ID, "instrument_id": instID}}); err != nil {
						return nil, err
					}
				}
			}
			seen := map[string]int{}
			txns := s.Transactions
			for i := 0; i < len(txns); i++ {
				t := txns[i]
				if t.IsTax() {
					continue // taken with the unit movement it follows, below
				}
				// Duty and tax lines printed right after a unit movement, on its date, belong to it.
				var stamp, stt, tds int64
				for j := i + 1; j < len(txns) && txns[j].IsTax() && txns[j].Date.Equal(t.Date); j++ {
					switch txns[j].Kind {
					case cas.KindStampDuty:
						stamp += abs64(txns[j].AmountPaise)
					case cas.KindSTT:
						stt += abs64(txns[j].AmountPaise)
					case cas.KindTDS:
						tds += abs64(txns[j].AmountPaise)
					}
				}
				res.RowsTotal++
				ident := fmt.Sprintf("%s|%s|%s|%s|%s|%d|%d", st.PAN, f.FolioNo, s.ISIN, t.Date.Format("2006-01-02"), t.Kind, t.Units, t.AmountPaise)
				n := seen[ident]
				seen[ident]++
				dedupe := fmt.Sprintf("cas|%s|%d", ident, n)
				hs := sha256.Sum256([]byte(dedupe))
				ev, err := insertEvent(ctx, q, req.HouseholdID, req.ImporterID, "pdf", "cas:"+hex.EncodeToString(hs[:16]),
					fmt.Sprintf("%s %s %s", t.Date.Format("2006-01-02"), t.Kind, s.Name), "")
				if err != nil {
					return nil, err
				}
				if ev == 0 {
					continue // already imported from an earlier statement
				}
				res.RowsNew++
				amount := abs64(t.AmountPaise)
				qty := new(big.Rat).SetFrac64(abs64(t.Units), 10000)
				// settles: the bank-side kind of the line (purchase, redemption, dividend), "" for a
				// switch or a reinvestment, which never reach the bank.
				settles := ""
				switch t.Kind {
				case cas.KindPurchase, cas.KindPurchaseSIP:
					settles = "purchase"
				case cas.KindRedemption:
					settles = "redemption"
				case cas.KindDividendPayout:
					settles = "dividend"
				}
				post := func(narr string, ps ...ledger.Posting) error {
					var keep []ledger.Posting
					var cleared int64
					for _, p := range ps {
						if p.Paise != 0 {
							keep = append(keep, p)
						}
						if p.AccountID == pool.ClearingID {
							cleared += p.Paise
						}
					}
					if len(keep) < 2 {
						return nil
					}
					id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: t.Date, Narration: narr,
						RawEventID: &ev, CreatedBy: "system", Postings: keep})
					if err != nil || settles == "" || cleared == 0 {
						return err
					}
					// The money moves with the bank directly: the daily run matches it (ReconcileFunds).
					_, err = q.Exec(ctx, `INSERT INTO fund_settlement (household_id, owner_member_id, pool_id, entry_id, kind, trade_date, amount_paise)
						VALUES ($1, $2, $3, $4, $5, $6, $7)`, req.HouseholdID, req.OwnerID, pool.ID, id, settles, t.Date, cleared)
					return err
				}
				trade := func(side string, gross, deductible, other int64) error {
					id, err := insertTrade(ctx, q, tradeRow{HouseholdID: req.HouseholdID, OwnerID: req.OwnerID, PoolID: pool.ID,
						InstrumentID: instID, Side: side, Date: t.Date, Seq: i, Qty: qty, Gross: gross, Deductible: deductible,
						Other: other, Source: "cas", CASImportID: &res.ImportID, RawEventID: &ev, DedupeKey: dedupe})
					if err == nil && id != 0 {
						res.TradesNew++
						touched[k] = true
					}
					return err
				}
				switch t.Kind {
				case cas.KindPurchase, cas.KindPurchaseSIP, cas.KindSwitchIn:
					if t.Units <= 0 {
						return nil, fmt.Errorf("%w: %s on %s adds no units", ErrBadDocument, t.Description, t.Date.Format("2006-01-02"))
					}
					if err := trade("buy", amount, stamp, 0); err != nil {
						return nil, err
					}
					if err := post(fmt.Sprintf("%s: %s", s.Name, t.Description),
						ledger.Posting{AccountID: pool.AccountID, Paise: amount + stamp},
						ledger.Posting{AccountID: pool.ClearingID, Paise: -(amount + stamp)}); err != nil {
						return nil, err
					}
				case cas.KindRedemption, cas.KindSwitchOut:
					if t.Units >= 0 {
						return nil, fmt.Errorf("%w: %s on %s removes no units", ErrBadDocument, t.Description, t.Date.Format("2006-01-02"))
					}
					if err := trade("sell", amount, 0, stt); err != nil {
						return nil, err
					}
					if err := post(fmt.Sprintf("%s: %s", s.Name, t.Description),
						ledger.Posting{AccountID: pool.ClearingID, Paise: amount - stt - tds},
						ledger.Posting{AccountID: sttAcc, Paise: stt},
						ledger.Posting{AccountID: tdsAcc, Paise: tds},
						ledger.Posting{AccountID: pool.AccountID, Paise: -amount}); err != nil {
						return nil, err
					}
				case cas.KindDividendReinvest:
					if err := trade("buy", amount, stamp, 0); err != nil {
						return nil, err
					}
					if err := post(fmt.Sprintf("%s: dividend reinvested", s.Name),
						ledger.Posting{AccountID: pool.AccountID, Paise: amount + stamp},
						ledger.Posting{AccountID: tdsAcc, Paise: tds},
						ledger.Posting{AccountID: divAcc, Paise: -(amount + stamp + tds)}); err != nil {
						return nil, err
					}
				case cas.KindDividendPayout:
					if err := post(fmt.Sprintf("%s: dividend paid out", s.Name),
						ledger.Posting{AccountID: pool.ClearingID, Paise: amount - tds},
						ledger.Posting{AccountID: tdsAcc, Paise: tds},
						ledger.Posting{AccountID: divAcc, Paise: -amount}); err != nil {
						return nil, err
					}
				default:
					res.Unhandled++
					o := req.OwnerID
					if _, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: req.HouseholdID, MemberID: &o, Kind: "cas_unhandled",
						DedupeKey: "cas_unhandled:" + dedupe,
						Title: fmt.Sprintf("%s, %s: %q on %s was not booked; it needs a decision", pool.Label, s.Name, t.Description,
							t.Date.Format("2 Jan 2006")),
						Payload: map[string]any{"pool_id": pool.ID, "instrument_id": instID, "kind": t.Kind,
							"amount_paise": t.AmountPaise, "units": units4(t.Units)}}); err != nil {
						return nil, err
					}
				}
			}
			asOf := s.CloseDate
			if asOf.IsZero() {
				asOf = st.PeriodTo
			}
			if _, err := q.Exec(ctx, `INSERT INTO holding_assertion (household_id, pool_id, instrument_id, as_of, qty, raw_event_id)
				VALUES ($1, $2, $3, $4, $5::numeric, $6) ON CONFLICT (pool_id, instrument_id, as_of) DO NOTHING`,
				req.HouseholdID, pool.ID, instID, asOf, QtyText(new(big.Rat).SetFrac64(s.Closing, 10000)), fileEvent); err != nil {
				return nil, err
			}
			if s.CloseNAV > 0 && s.ISIN != "" {
				if err := RecordPrice(ctx, q, instID, asOf, "cas", NAVPaise(s.CloseNAV)); err != nil {
					return nil, err
				}
			}
			touched[k] = true
		}
	}
	if _, err := q.Exec(ctx, `UPDATE cas_import SET rows_total = $2, rows_new = $3 WHERE id = $1`, res.ImportID, res.RowsTotal, res.RowsNew); err != nil {
		return nil, err
	}
	return res, rebuildAll(ctx, q, touched)
}

func rebuildAll(ctx context.Context, q db.Q, touched map[key]bool) error {
	for k := range touched {
		if err := Rebuild(ctx, q, k.pool, k.instrument); err != nil {
			return err
		}
	}
	return nil
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func units4(u int64) string { return QtyText(new(big.Rat).SetFrac64(u, 10000)) }
