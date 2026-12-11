package api

import (
	"context"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/secrets"
)

// My details: the name, date of birth, PAN and mobile number banks build statement passwords from.
// They are write-only from the app: a member can set or replace them, and clear one, but the API
// never sends a value back. It answers only which are set, with the last two characters of the PAN
// and the mobile so the member can tell which one is stored.

type detailField struct {
	Set  bool   `json:"set"`
	Hint string `json:"hint,omitempty"` // e.g. "••••••••3F"; never the whole value
}

type detailsView struct {
	Configured bool        `json:"configured"` // false: the server has no SECRETS_KEY, saving fails
	LegalName  detailField `json:"legal_name"`
	DOB        detailField `json:"dob"`
	PAN        detailField `json:"pan"`
	Mobile     detailField `json:"mobile"`
}

func (s *Server) detailsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /me/details", s.member(s.getDetails))
	mux.HandleFunc("PUT /me/details", s.member(s.putDetails))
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

func viewOf(id secrets.Identity) detailsView {
	return detailsView{Configured: true, LegalName: detailField{Set: id.LegalName != ""}, DOB: detailField{Set: id.DOB != ""},
		PAN: tail(id.PAN), Mobile: tail(id.Mobile)}
}

func (s *Server) getDetails(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	if s.SecretsKey == nil {
		return 200, detailsView{}, nil
	}
	id, _, err := secrets.Get(ctx, s.Sys, s.SecretsKey, c.MemberID)
	if err != nil {
		return 0, nil, err
	}
	return 200, viewOf(id), nil
}

// putDetails changes only what is sent: an empty or missing field keeps the stored value, and a field
// named in clear is removed.
func (s *Server) putDetails(ctx context.Context, _ pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	var req struct {
		LegalName string   `json:"legal_name"`
		DOB       string   `json:"dob"`
		PAN       string   `json:"pan"`
		Mobile    string   `json:"mobile"`
		Clear     []string `json:"clear"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if s.SecretsKey == nil {
		return 0, nil, apiErr{503, "the server can't store details yet (SECRETS_KEY is not set)"}
	}
	for _, f := range req.Clear {
		if !slices.Contains([]string{"legal_name", "dob", "pan", "mobile"}, f) {
			return 0, nil, bad("unknown field to clear: " + f)
		}
	}
	id, _, err := secrets.Get(ctx, s.Sys, s.SecretsKey, c.MemberID)
	if err != nil {
		return 0, nil, err
	}
	set := func(dst *string, v, name string) {
		if slices.Contains(req.Clear, name) {
			*dst = ""
		} else if v != "" {
			*dst = v
		}
	}
	set(&id.LegalName, req.LegalName, "legal_name")
	set(&id.DOB, req.DOB, "dob")
	set(&id.PAN, req.PAN, "pan")
	set(&id.Mobile, req.Mobile, "mobile")
	if id, err = id.Normalize(); err != nil {
		return 0, nil, bad(err.Error())
	}
	if req.Mobile != "" && len(id.Mobile) != 10 {
		return 0, nil, bad("mobile number must have 10 digits")
	}
	if err := secrets.Save(ctx, s.Sys, s.SecretsKey, c.MemberID, id); err != nil {
		return 0, nil, err
	}
	return 200, viewOf(id), nil
}
