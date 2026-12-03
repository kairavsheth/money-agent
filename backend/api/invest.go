package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invest"
	"github.com/kairavsheth/money-agent/backend/invest/cas"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/secrets"
	"github.com/kairavsheth/money-agent/backend/tax"
)

// Investments (P5): contract notes into a demat account, mutual-fund CAS statements, holdings at
// FIFO cost, and capital-gains tax runs. Imports write on the system pool once the caller's right
// to the account (or to their own investments) has been checked under row-level security.
func (s *Server) investRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /invest/contract-notes", s.importContractNotes)
	mux.HandleFunc("POST /invest/cas", s.importCAS)
	mux.HandleFunc("GET /invest/holdings", s.member(s.holdings))
	mux.HandleFunc("POST /tax/capital-gains", s.capitalGains)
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
