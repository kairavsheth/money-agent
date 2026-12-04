package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kairavsheth/money-agent/backend/api"
)

func TestHealthUnsigned(t *testing.T) {
	h := (&api.Server{}).Handler()
	for _, path := range []string{"/health", "/healthz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
}
