package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/household"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

func TestPairAndCall(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var code string
	if err := db.InTx(ctx, d.Sys, func(tx pgx.Tx) error {
		hh, dad, err := household.Create(ctx, tx, "Test", "Dad")
		if err != nil {
			return err
		}
		code, err = household.CreateInvite(ctx, tx, hh, nil, household.InviteRequest{MemberID: &dad})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Sys: d.Sys, App: d.App}).Handler())
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "k.json")
	var out bytes.Buffer
	if err := run([]string{"pair", "-key", key, "-url", srv.URL, "-code", code}, nil, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{"get", "-key", key, "/external/status"}, nil, &out); err != nil || !strings.Contains(out.String(), `"counts":[]`) {
		t.Fatalf("status: %v %s", err, out.String())
	}
	out.Reset()
	if err := run([]string{"post", "-key", key, "/external/answers", "-"}, strings.NewReader(`{"answers":[{"id":99,"answer":{}}]}`), &out); err != nil ||
		!strings.Contains(out.String(), "rejected") {
		t.Fatalf("answers: %v %s", err, out.String())
	}
}
