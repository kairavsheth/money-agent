package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/invest/pnlreport"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/tax"
	"github.com/kairavsheth/money-agent/backend/taxplan"
)

// Investments (P5): contract notes into a demat account, mutual-fund CAS statements, holdings at
// FIFO cost, and capital-gains tax runs. Imports write on the system pool once the caller's right
// to the account (or to their own investments) has been checked under row-level security.
func (s *Server) investRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /invest/contract-notes", s.importContractNotes)
	mux.HandleFunc("POST /invest/cas", s.importCAS)
	mux.HandleFunc("GET /invest/holdings", s.member(s.holdings))
	mux.HandleFunc("GET /funds/{id}", s.member(s.fundsView))
	mux.HandleFunc("POST /tax/capital-gains", taxOnly(s.capitalGains))
	mux.HandleFunc("POST /invest/prices", s.member(s.setPrice))
	mux.HandleFunc("GET /tax/harvest", taxOnly(s.taxPlan(s.harvest)))
	mux.HandleFunc("GET /tax/advance-tax", taxOnly(s.taxPlan(s.advanceTax)))
	mux.HandleFunc("POST /tax/filing-pack", s.filingPack)
	mux.HandleFunc("POST /tax/broker-pnl", s.brokerPnL)
}

// taxPlan runs a read-only planning computation for the caller on the system pool (the engine reads
// rules, which members cannot).
func (s *Server) taxPlan(h func(ctx context.Context, q pgx.Tx, c auth.Caller, day time.Time) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		c, err := auth.Device(ctx, s.Sys, r, s.now())
		if err != nil {
			s.fail(w, err)
			return
		}
		y, m, d := s.now().In(taxplan.IST).Date()
		day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		var out any
		err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
			out, err = h(ctx, tx, c, day)
			return
		})
		if err != nil {
			s.writeFail(w, err)
			return
		}
		writeJSON(w, 200, out)
	}
}

// harvest is the caller's year-end plan today: gains that can be taken with no extra tax and
// losses that would cut this year's tax, each worked out by the capital-gains engine.
func (s *Server) harvest(ctx context.Context, q pgx.Tx, c auth.Caller, day time.Time) (any, error) {
	return taxplan.Plan(ctx, q, c.HouseholdID, c.MemberID, day)
}

// advanceTax is the caller's advance-tax position today: the schedule, the next instalment and the
// tax on capital gains realised so far. No approved schedule is a 409, never a default.
func (s *Server) advanceTax(ctx context.Context, q pgx.Tx, c auth.Caller, day time.Time) (any, error) {
	from, _, _ := tax.ParseFY(tax.FYLabel(day))
	ds, err := tax.LoadDisposals(ctx, q, c.HouseholdID, c.MemberID, from, day)
	if err != nil {
		return nil, err
	}
	st, err := tax.AdvanceTax(ctx, tax.DBRules{Q: q}, day, ds)
	if errors.Is(err, tax.ErrNoRule) {
		return nil, apiErr{409, err.Error()}
	}
	return st, err
}

// setPrice records the caller's price for an instrument: {"isin", "as_of": "2026-03-01",
// "price_paise": "150000"} (a decimal string: unit prices go past the paisa).
func (s *Server) setPrice(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var in struct {
		ISIN       string `json:"isin"`
		AsOf       string `json:"as_of"`
		PricePaise string `json:"price_paise"`
	}
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	on, err := time.Parse("2006-01-02", in.AsOf)
	if err != nil {
		return 0, nil, bad("as_of must be YYYY-MM-DD")
	}
	// Prices are shared market data; the write goes through the system pool.
	err = db.InTx(ctx, s.Sys, func(q pgx.Tx) error { return invest.SetPrice(ctx, q, in.ISIN, on, in.PricePaise) })
	if status, ok := investFailure(err); ok {
		return 0, nil, apiErr{status, err.Error()}
	}
	return 201, map[string]any{"isin": in.ISIN, "as_of": in.AsOf, "price_paise": in.PricePaise}, err
}

// filingPack builds and stores the caller's year-end pack (?fy=2025-26). With ?format=csv the
// answer is the capital-gains schedule as CSV.
func (s *Server) filingPack(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	fy := r.URL.Query().Get("fy")
	if _, _, err := tax.ParseFY(fy); err != nil {
		s.fail(w, bad("fy must look like 2025-26"))
		return
	}
	var p *taxplan.Pack
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		p, err = taxplan.FilingPack(ctx, tx, c.HouseholdID, c.MemberID, fy)
		return
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if r.URL.Query().Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="capital-gains-%s.csv"`, fy))
		w.WriteHeader(201)
		p.WriteScheduleCSV(w)
		return
	}
	writeJSON(w, 201, p)
}

// brokerPnL compares a broker's realised P&L report (csv or workbook) for one demat account with
// the sales worked out here for its legal owner, and opens an inbox item for each difference that
// no difference in method explains.
func (s *Server) brokerPnL(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	u, err := s.readUpload(ctx, c, r)
	if err != nil {
		s.writeFail(w, err)
		return
	}
	fy := r.FormValue("fy")
	if _, _, err := tax.ParseFY(fy); err != nil {
		s.fail(w, bad("fy must look like 2025-26"))
		return
	}
	reg, err := strconv.ParseInt(r.FormValue("account_id"), 10, 64)
	if err != nil {
		s.fail(w, bad("account_id is required"))
		return
	}
	var owner int64
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT can_manage_registry($1)`, reg).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return invest.ErrNotVisible
		}
		return tx.QueryRow(ctx, `SELECT legal_owner_member_id FROM account_registry WHERE id = $1`, reg).Scan(&owner)
	})
	if err != nil {
		s.writeFail(w, err)
		return
	}
	rep, err := pnlreport.Parse(u.name, u.data)
	if err != nil {
		s.fail(w, bad("could not read the P&L report: "+err.Error()))
		return
	}
	var out *taxplan.BrokerRecon
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		out, err = taxplan.ReconcileBroker(ctx, tx, c.HouseholdID, owner, reg, fy, rep)
		return
	})
	if err != nil {
		s.writeFail(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// investFailure maps the investment packages' errors; false means fail() should handle it.
func investFailure(err error) (int, bool) {
	switch {
	case errors.Is(err, invest.ErrBadDocument), errors.Is(err, cas.ErrNotCAS), errors.Is(err, statement.ErrLocked):
		return 400, true
	case errors.Is(err, invest.ErrNotVisible):
		return 404, true
	}
	return 0, false
}

type upload struct {
	name      string
	data      []byte
	passwords []string
}

// readUpload reads the multipart file and the passwords to try on a locked PDF: one sent with the
// upload, then those built from the household's stored identities and the email's hint.
func (s *Server) readUpload(ctx context.Context, c auth.Caller, r *http.Request) (upload, error) {
	var u upload
	if err := r.ParseMultipartForm(auth.MaxBody); err != nil {
		return u, bad("expected multipart form: " + err.Error())
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		return u, bad("file is required")
	}
	defer f.Close()
	if u.data, err = io.ReadAll(f); err != nil {
		return u, err
	}
	u.name = fh.Filename
	if pw := r.FormValue("password"); pw != "" {
		u.passwords = append(u.passwords, pw)
	}
	if statement.IsPDF(u.data) && s.SecretsKey != nil {
		ids, err := secrets.Household(ctx, s.Sys, s.SecretsKey, c.HouseholdID, c.MemberID)
		if err != nil {
			return u, err
		}
		u.passwords = append(u.passwords, secrets.Passwords(r.FormValue("password_hint"), ids...)...)
	}
	return u, nil
}

// memberPAN is the PAN stored for a member, or "" when none is stored or no key is configured.
func (s *Server) memberPAN(ctx context.Context, memberID int64) (string, error) {
	if s.SecretsKey == nil {
		return "", nil
	}
	var sealed []byte
	err := s.Sys.QueryRow(ctx, `SELECT sealed FROM member_secret WHERE member_id = $1`, memberID).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id, err := secrets.Open(s.SecretsKey, memberID, sealed)
	return id.PAN, err
}

func (s *Server) writeFail(w http.ResponseWriter, err error) {
	if status, ok := investFailure(err); ok {
		var ie *invest.IssuesError
		if errors.As(err, &ie) {
			writeJSON(w, status, map[string]any{"error": err.Error(), "issues": ie.Issues})
			return
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	s.fail(w, err)
}

// importContractNotes takes a contract-note file (PDF, XML, workbook, CSV or Markdown) for one demat
// account of the registry. Form: account_id (the registry id), file, password, password_hint.
func (s *Server) importContractNotes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	u, err := s.readUpload(ctx, c, r)
	if err != nil {
		s.writeFail(w, err)
		return
	}
	reg, err := strconv.ParseInt(r.FormValue("account_id"), 10, 64)
	if err != nil {
		s.fail(w, bad("account_id is required"))
		return
	}
	// The caller must manage the demat account: its legal owner, an admin, or a manager.
	var owner int64
	err = db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT can_manage_registry($1)`, reg).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return invest.ErrNotVisible
		}
		return tx.QueryRow(ctx, `SELECT legal_owner_member_id FROM account_registry WHERE id = $1`, reg).Scan(&owner)
	})
	if err != nil {
		s.writeFail(w, err)
		return
	}
	isPDF := statement.IsPDF(u.data)
	var file *contractnote.File
	if isPDF {
		file, err = contractnote.ParsePDF(ctx, u.data, u.passwords, statement.PDFTools{}, s.Docling)
	} else {
		file, err = contractnote.ParseFile(u.name, u.data)
	}
	if err != nil {
		if errors.Is(err, statement.ErrLocked) {
			s.writeFail(w, err)
		} else {
			s.fail(w, bad("could not read the contract note: "+err.Error()))
		}
		return
	}
	pan, err := s.memberPAN(ctx, owner)
	if err != nil {
		s.fail(w, err)
		return
	}
	var res *invest.ContractNoteResult
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		res, err = invest.ImportContractNotes(ctx, tx, invest.ContractNoteRequest{HouseholdID: c.HouseholdID,
			ImporterID: c.MemberID, RegistryID: reg, OwnerPAN: pan, FileName: u.name, Data: u.data, File: file, IsPDF: isPDF})
		return
	})
	if err != nil {
		s.writeFail(w, err)
		return
	}
	writeJSON(w, 201, res)
}

// importCAS takes the caller's own mutual-fund CAS (CAMS / KFintech). Tax is per legal owner, so a
// member imports their own statement; the PAN on it must match the one stored for them.
func (s *Server) importCAS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	u, err := s.readUpload(ctx, c, r)
	if err != nil {
		s.writeFail(w, err)
		return
	}
	st, _, err := cas.Read(ctx, u.data, u.passwords, statement.PDFTools{})
	if err != nil {
		if _, ok := investFailure(err); ok {
			s.writeFail(w, err)
		} else {
			s.fail(w, bad("could not read the CAS: "+err.Error()))
		}
		return
	}
	pan, err := s.memberPAN(ctx, c.MemberID)
	if err != nil {
		s.fail(w, err)
		return
	}
	var res *invest.CASResult
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		res, err = invest.ImportCAS(ctx, tx, invest.CASRequest{HouseholdID: c.HouseholdID, ImporterID: c.MemberID,
			OwnerID: c.MemberID, OwnerPAN: pan, FileName: u.name, Data: u.data, Statement: st})
		return
	})
	if err != nil {
		s.writeFail(w, err)
		return
	}
	writeJSON(w, 201, res)
}

// holdings lists the caller's holdings per pool and instrument at FIFO cost.
func (s *Server) holdings(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	type holding struct {
		PoolID       int64   `json:"pool_id"`
		Pool         string  `json:"pool"`
		InstrumentID int64   `json:"instrument_id"`
		ISIN         *string `json:"isin"`
		Symbol       *string `json:"symbol"`
		Name         string  `json:"name"`
		Qty          string  `json:"qty"`
		CostPaise    int64   `json:"cost_paise"`
	}
	rows, err := tx.Query(ctx, `SELECT h.pool_id, p.label, h.instrument_id, h.isin, h.symbol, h.name, h.qty::text, h.cost_paise
		FROM v_holdings h JOIN holding_pool p ON p.id = h.pool_id ORDER BY p.label, h.name`)
	if err != nil {
		return 0, nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (holding, error) {
		var h holding
		err := r.Scan(&h.PoolID, &h.Pool, &h.InstrumentID, &h.ISIN, &h.Symbol, &h.Name, &h.Qty, &h.CostPaise)
		return h, err
	})
	if out == nil {
		out = []holding{}
	}
	return 200, out, err
}

// capitalGains runs the capital-gains engine for the caller over a financial year (?fy=2025-26)
// and stores the run with its inputs hash, rule versions and trace.
func (s *Server) capitalGains(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := auth.Device(ctx, s.Sys, r, s.now())
	if err != nil {
		s.fail(w, err)
		return
	}
	fy := r.URL.Query().Get("fy")
	if _, _, err := tax.ParseFY(fy); err != nil {
		s.fail(w, bad("fy must look like 2025-26"))
		return
	}
	var run *tax.Run
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		run, err = tax.RunCapitalGains(ctx, tx, c.HouseholdID, c.MemberID, fy)
		return
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 201, run)
}

// fundsView: a broker funds account line by line, with the broker's reported balances against the
// books (the funds card's "See the lines").
func (s *Server) fundsView(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	v, err := invest.ViewFunds(ctx, tx, id)
	if errors.Is(err, invest.ErrNoFunds) {
		return 0, nil, apiErr{404, "no such funds account"}
	}
	if err != nil {
		return 0, nil, err
	}
	return 200, v, nil
}
