package statement

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Docling converts PDFs to Markdown through a docling-serve deployment (its own Cloud Run service).
// Markdown tables come out pipe-delimited, which Parse reads like any delimited export.
type Docling struct {
	URL string // service base URL, e.g. https://docling-xyz.a.run.app
	// Token returns a bearer token for the service, or "" for none. On Cloud Run use MetadataIDToken
	// so the call carries an ID token for the service's audience.
	Token func(ctx context.Context, audience string) (string, error)
	HTTP  *http.Client
	// Convert, when set, stands in for the service: the Markdown comes from elsewhere (the backfill
	// processor's reading of the file) and is checked by the same parsers.
	Convert func(ctx context.Context, pdf []byte) ([]byte, error)
}

// DoclingFromEnv configures docling from DOCLING_URL, or returns nil when it is unset. Requests carry
// an ID token from the metadata server unless DOCLING_NO_AUTH is set (local runs).
func DoclingFromEnv(getenv func(string) string) *Docling {
	u := strings.TrimRight(getenv("DOCLING_URL"), "/")
	if u == "" {
		return nil
	}
	d := &Docling{URL: u}
	if getenv("DOCLING_NO_AUTH") == "" {
		d.Token = MetadataIDToken
	}
	return d
}

func (d *Docling) client() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	// A long statement on a cold docling instance can take minutes.
	return &http.Client{Timeout: 5 * time.Minute}
}

// ErrDoclingBusy marks a docling failure worth trying again later: the service was cold, busy or
// took longer than its wait limit. Callers keep the file for a later run instead of giving up on it.
var ErrDoclingBusy = errors.New("docling is busy or timed out")

// Markdown converts one unlocked PDF.
func (d *Docling) Markdown(ctx context.Context, pdf []byte) ([]byte, error) {
	if d.Convert != nil {
		return d.Convert(ctx, pdf)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range map[string]string{"to_formats": "md", "image_export_mode": "placeholder"} {
		if err := mw.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	fw, err := mw.CreateFormFile("files", "statement.pdf")
	if err != nil {
		return nil, err
	}
	fw.Write(pdf)
	if err := mw.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL+"/v1/convert/file", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if d.Token != nil {
		tok, err := d.Token(ctx, d.URL)
		if err != nil {
			return nil, fmt.Errorf("docling token: %w", err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := d.client().Do(req)
	if err != nil {
		var nerr net.Error
		if errors.As(err, &nerr) && nerr.Timeout() || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("docling: %w: %w", ErrDoclingBusy, err)
		}
		return nil, fmt.Errorf("docling: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		// Cold, overloaded or over docling-serve's sync wait: the same file can work on a later try.
		return nil, fmt.Errorf("docling: %w: %s: %s", ErrDoclingBusy, resp.Status, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	default:
		return nil, fmt.Errorf("docling: %s: %s", resp.Status, strings.TrimSpace(string(raw[:min(len(raw), 300)])))
	}
	var out struct {
		Status   string `json:"status"`
		Errors   []any  `json:"errors"`
		Document struct {
			MD string `json:"md_content"`
		} `json:"document"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("docling: unreadable response: %w", err)
	}
	if out.Document.MD == "" {
		return nil, fmt.Errorf("docling: no Markdown in the response (status %q, %d error(s))", out.Status, len(out.Errors))
	}
	return []byte(out.Document.MD), nil
}

// MetadataIDToken fetches an ID token for audience from the Cloud Run metadata server, so one service
// can call another that requires authentication.
func MetadataIDToken(ctx context.Context, audience string) (string, error) {
	u := "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity?audience=" +
		url.QueryEscape(audience)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata server: %s", resp.Status)
	}
	return strings.TrimSpace(string(b)), nil
}
