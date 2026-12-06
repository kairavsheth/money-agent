package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/storage"
)

// The Android app is sideloaded (it reads bank SMS, which the Play Store won't allow), so it updates
// itself from here. CI uploads each tagged release's signed APK and app/latest.json to the bucket;
// the app asks GET /app/latest.json on launch and downloads GET /app/download when the version code
// is newer. Both are public: the APK holds no secrets and a new phone needs it before it can register.

// AppFiles reads the app's release files from the bucket.
type AppFiles interface {
	Get(ctx context.Context, key string) ([]byte, map[string]string, error)
}

const appManifestKey = "app/latest.json"

// AppRelease is app/latest.json as CI writes it.
type AppRelease struct {
	VersionCode int    `json:"version_code"`
	VersionName string `json:"version_name"`
	APK         string `json:"apk"` // bucket key of the APK, under app/
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	Published   string `json:"published,omitempty"`
	URL         string `json:"url,omitempty"` // filled in by the backend: where to download it
}

func (s *Server) appRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /app/latest.json", s.appLatest)
	mux.HandleFunc("GET /app/download", s.appDownload)
	mux.HandleFunc("GET /app", s.appPage)
}

func (s *Server) latestRelease(ctx context.Context) (*AppRelease, error) {
	if s.AppFiles == nil {
		return nil, storage.ErrNotFound
	}
	b, _, err := s.AppFiles.Get(ctx, appManifestKey)
	if err != nil {
		return nil, err
	}
	var rel AppRelease
	if err := json.Unmarshal(b, &rel); err != nil {
		return nil, fmt.Errorf("app manifest: %w", err)
	}
	if !strings.HasPrefix(rel.APK, "app/") || strings.Contains(rel.APK, "..") || rel.VersionCode <= 0 {
		return nil, fmt.Errorf("app manifest: bad apk key %q or version %d", rel.APK, rel.VersionCode)
	}
	rel.URL = "/app/download"
	return &rel, nil
}

func (s *Server) appLatest(w http.ResponseWriter, r *http.Request) {
	rel, err := s.latestRelease(r.Context())
	if errors.Is(err, storage.ErrNotFound) {
		writeJSON(w, 404, map[string]string{"error": "no release yet"})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, 200, rel)
}

func (s *Server) appDownload(w http.ResponseWriter, r *http.Request) {
	rel, err := s.latestRelease(r.Context())
	if errors.Is(err, storage.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	name := fmt.Sprintf("money-%s.apk", rel.VersionName)
	if p, ok := s.AppFiles.(storage.Presigner); ok {
		u, err := p.PresignGet(r.Context(), rel.APK, 30*time.Minute)
		if err != nil {
			s.fail(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, u, http.StatusFound)
		return
	}
	// Local store (development): serve the bytes.
	b, _, err := s.AppFiles.Get(r.Context(), rel.APK)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(b)
}

func (s *Server) appPage(w http.ResponseWriter, r *http.Request) {
	body := `<h1>Money for Android</h1><p>No release has been published yet.</p>`
	if rel, err := s.latestRelease(r.Context()); err == nil {
		body = fmt.Sprintf(`<h1>Money for Android</h1>
<p>Version %s. Open this page on the phone, download the app and allow your browser to install it.
After that the app updates itself.</p>
<p><a href="/app/download">Download the app</a></p>`, htmlEscape(rel.VersionName))
	}
	w.Header().Set("Cache-Control", "no-cache")
	page(body)(w, r)
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}
