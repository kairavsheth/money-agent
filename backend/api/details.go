package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/secrets"
)

// My details: the name, date of birth, PAN, mobile number and bank customer IDs banks build statement
// passwords from. They are write-only from the app: a member can set or replace them, and clear one,
// but the API never sends a value back. It answers only which are set, with the last two characters
// of the PAN, the mobile and each customer ID so the member can tell which one is stored.
//
// The same page lists the statement passwords the member chose to remember (sender and account, never
// the password; each can be forgotten), and for the admin the household's account holders who don't
// use the app (an HUF, a grandparent), whose details are kept the same write-only way.

type detailField struct {
	Set  bool   `json:"set"`
	Hint string `json:"hint,omitempty"` // e.g. "••••••••3F"; never the whole value
}

type customerIDField struct {
	Bank string `json:"bank"`
	Hint string `json:"hint,omitempty"`
}

type identityView struct {
	LegalName   detailField       `json:"legal_name"`
	DOB         detailField       `json:"dob"`
	PAN         detailField       `json:"pan"`
	Mobile      detailField       `json:"mobile"`
	CustomerIDs []customerIDField `json:"customer_ids"`
}

type holderView struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	identityView
}

type detailsView struct {
	Configured bool `json:"configured"` // false: the server has no SECRETS_KEY, saving fails
	identityView
	// Remembered: statement passwords this member chose to keep (never the password itself).
	Remembered []secrets.SavedPassword `json:"remembered"`
	// Holders: account holders who don't use the app; only the admin gets them and may edit them.
	CanManageHolders bool         `json:"can_manage_holders"`
	Holders          []holderView `json:"holders"`
}

func (s *Server) detailsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /me/details", s.member(s.getDetails))
	mux.HandleFunc("PUT /me/details", s.member(s.putDetails))
	mux.HandleFunc("DELETE /me/passwords/{id}", s.member(s.forgetPassword))
	mux.HandleFunc("POST /household/holders", s.member(s.putHolder))
	mux.HandleFunc("PUT /household/holders/{id}", s.member(s.putHolder))
	mux.HandleFunc("DELETE /household/holders/{id}", s.member(s.deleteHolder))
}

func tail(v string) detailField {
	if v == "" {
		return detailField{}
	}
	r := []rune(v)
	if len(r) <= 4 {
		return detailField{Set: true}
	}
	return detailField{Set: true, Hint: "••••" + string(r[len(r)-2:])}
}

func viewOf(id secrets.Identity) identityView {
	v := identityView{LegalName: detailField{Set: id.LegalName != ""}, DOB: detailField{Set: id.DOB != ""},
		PAN: tail(id.PAN), Mobile: tail(id.Mobile), CustomerIDs: []customerIDField{}}
	for _, c := range id.CustomerIDs {
		v.CustomerIDs = append(v.CustomerIDs, customerIDField{Bank: c.Bank, Hint: tail(c.ID).Hint})
	}
	return v
}

// detailsOf is the page as one member sees it.
func (s *Server) detailsOf(ctx context.Context, c auth.Caller) (detailsView, error) {
	out := detailsView{identityView: identityView{CustomerIDs: []customerIDField{}}, Remembered: []secrets.SavedPassword{},
		Holders: []holderView{}}
	if s.SecretsKey == nil {
		return out, nil
	}
	id, _, err := secrets.Get(ctx, s.Sys, s.SecretsKey, c.MemberID)
	if err != nil {
		return out, err
	}
	out.Configured, out.identityView = true, viewOf(id)
	if out.Remembered, err = secrets.SavedPasswords(ctx, s.Sys, c.MemberID); err != nil {
		return out, err
	}
	if c.IsAdmin {
		out.CanManageHolders = true
		hs, err := secrets.Holders(ctx, s.Sys, s.SecretsKey, c.HouseholdID)
		if err != nil {
			return out, err
		}
		for _, h := range hs {
			out.Holders = append(out.Holders, holderView{ID: h.ID, Name: h.Name, identityView: viewOf(h.Identity)})
		}
	}
	return out, nil
}

func (s *Server) getDetails(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	v, err := s.detailsOf(ctx, c)
	return 200, v, err
}

// detailsUpdate changes only what is sent: an empty or missing field keeps the stored value, and a
// field named in clear is removed ("customer_id:<bank>" removes one bank's ID). A customer ID sent for
// a bank replaces that bank's.
type detailsUpdate struct {
	LegalName   string               `json:"legal_name"`
	DOB         string               `json:"dob"`
	PAN         string               `json:"pan"`
	Mobile      string               `json:"mobile"`
	CustomerIDs []secrets.CustomerID `json:"customer_ids"`
	Clear       []string             `json:"clear"`
}

func (u detailsUpdate) apply(id secrets.Identity) (secrets.Identity, error) {
	for _, f := range u.Clear {
		if !slices.Contains([]string{"legal_name", "dob", "pan", "mobile"}, f) && !strings.HasPrefix(f, "customer_id:") {
			return id, bad("unknown field to clear: " + f)
		}
	}
	set := func(dst *string, v, name string) {
		if slices.Contains(u.Clear, name) {
			*dst = ""
		} else if v != "" {
			*dst = v
		}
	}
	set(&id.LegalName, u.LegalName, "legal_name")
	set(&id.DOB, u.DOB, "dob")
	set(&id.PAN, u.PAN, "pan")
	set(&id.Mobile, u.Mobile, "mobile")
	for _, f := range u.Clear {
		if bank, ok := strings.CutPrefix(f, "customer_id:"); ok {
			id.SetCustomerID(bank, "")
		}
	}
	for _, c := range u.CustomerIDs {
		cid := strings.Join(strings.Fields(c.ID), "")
		if cid == "" {
			continue
		}
		if strings.TrimSpace(c.Bank) == "" {
			return id, bad("say which bank the customer ID is for")
		}
		id.SetCustomerID(c.Bank, cid)
	}
	id, err := id.Normalize()
	if err != nil {
		return id, bad(err.Error())
	}
	if u.Mobile != "" && len(id.Mobile) != 10 {
		return id, bad("mobile number must have 10 digits")
	}
	return id, nil
}

func (s *Server) putDetails(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var req detailsUpdate
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if s.SecretsKey == nil {
		return 0, nil, apiErr{503, "the server can't store details yet (SECRETS_KEY is not set)"}
	}
	id, _, err := secrets.Get(ctx, s.Sys, s.SecretsKey, c.MemberID)
	if err != nil {
		return 0, nil, err
	}
	if id, err = req.apply(id); err != nil {
		return 0, nil, err
	}
	if err := secrets.Save(ctx, s.Sys, s.SecretsKey, c.MemberID, id); err != nil {
		return 0, nil, err
	}
	v, err := s.detailsOf(ctx, c)
	return 200, v, err
}

// forgetPassword: DELETE /me/passwords/{id}, one of the caller's remembered statement passwords.
func (s *Server) forgetPassword(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := secrets.Forget(ctx, s.Sys, c.MemberID, id); err != nil {
		return 0, nil, apiErr{404, err.Error()}
	}
	v, err := s.detailsOf(ctx, c)
	return 200, v, err
}

// putHolder: POST /household/holders adds an account holder who doesn't use the app, PUT
// /household/holders/{id} renames one or changes their details ({"name", plus the My details
// fields}). Admin only.
func (s *Server) putHolder(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	if !c.IsAdmin {
		return 0, nil, apiErr{403, "only the household admin keeps other account holders' details"}
	}
	var req struct {
		Name string `json:"name"`
		detailsUpdate
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if s.SecretsKey == nil {
		return 0, nil, apiErr{503, "the server can't store details yet (SECRETS_KEY is not set)"}
	}
	h := secrets.Holder{Name: req.Name}
	if r.PathValue("id") != "" {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		hs, err := secrets.Holders(ctx, s.Sys, s.SecretsKey, c.HouseholdID)
		if err != nil {
			return 0, nil, err
		}
		i := slices.IndexFunc(hs, func(h secrets.Holder) bool { return h.ID == id })
		if i < 0 {
			return 0, nil, apiErr{404, "account holder not found"}
		}
		h = hs[i]
		if strings.TrimSpace(req.Name) != "" {
			h.Name = req.Name
		}
	}
	var err error
	if h.Identity, err = req.apply(h.Identity); err != nil {
		return 0, nil, err
	}
	if strings.TrimSpace(h.Name) == "" {
		return 0, nil, bad("give the account holder a name")
	}
	if _, err := secrets.SaveHolder(ctx, s.Sys, s.SecretsKey, c.HouseholdID, c.MemberID, h); err != nil {
		if errors.Is(err, secrets.ErrHolderExists) {
			return 0, nil, apiErr{409, err.Error()}
		}
		return 0, nil, err
	}
	v, err := s.detailsOf(ctx, c)
	return 200, v, err
}

// deleteHolder: DELETE /household/holders/{id}. Admin only.
func (s *Server) deleteHolder(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	if !c.IsAdmin {
		return 0, nil, apiErr{403, "only the household admin keeps other account holders' details"}
	}
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := secrets.DeleteHolder(ctx, s.Sys, c.HouseholdID, id); err != nil {
		return 0, nil, apiErr{404, err.Error()}
	}
	v, err := s.detailsOf(ctx, c)
	return 200, v, err
}
