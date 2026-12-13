package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/medical"
)

// medicalRoutes: medical bills, health-insurance claims and the emergency list (L1), open to every
// member of the household. They run on the owner role, scoped to the caller's household.
func (s *Server) medicalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /medical/claims", s.system(s.listClaims))
	mux.HandleFunc("POST /medical/claims", s.system(s.addClaim))
	mux.HandleFunc("PATCH /medical/claims/{id}", s.system(s.updateClaim))
	mux.HandleFunc("POST /medical/claims/{id}/answer", s.system(s.answerClaim))
	mux.HandleFunc("GET /emergency", s.system(s.listEmergency))
	mux.HandleFunc("POST /emergency/items", s.system(s.addEmergency))
	mux.HandleFunc("PATCH /emergency/items/{id}", s.system(s.updateEmergency))
	mux.HandleFunc("DELETE /emergency/items/{id}", s.system(s.removeEmergency))
}

func medicalErr(err error) error {
	switch {
	case errors.Is(err, medical.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, medical.ErrInvalid):
		return apiErr{400, err.Error()}
	}
	return err
}

type memberName struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func medicalMembers(ctx context.Context, tx pgx.Tx, hh int64) ([]memberName, error) {
	rows, err := tx.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (memberName, error) {
		var m memberName
		return m, r.Scan(&m.ID, &m.Name)
	})
}

// listClaims: GET /medical/claims: the household's claims and hospital bills.
func (s *Server) listClaims(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	list, err := medical.Claims(ctx, tx, c.HouseholdID)
	return 200, map[string]any{"claims": list}, err
}

// addClaim: POST /medical/claims {claim_ref?, insurer, patient, hospital, kind, status?, treated_on, *_paise}.
func (s *Server) addClaim(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var in medical.ClaimInput
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	cl, err := medical.AddClaim(ctx, tx, c.HouseholdID, c.MemberID, in, s.now())
	if err != nil {
		return 0, nil, medicalErr(err)
	}
	return 201, cl, nil
}

// updateClaim: PATCH /medical/claims/{id}: status, amounts, names; the money owed follows.
func (s *Server) updateClaim(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in medical.ClaimInput
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	cl, err := medical.UpdateClaim(ctx, tx, c.HouseholdID, c.MemberID, id, in, s.now())
	if err != nil {
		return 0, nil, medicalErr(err)
	}
	return 200, cl, nil
}

// answerClaim: POST /medical/claims/{id}/answer {answer: claim|cashless|no}: a hospital payment asked about.
func (s *Server) answerClaim(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in struct {
		Answer string `json:"answer"`
	}
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	cl, err := medical.AnswerBill(ctx, tx, c.HouseholdID, id, in.Answer, s.now())
	if err != nil {
		return 0, nil, medicalErr(err)
	}
	return 200, cl, nil
}

// listEmergency: GET /emergency: the household's emergency list, with the members and item kinds.
func (s *Server) listEmergency(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	items, err := medical.Items(ctx, tx, c.HouseholdID)
	if err != nil {
		return 0, nil, err
	}
	members, err := medicalMembers(ctx, tx, c.HouseholdID)
	return 200, map[string]any{"items": items, "members": members, "kinds": medical.ItemKinds}, err
}

func (s *Server) addEmergency(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var in medical.ItemInput
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	it, err := medical.AddItem(ctx, tx, c.HouseholdID, c.MemberID, in)
	if err != nil {
		return 0, nil, medicalErr(err)
	}
	return 201, it, nil
}

func (s *Server) updateEmergency(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in medical.ItemInput
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	it, err := medical.UpdateItem(ctx, tx, c.HouseholdID, c.MemberID, id, in)
	if err != nil {
		return 0, nil, medicalErr(err)
	}
	return 200, it, nil
}

// removeEmergency: DELETE /emergency/items/{id}: an added item is deleted, a found one hidden.
func (s *Server) removeEmergency(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := medical.RemoveItem(ctx, tx, c.HouseholdID, c.MemberID, id); err != nil {
		return 0, nil, medicalErr(err)
	}
	return 200, map[string]any{"done": "Removed"}, nil
}
