package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/ais"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ingest/statement"
	"github.com/kairavsheth/money-agent/backend/invtrack"
	"github.com/kairavsheth/money-agent/backend/tax"
)

// SIPs, dividends, IPO money and the AIS cross-check (N3): the member's own, found from their mail,
// SMS, statements and CAS. Taps on the cards land here; each checks the row is the caller's.
func (s *Server) n3Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /invest/income", s.taxCall(s.investIncome))
	mux.HandleFunc("POST /invest/sips/{id}/stop", s.taxCall(s.stopSIP))
	mux.HandleFunc("POST /invest/sips/{id}/paid", s.taxCall(s.sipPaid))
	mux.HandleFunc("POST /invest/dividends/{id}/yes", s.taxCall(s.dividendAnswer(true)))
	mux.HandleFunc("POST /invest/dividends/{id}/no", s.taxCall(s.dividendAnswer(false)))
	mux.HandleFunc("POST /invest/dividends/{id}/not-mine", s.taxCall(s.dividendNotMine))
	mux.HandleFunc("POST /invest/ipos/{id}/released", s.taxCall(s.ipoReleased))
	mux.HandleFunc("POST /invest/ipos/{id}/withdrawn", s.taxCall(s.ipoWithdrawn))
	mux.HandleFunc("GET /tax/ais", s.taxCall(s.aisSummary))
	mux.HandleFunc("POST /tax/ais", s.importAIS)
	mux.HandleFunc("POST /tax/ais/checks/{id}", s.taxCall(s.aisAnswer))
}

func n3Err(err error) error {
	switch {
	case errors.Is(err, invtrack.ErrNotFound), errors.Is(err, ais.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, invtrack.ErrDecided):
		return apiErr{409, err.Error()}
	case errors.Is(err, ais.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return err
}

// investIncome: GET /invest/income?fy=2026-27: the caller's SIPs, the year's dividends, recent IPOs
// and the year's AIS checks.
func (s *Server) investIncome(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	fy := r.URL.Query().Get("fy")
	if fy == "" {
		fy = tax.FYLabel(day)
	}
	from, to, err := tax.ParseFY(fy)
	if err != nil {
		return 0, nil, bad("fy must look like 2025-26")
	}
	o, err := invtrack.Load(ctx, tx, c.HouseholdID, c.MemberID, from, to, day)
	if err != nil {
		return 0, nil, err
	}
	a, err := ais.Load(ctx, tx, c.HouseholdID, c.MemberID, fy)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"fy": fy, "sips": o.SIPs, "sip_monthly_paise": o.SIPMonthlyPaise, "dividends": o.Dividends,
		"dividend_gross_paise": o.DividendGrossPaise, "dividend_tds_paise": o.DividendTDSPaise, "ipos": o.IPOs, "ais": a}, nil
}

func (s *Server) stopSIP(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := invtrack.StopSIP(ctx, tx, c.HouseholdID, c.MemberID, id, s.now()); err != nil {
		return 0, nil, n3Err(err)
	}
	return 200, map[string]any{"done": "Marked stopped; I won't expect it"}, nil
}

// sipPaid: POST /invest/sips/{id}/paid {due_on}: the month's instalment went through after all.
func (s *Server) sipPaid(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		DueOn string `json:"due_on"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	due, err := time.Parse("2006-01-02", req.DueOn)
	if err != nil {
		return 0, nil, bad("due_on must be YYYY-MM-DD")
	}
	if err := invtrack.SIPWentThrough(ctx, tx, c.HouseholdID, c.MemberID, id, due); err != nil {
		return 0, nil, n3Err(err)
	}
	return 200, map[string]any{"done": "Noted as paid"}, nil
}

func (s *Server) dividendAnswer(yes bool) taxHandler {
	return func(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		done, err := invtrack.AnswerDividend(ctx, tx, c.HouseholdID, c.MemberID, id, yes, s.now())
		if err != nil {
			return 0, nil, n3Err(err)
		}
		return 200, map[string]any{"done": done}, nil
	}
}

func (s *Server) dividendNotMine(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := invtrack.DividendNotMine(ctx, tx, c.HouseholdID, c.MemberID, id); err != nil {
		return 0, nil, n3Err(err)
	}
	return 200, map[string]any{"done": "Won't expect it"}, nil
}

func (s *Server) ipoReleased(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := invtrack.IPOReleasedNow(ctx, tx, c.HouseholdID, c.MemberID, id, s.now()); err != nil {
		return 0, nil, n3Err(err)
	}
	return 200, map[string]any{"done": "Noted: the money is free"}, nil
}

func (s *Server) ipoWithdrawn(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := invtrack.IPOWithdrawn(ctx, tx, c.HouseholdID, c.MemberID, id, s.now()); err != nil {
		return 0, nil, n3Err(err)
	}
	return 200, map[string]any{"done": "Noted as withdrawn"}, nil
}

func (s *Server) aisSummary(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	fy := r.URL.Query().Get("fy")
	if fy == "" {
		fy = tax.FYLabel(day.AddDate(-1, 0, 0)) // the AIS that matters most is last year's
	}
	if _, _, err := tax.ParseFY(fy); err != nil {
		return 0, nil, bad("fy must look like 2025-26")
	}
	out, err := ais.Load(ctx, tx, c.HouseholdID, c.MemberID, fy)
	return 200, out, err
}

// aisAnswer: POST /tax/ais/checks/{id} {"right": "ais"|"ours"}.
func (s *Server) aisAnswer(ctx context.Context, tx pgx.Tx, c auth.Caller, day time.Time, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Right string `json:"right"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	done, err := ais.Answer(ctx, tx, c.HouseholdID, c.MemberID, id, req.Right)
	if err != nil {
		return 0, nil, n3Err(err)
	}
	return 200, map[string]any{"done": done}, nil
}

// importAIS: POST /tax/ais (multipart: file, password, password_hint): the caller's AIS PDF (or its
// text); the caller's own details open it (PAN in lower case and date of birth).
func (s *Server) importAIS(w http.ResponseWriter, r *http.Request) {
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
	text := u.data
	if statement.IsPDF(u.data) {
		if text, _, err = (statement.PDFTools{}).PDFText(ctx, u.data, u.passwords); errors.Is(err, statement.ErrLocked) {
			s.fail(w, bad("the AIS is password-protected and none of the passwords opened it (it is your PAN in lower case followed by your date of birth as DDMMYYYY)"))
			return
		} else if err != nil {
			s.fail(w, bad("could not read the AIS: "+err.Error()))
			return
		}
	}
	st, err := ais.Parse(text)
	if err != nil {
		s.fail(w, bad("could not read the AIS: "+err.Error()))
		return
	}
	var res *ais.ImportResult
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		res, err = ais.Import(ctx, tx, c.HouseholdID, c.MemberID, u.data, nil, st, s.now())
		return
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, 201, res)
}
