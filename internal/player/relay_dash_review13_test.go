package player

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
)

// Codex re-review #13: a relative xml:base on a Representation must keep DASH
// BaseURL failover alive. Rewriting it to an absolute proxy URL pinned every
// descendant to the first alternative, so a segment that exists only under the
// second alternative could never be fetched.
func TestDASHRelativeXMLBaseKeepsBaseURLFailover(t *testing.T) {
	const mpd = `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
  <BaseURL>first/</BaseURL><BaseURL>second/</BaseURL>
  <Period><AdaptationSet><Representation id="v" xml:base="nested/">
    <SegmentTemplate media="seg$Number%05d$.m4s" duration="2"/>
  </Representation></AdaptationSet></Period>
</MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, mpd)
		case "/live/second/nested/seg00001.m4s":
			_, _ = io.WriteString(w, r.URL.Path)
		default:
			http.Error(w, r.URL.Path, http.StatusNotFound)
		}
	}))
	defer origin.Close()
	local := review12NativeProxy(t, origin, "/live/manifest.mpd")
	resp, raw := nativeProxyGet(t, origin.Client(), local)

	var rewritten struct {
		Bases  []string `xml:"BaseURL"`
		Period struct {
			Adaptation struct {
				Rep struct {
					XMLBase  string `xml:"base,attr"`
					Template struct {
						Media string `xml:"media,attr"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(raw, &rewritten); resp.StatusCode != http.StatusOK || err != nil || len(rewritten.Bases) != 2 {
		t.Fatalf("invalid rewritten manifest: HTTP %d, %v, %s", resp.StatusCode, err, raw)
	}
	rep := rewritten.Period.Adaptation.Rep
	if strings.Contains(rep.XMLBase, "://") || strings.HasPrefix(rep.XMLBase, "/") {
		t.Fatalf("relative xml:base was pinned to an absolute URL: %q", rep.XMLBase)
	}
	entry := resolveDASHFixtureURL(t, &url.URL{}, local)
	ref := strings.ReplaceAll(rep.Template.Media, "$Number%05d$", "00001")
	for i, base := range rewritten.Bases {
		repBase := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, entry, base), rep.XMLBase)
		target := resolveDASHFixtureURL(t, repBase, ref)
		got, body := nativeProxyGet(t, origin.Client(), target.String())
		wantPath := []string{"/live/first/nested/seg00001.m4s", "/live/second/nested/seg00001.m4s"}[i]
		wantCode := []int{http.StatusNotFound, http.StatusOK}[i]
		if got.StatusCode != wantCode || strings.TrimSpace(string(body)) != wantPath {
			t.Fatalf("alternative %d returned HTTP %d from %q, want HTTP %d from %s", i+1, got.StatusCode, body, wantCode, wantPath)
		}
	}
}

// Codex re-review #13: a <Location> refresh target is a manifest even when the
// URL is extensionless and the origin serves it gzipped as
// application/octet-stream. A player's short range probe must not truncate it
// to the gzip magic bytes; the relay fetches the whole document and rewrites
// it, while ordinary media range requests still pass through.
func TestDASHGzipExtensionlessLocationRefreshesAsManifest(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, _ = io.WriteString(zw, `<MPD><BaseURL>video/</BaseURL></MPD>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/manifest.mpd":
			w.Header().Set("Content-Type", dashMediaType)
			_, _ = io.WriteString(w, `<MPD><Location>refresh</Location><BaseURL>video/</BaseURL></MPD>`)
		case "/live/refresh":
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
		Location string `xml:"Location"`
	}
	if err := xml.Unmarshal(raw, &mpd); resp.StatusCode != http.StatusOK || err != nil || mpd.Location == "" {
		t.Fatalf("invalid manifest: HTTP %d, %v, %s", resp.StatusCode, err, raw)
	}

	target := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, &url.URL{}, local), mpd.Location)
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
	var refresh struct {
		Base string `xml:"BaseURL"`
	}
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != dashMediaType ||
		xml.Unmarshal(body, &refresh) != nil || !strings.Contains(refresh.Base, "/dash/") {
		t.Fatalf("Location probe got HTTP %d type %q with body %q (%v), want a rewritten MPD", resp.StatusCode, resp.Header.Get("Content-Type"), body, err)
	}

	media := resolveDASHFixtureURL(t, resolveDASHFixtureURL(t, target, refresh.Base), "segment")
	req = req.Clone(t.Context())
	req.URL = media
	probe, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Body.Close()
	if got, err := io.ReadAll(probe.Body); err != nil || probe.StatusCode != http.StatusPartialContent || !bytes.Equal(got, []byte{1, 2}) {
		t.Fatalf("media probe got HTTP %d body %q (%v), want the original 206", probe.StatusCode, got, err)
	}
}

// Codex re-review #13: inherited addressing must not serialize the effective
// BaseURL alternatives once per Representation. 256 alternatives times 8,000
// Representations used to allocate well over 100 MiB inside the rewrite.
func TestDASHInheritedAddressingAllocationBounded(t *testing.T) {
	const alternatives = 256
	const representations = 8000
	var manifest strings.Builder
	manifest.WriteString("<MPD>")
	for i := range alternatives {
		fmt.Fprintf(&manifest, "<BaseURL>alt%d/</BaseURL>", i)
	}
	manifest.WriteString(`<Period><AdaptationSet><SegmentTemplate media="/media/$Number%05d$.m4s" duration="2"/>`)
	for i := range representations {
		fmt.Fprintf(&manifest, `<Representation id="r%d"/>`, i)
	}
	manifest.WriteString(`</AdaptationSet></Period></MPD>`)
	raw := []byte(manifest.String())

	s := &Session{
		ID:          "inherited-alloc",
		LocalURL:    "http://127.0.0.1:8080/proxy/inherited-alloc/stream.mpd",
		OriginalURL: "https://media.example.test/live/manifest.mpd",
	}
	origin := resolveDASHFixtureURL(t, &url.URL{}, s.OriginalURL)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	rewritten, err := s.rewriteDASHManifest(raw, origin, false)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("rewrite %d-byte MPD: %v", len(raw), err)
	}
	if len(rewritten) == 0 {
		t.Fatal("rewrite produced an empty manifest")
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d-byte MPD with %d alternatives and %d representations allocated %d bytes", len(raw), alternatives, representations, allocated)
	if allocated > 32<<20 {
		t.Fatalf("inherited addressing allocated %d bytes, want well below 32 MiB", allocated)
	}
}

// Codex re-review #13: a valid Unicode namespace prefix misses the byte-level
// root-name regex. The complete start element must still classify as DASH so
// an extensionless application/octet-stream manifest is rewritten.
func TestDASHUnicodeNamespacePrefixDetected(t *testing.T) {
	const mpd = `<é:MPD xmlns:é="urn:mpeg:dash:schema:mpd:2011"><é:BaseURL>video/</é:BaseURL><é:Period/></é:MPD>`
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.WriteString(w, mpd)
	}))
	defer origin.Close()
	local := review12NativeProxy(t, origin, "/live/manifest")
	resp, raw := nativeProxyGet(t, origin.Client(), local)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != dashMediaType {
		t.Fatalf("Unicode-prefixed MPD got HTTP %d type %q, want a rewritten DASH manifest: %s", resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	}
	var rewritten struct {
		Base string `xml:"BaseURL"`
	}
	if err := xml.Unmarshal(raw, &rewritten); err != nil || !strings.Contains(rewritten.Base, "/dash/") {
		t.Fatalf("Unicode-prefixed MPD was not rewritten through the relay: %v, %s", err, raw)
	}
}
