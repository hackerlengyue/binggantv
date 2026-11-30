package epg

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"

	"github.com/klauspost/compress/gzip"
)

const wantHTMLResponseError = "unexpected HTML response (not XMLTV/DIYP)"

func TestLookupReportsHTTPAndHTMLResponseErrors(t *testing.T) {
	const html = "<html><body>Access denied</body></html>"
	for _, tc := range []struct {
		name, path, contentType, body, want string
		status                              int
		gzip                                bool
	}{
		{"forbidden XMLTV", "/guide.xml.gz", "text/html; charset=UTF-8", html, "EPG request returned HTTP 403", http.StatusForbidden, false},
		{"forbidden DIYP", "/", "text/html; charset=UTF-8", html, "EPG request returned HTTP 403", http.StatusForbidden, false},
		{"missing guide", "/guide.xml", "text/html", html, "EPG request returned HTTP 404", http.StatusNotFound, false},
		{"HTML content type", "/guide.xml", "Text/HTML; charset=UTF-8", "Landing page", wantHTMLResponseError, http.StatusOK, false},
		{"HTML root on DIYP endpoint", "/", "application/json", " \r\n\ufeff\t<HtMl lang=\"en\"></HtMl>", wantHTMLResponseError, http.StatusOK, false},
		{"HTML doctype in gzip file", "/guide.xml.gz", "application/octet-stream", "\ufeff\n<!DOCTYPE html>\n" + html, wantHTMLResponseError, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				if tc.gzip {
					z := gzip.NewWriter(w)
					_, _ = io.WriteString(z, tc.body)
					_ = z.Close()
				} else {
					_, _ = io.WriteString(w, tc.body)
				}
			}))
			defer srv.Close()

			manager := NewManager(t.TempDir(), time.Hour)
			ch := model.Channel{model.KeyName: "CCTV-1"}
			result := manager.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{URL: srv.URL + tc.path}}, time.Now())
			if len(result.Attempts) != 1 || result.Attempts[0].Success || result.Attempts[0].Error != tc.want {
				t.Fatalf("want failed attempt with error %q, got %+v", tc.want, result.Attempts)
			}
		})
	}
}

func TestLookupReportsHTMLFromExtensionlessXMLTVFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("ch") {
			http.Error(w, "unsupported query", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "<!DOCTYPE html><html></html>")
	}))
	defer srv.Close()

	manager := NewManager(t.TempDir(), time.Hour)
	ch := model.Channel{model.KeyName: "CCTV-1"}
	result := manager.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{{URL: srv.URL}}, time.Now())
	if len(result.Attempts) != 1 || result.Attempts[0].Success {
		t.Fatalf("want one failed attempt, got %+v", result.Attempts)
	}
	got := result.Attempts[0].Error
	if !strings.Contains(got, "HTTP 400") || !strings.Contains(got, wantHTMLResponseError) ||
		strings.Contains(got, "expected XMLTV tv root") {
		t.Fatalf("want DIYP status and XMLTV fallback response error, got %q", got)
	}
}
