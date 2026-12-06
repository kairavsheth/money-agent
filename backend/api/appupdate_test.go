package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kairavsheth/money-agent/backend/api"
	"github.com/kairavsheth/money-agent/backend/storage"
)

type presigned struct{ storage.Local }

func (presigned) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://bucket.example/" + key + "?sig=x", nil
}

func TestAppUpdate(t *testing.T) {
	ctx := context.Background()
	local := storage.Local{Dir: t.TempDir()}
	get := func(h http.Handler, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	h := (&api.Server{AppFiles: local}).Handler()
	if rec := get(h, "/app/latest.json"); rec.Code != 404 {
		t.Fatalf("no release: %d", rec.Code)
	}
	if rec := get(h, "/app"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "No release") {
		t.Fatalf("page without release: %d %s", rec.Code, rec.Body)
	}

	local.Put(ctx, "app/money-agent-1.2.0.apk", []byte("apk bytes"))
	local.Put(ctx, "app/latest.json", []byte(`{"version_code":42,"version_name":"1.2.0","apk":"app/money-agent-1.2.0.apk","sha256":"ab","size":9}`))

	rec := get(h, "/app/latest.json")
	var rel api.AppRelease
	if err := json.Unmarshal(rec.Body.Bytes(), &rel); err != nil || rec.Code != 200 {
		t.Fatalf("latest: %d %s", rec.Code, rec.Body)
	}
	if rel.VersionCode != 42 || rel.URL != "/app/download" || rel.SHA256 != "ab" {
		t.Errorf("latest = %+v", rel)
	}
	if rec := get(h, "/app/download"); rec.Code != 200 || rec.Body.String() != "apk bytes" {
		t.Errorf("local download: %d %q", rec.Code, rec.Body)
	}
	if rec := get(h, "/app"); !strings.Contains(rec.Body.String(), "Version 1.2.0") {
		t.Errorf("page: %s", rec.Body)
	}

	h = (&api.Server{AppFiles: presigned{local}}).Handler()
	rec = get(h, "/app/download")
	if rec.Code != 302 || rec.Header().Get("Location") != "https://bucket.example/app/money-agent-1.2.0.apk?sig=x" {
		t.Errorf("presigned download: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	local.Put(ctx, "app/latest.json", []byte(`{"version_code":43,"apk":"../secret"}`))
	if rec := get(h, "/app/download"); rec.Code < 500 {
		t.Errorf("bad apk key served: %d", rec.Code)
	}
}
