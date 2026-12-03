package player

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
)

func TestDASHDirectoryEscapePreservesBaseURLFailover(t *testing.T) {
	const mpd = `<MPD><BaseURL>first/a/</BaseURL><BaseURL>second/b/</BaseURL><Period><AdaptationSet><Representation id="v"><SegmentTemplate media="../chunks/$Number%05d$.m4s" duration="2"/></Representation></AdaptationSet></Period></MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, mpd)
		case "/live/second/chunks/00001.m4s":
			_, _ = io.WriteString(w, r.URL.Path)
		default:
			http.Error(w, r.URL.Path, http.StatusNotFound)
		}
	}))
	defer origin.Close()
	local := review12NativeProxy(t, origin, "/live/manifest.mpd")
	resp, raw := nativeProxyGet(t, origin.Client(), local)
	var rewritten struct {
		Bases []string `xml:"BaseURL"`
		Media struct {
			Ref string `xml:"media,attr"`
		} `xml:"Period>AdaptationSet>Representation>SegmentTemplate"`
	}
	if err := xml.Unmarshal(raw, &rewritten); resp.StatusCode != http.StatusOK || err != nil || len(rewritten.Bases) != 2 {
		t.Fatalf("invalid rewritten manifest: HTTP %d, %v, %s", resp.StatusCode, err, raw)
	}
	entry := resolveDASHFixtureURL(t, &url.URL{}, local)
	ref := strings.ReplaceAll(rewritten.Media.Ref, "$Number%05d$", "00001")
	for i, base := range rewritten.Bases {
		target := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, entry, base), ref)
		resp, body := nativeProxyGet(t, origin.Client(), target.String())
		wantPath := []string{"/live/first/chunks/00001.m4s", "/live/second/chunks/00001.m4s"}[i]
		wantCode := []int{http.StatusNotFound, http.StatusOK}[i]
		if resp.StatusCode != wantCode || strings.TrimSpace(string(body)) != wantPath {
			t.Fatalf("alternative %d returned HTTP %d from %q, want HTTP %d from %s", i+1, resp.StatusCode, body, wantCode, wantPath)
		}
	}
	parent := resolveDASHFixtureURL(t, entry, rewritten.Bases[0])
	unknown := resolveDASHFixtureURL(t, parent, "unlisted/"+ref)
	if resp, _ := nativeProxyGet(t, origin.Client(), unknown.String()); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("relative hop accepted an unlisted parent directory: HTTP %d", resp.StatusCode)
	}
}

func TestDASHResolutionBudgetBoundsURLBytes(t *testing.T) {
	const template = `<Period><AdaptationSet><Representation id="v"><SegmentTemplate duration="2" media="`
	var mpd strings.Builder
	mpd.WriteString("<MPD>")
	for i := range 256 {
		fmt.Fprintf(&mpd, "<BaseURL>alt%d/</BaseURL>", i)
	}
	mpd.WriteString(template)
	mpd.WriteString(strings.Repeat("a", 128<<10))
	mpd.WriteString(`/$Number$.m4s"/></Representation></AdaptationSet></Period></MPD>`)
	raw := []byte(mpd.String())
	s := &Session{
		ID: "byte-budget", LocalURL: "http://127.0.0.1:8080/proxy/byte-budget/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := s.rewriteDASHManifest(raw, origin, false)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d-byte MPD allocated %d bytes, error: %v", len(raw), allocated, err)
	if allocated > 16<<20 || (err != nil && !errors.Is(err, errDASHBaseBudget)) {
		t.Fatalf("want at most 16 MiB allocated and either success or a rewrite budget error")
	}
}

func TestDASHGzipXLinkIgnoresShortRangeProbe(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = io.WriteString(zw, `<Period><BaseURL>video/</BaseURL></Period>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, `<MPD xmlns:xlink="http://www.w3.org/1999/xlink"><Period xlink:href="period" xlink:actuate="onLoad"/></MPD>`)
		case "/live/period":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Encoding", "gzip")
			if r.Header.Get("Range") == "bytes=0-1" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1/%d", compressed.Len()))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(compressed.Bytes()[:2])
				return
			}
			_, _ = w.Write(compressed.Bytes())
		case "/live/video/segment":
			if r.Header.Get("Range") != "bytes=0-1" {
				t.Error("media range was not forwarded")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Range", "bytes 0-1/3")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{1, 2})
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	local := review12NativeProxy(t, origin, "/live/manifest.mpd")
	resp, raw := nativeProxyGet(t, origin.Client(), local)
	var mpd struct {
		Period struct {
			Href string `xml:"http://www.w3.org/1999/xlink href,attr"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &mpd); resp.StatusCode != http.StatusOK || err != nil || mpd.Period.Href == "" {
		t.Fatalf("invalid manifest: HTTP %d, %v, %s", resp.StatusCode, err, raw)
	}
	target := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, &url.URL{}, local), mpd.Period.Href)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-1")
	resp, err = origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	var period struct {
		XMLName xml.Name `xml:"Period"`
		Base    string   `xml:"BaseURL"`
	}
	if err != nil || resp.StatusCode != http.StatusOK || xml.Unmarshal(body, &period) != nil || !strings.Contains(period.Base, "/dash/") {
		t.Fatalf("XLink probe got HTTP %d with body %q (%v), want rewritten Period", resp.StatusCode, body, err)
	}
	base := resolveDASHFixtureURL(t, target, period.Base)
	segment := resolveDASHFixtureURL(t, base, "segment")
	req = req.Clone(t.Context())
	req.URL = segment
	media, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close()
	if body, err := io.ReadAll(media.Body); err != nil || media.StatusCode != http.StatusPartialContent || !bytes.Equal(body, []byte{1, 2}) {
		t.Fatalf("media probe got HTTP %d body %q (%v), want the original 206", media.StatusCode, body, err)
	}
}

func TestDASHLongXMLPreambleCannotBypassRewrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int
		code  int
		probe bool
	}{
		{"long comment", 40 << 10, http.StatusOK, false},
		{"long comment after a short range", 40 << 10, http.StatusOK, true},
		{"preamble exceeds limit", maxDASHXMLPreambleBytes, http.StatusBadGateway, false},
		{"retry preamble exceeds limit", maxDASHXMLPreambleBytes, http.StatusBadGateway, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cdn = "https://cdn.example.test/video/"
			mpd := "<!--" + strings.Repeat("a", tc.size) + "--><MPD><BaseURL>" + cdn + "</BaseURL></MPD>"
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				if r.Header.Get("Range") == "bytes=0-1" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1/%d", len(mpd)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.WriteString(w, mpd[:2])
					return
				}
				_, _ = io.WriteString(w, mpd)
			}))
			defer origin.Close()
			local := review12NativeProxy(t, origin, "/live/manifest")
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.probe {
				req.Header.Set("Range", "bytes=0-1")
			}
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.code || bytes.Contains(raw, []byte(cdn)) ||
				(tc.code == http.StatusOK && (resp.Header.Get("Content-Type") != dashMediaType || !bytes.Contains(raw, []byte("/dash/")))) {
				t.Fatalf("HTTP %d, type %q, upstream BaseURL exposed: %t; want HTTP %d with no upstream BaseURL", resp.StatusCode, resp.Header.Get("Content-Type"), bytes.Contains(raw, []byte(cdn)), tc.code)
			}
		})
	}
}

func TestHLSEvidenceTakesPrecedenceOverMPDSuffix(t *testing.T) {
	for _, mediaType := range []string{"application/vnd.apple.mpegurl", "application/octet-stream"} {
		t.Run(mediaType, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", mediaType)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:1,\nsegment.ts\n#EXT-X-ENDLIST\n")
			}))
			defer origin.Close()
			local := review12NativeProxy(t, origin, "/manifest.mpd")
			resp, raw := nativeProxyGet(t, origin.Client(), local)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" || !bytes.Contains(raw, []byte("?t=")) {
				t.Fatalf("HLS at .mpd got HTTP %d with body %q, want a rewritten playlist", resp.StatusCode, raw)
			}
		})
	}
}

func review12NativeProxy(t *testing.T, origin *httptest.Server, path string) string {
	t.Helper()
	relay := NewRelayServer(false)
	t.Cleanup(func() { _ = relay.Close() })
	sess, err := relay.StartNativeProxySession(t.Context(), StreamOptions{
		URL: origin.URL + path, DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return sess.LocalURL
}
