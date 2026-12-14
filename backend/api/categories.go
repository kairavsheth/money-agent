package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/categories"
)

// The family's category list (backend/categories, migration 320). Anyone in the household sees it
// and adds to it; renaming, moving, hiding and merging change every member's categories, so only
// the admin does those.
//
//	GET  /categories/manage                    every category, hidden ones too, with its class and use
//	POST /categories {kind, parent?, name, class?}   kind spend | income | invest
//	POST /categories/{id}/rename {parent?, name}     admin; "" parent is top level
//	POST /categories/{id}/hide, /show                admin
//	POST /categories/{id}/merge {into}               admin; moves every payment, then closes it
//	POST /categories/groups/rename {group, parent?, name}   admin; a group ("Expenses:Food") and all in it
//	POST /categories/groups/hide|show {group}               admin
//
// A spend's class (spend or obligation for analytics) is set with POST /spending/classes.
func (s *Server) categoryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /categories/manage", s.system(s.categoriesManage))
	mux.HandleFunc("POST /categories", s.system(s.categoryAdd))
	mux.HandleFunc("POST /categories/{id}/rename", s.system(s.admin(s.categoryRename)))
	mux.HandleFunc("POST /categories/{id}/hide", s.system(s.admin(s.categoryHide(true))))
	mux.HandleFunc("POST /categories/{id}/show", s.system(s.admin(s.categoryHide(false))))
	mux.HandleFunc("POST /categories/{id}/merge", s.system(s.admin(s.categoryMerge)))
	mux.HandleFunc("POST /categories/groups/rename", s.system(s.admin(s.groupRename)))
	mux.HandleFunc("POST /categories/groups/hide", s.system(s.admin(s.groupHide(true))))
	mux.HandleFunc("POST /categories/groups/show", s.system(s.admin(s.groupHide(false))))
}

type groupReq struct {
	Group  string `json:"group"`
	Parent string `json:"parent"`
	Name   string `json:"name"`
}

func (s *Server) groupRename(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var in groupReq
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	g, err := categories.RenameGroup(ctx, tx, c.HouseholdID, c.MemberID, in.Group, in.Parent, in.Name)
	if err != nil {
		return 0, nil, categoryErr(err)
	}
	return 200, map[string]any{"group": g, "done": "Now " + g.Label + " for everyone"}, nil
}

func (s *Server) groupHide(hide bool) systemHandler {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		var in groupReq
		if err := decode(r, &in); err != nil {
			return 0, nil, err
		}
		if err := categories.SetGroupHidden(ctx, tx, c.HouseholdID, in.Group, hide, s.now()); err != nil {
			return 0, nil, categoryErr(err)
		}
		return 200, map[string]any{"group": in.Group, "hidden": hide}, nil
	}
}

func categoryErr(err error) error {
	switch {
	case errors.Is(err, categories.ErrInvalid):
		return bad(strings.TrimPrefix(err.Error(), categories.ErrInvalid.Error()+": "))
	case errors.Is(err, categories.ErrNotFound):
		return apiErr{404, "no such category"}
	}
	return err
}

func (s *Server) categoriesManage(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	list, err := categories.List(ctx, tx, c.HouseholdID, s.now())
	if err != nil {
		return 0, nil, err
	}
	if list == nil {
		list = []categories.Category{}
	}
	var role string
	if err := tx.QueryRow(ctx, `SELECT role FROM member WHERE id = $1`, c.MemberID).Scan(&role); err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"categories": list, "groups": categories.Groups(list), "can_manage": role == "admin"}, nil
}

func (s *Server) categoryAdd(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	var in struct {
		Kind   string `json:"kind"`
		Parent string `json:"parent"`
		Name   string `json:"name"`
		Class  string `json:"class"`
	}
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	cat, err := categories.Add(ctx, tx, c.HouseholdID, c.MemberID, in.Kind, in.Parent, in.Name, in.Class)
	if err != nil {
		return 0, nil, categoryErr(err)
	}
	return 200, map[string]any{"category": cat, "done": "Added " + cat.Label + " for the whole family"}, nil
}

func (s *Server) categoryRename(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	cat, err := categories.Rename(ctx, tx, c.HouseholdID, c.MemberID, id, in.Parent, in.Name)
	if err != nil {
		return 0, nil, categoryErr(err)
	}
	return 200, map[string]any{"category": cat, "done": "Now " + cat.Label + " for everyone"}, nil
}

func (s *Server) categoryHide(hide bool) systemHandler {
	return func(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
		id, err := pathID(r)
		if err != nil {
			return 0, nil, err
		}
		cat, err := categories.SetHidden(ctx, tx, c.HouseholdID, id, hide, s.now())
		if err != nil {
			return 0, nil, categoryErr(err)
		}
		done := cat.Label + " is back in everyone's list"
		if hide {
			done = cat.Label + " is hidden; payments filed under it keep it"
		}
		return 200, map[string]any{"category": cat, "done": done}, nil
	}
}

func (s *Server) categoryMerge(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var in struct {
		Into int64 `json:"into"`
	}
	if err := decode(r, &in); err != nil || in.Into == 0 {
		return 0, nil, bad("into is the category to merge into")
	}
	res, err := categories.Merge(ctx, tx, c.HouseholdID, c.MemberID, id, in.Into, s.now())
	if err != nil {
		return 0, nil, categoryErr(err)
	}
	return 200, map[string]any{"into": res.Into, "payments_moved": res.Moved,
		"done": "Merged into " + res.Into.Label}, nil
}
