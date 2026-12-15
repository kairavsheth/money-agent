package api

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/telemetry"
)

func (s *Server) telemetryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /telemetry", s.member(s.telemetryConfig))
}

// telemetryConfig tells the phone where to send its usage events and crashes: PostHog's
// project key (write-only) and host, or nothing when telemetry is off. The phone identifies
// itself as telemetry.Member(id), the same id the backend's errors use.
func (s *Server) telemetryConfig(_ context.Context, _ pgx.Tx, c auth.Caller, _ *http.Request) (int, any, error) {
	key, host := telemetry.PublicConfig()
	return 200, map[string]any{
		"key": key, "host": host,
		"distinct_id": telemetry.Member(c.MemberID), "household_id": c.HouseholdID,
	}, nil
}
