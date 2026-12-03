package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func wave5Proxy(t *testing.T, upstream string) string {
	t.Helper()
	local, closeProxy, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream, SameOriginProxyOptions{DisableSystemProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeProxy)
	return local
}

func wave5ProxyGet(t *testing.T, local string, headers http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	if headers != nil {
		req.Header = headers.Clone()
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// wave5FetchResult carries a request outcome without calling t.Fatal, so a
// worker goroutine can report failure over a channel instead of hanging the
// test.
type wave5FetchResult struct {
	status int
	body   string
	refs   []string
	err    error
}

func wave5Fetch(local string) wave5FetchResult {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, local, nil)
	if err != nil {
		return wave5FetchResult{err: err}
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return wave5FetchResult{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return wave5FetchResult{status: resp.StatusCode, err: err}
	}
	return wave5FetchResult{status: resp.StatusCode, body: string(body), refs: wave5MediaReferences(string(body))}
}

func wave5LocalTarget(t *testing.T, local, ref string) string {
	t.Helper()
	base, err := url.Parse(local)
	if err != nil {
		t.Fatal(err)
	}
	uri, err := base.Parse(ref)
	if err != nil || !strings.HasPrefix(uri.Path, "/p/") || uri.Host != base.Host {
		t.Fatalf("invalid rewritten proxy reference %q (%v)", ref, err)
	}
	return uri.String()
}

func TestWave5HLSQueryOnlyMapAndPlaylistRanges(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-MAP:URI=\"?kind=fmp4\",BYTERANGE=\"12@0\"\n#EXTINF:2,\nseg.m4s\n"
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/child?kind=playlist\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("kind") {
		case "playlist":
			if got := r.Header.Get("Range"); got != "" || r.Header.Get("If-Range") != "" {
				t.Errorf("extensionless child playlist received %v", r.Header)
			}
			_, _ = io.WriteString(w, manifest)
		case "fmp4":
			if got := r.Header.Get("Range"); got != "bytes=0-11" || r.Header.Get("If-Range") != `"init"` {
				t.Errorf("initialization range headers = %v", r.Header)
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-11/24")
			w.Header().Set("ETag", `"init"`)
			w.Header().Set("Last-Modified", "Tue, 10 Nov 2026 09:00:00 GMT")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "123456789012")
		default:
			_, _ = io.WriteString(w, master)
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("master response = %d %s", resp.StatusCode, body)
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	child := wave5LocalTarget(t, local, lines[len(lines)-1])
	headers := http.Header{"Range": {"bytes=0-11"}, "If-Range": {`"init"`}}
	resp, body = wave5ProxyGet(t, child, headers)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("child response = %d %s", resp.StatusCode, body)
	}
	mapLine := strings.Split(body, "\n")[1]
	initURL := wave5LocalTarget(t, local, ParseHLSAttrList(strings.TrimPrefix(mapLine, "#EXT-X-MAP:"))["URI"])
	resp, body = wave5ProxyGet(t, initURL, headers)
	if resp.StatusCode != http.StatusPartialContent || body != "123456789012" ||
		resp.Header.Get("ETag") != `"init"` || resp.Header.Get("Last-Modified") != "Tue, 10 Nov 2026 09:00:00 GMT" {
		t.Fatalf("initialization response = %d %v %q", resp.StatusCode, resp.Header, body)
	}

	// The same origin URL spelling may be a playlist or a query-selected byte
	// range. A .m3u8 upstream path must not override the MAP's explicit type.
	local = wave5Proxy(t, srv.URL+"/index.m3u8?kind=playlist")
	_, body = wave5ProxyGet(t, local, nil)
	mapLine = strings.Split(body, "\n")[1]
	initURL = wave5LocalTarget(t, local, ParseHLSAttrList(strings.TrimPrefix(mapLine, "#EXT-X-MAP:"))["URI"])
	resp, body = wave5ProxyGet(t, initURL, headers)
	if resp.StatusCode != http.StatusPartialContent || body != "123456789012" {
		t.Fatalf("playlist-suffixed MAP response = %d %q", resp.StatusCode, body)
	}
}

func TestWave5HLSProxyKeepsPublishedVODRenditions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := 0
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"normal\",URI=\"/audio\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"overflow\",URI=\"/overflow\"\n#EXT-X-STREAM-INF:BANDWIDTH=1000,AUDIO=\"a\"\n/video\n")
			return
		case "/video":
			count = 4500
		case "/audio":
			count = 3000
		case "/overflow":
			count = 1000
		default:
			_, _ = io.WriteString(w, r.URL.Path)
			return
		}
		var playlist strings.Builder
		playlist.WriteString("#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n")
		for i := range count {
			fmt.Fprintf(&playlist, "#EXTINF:2,\n%s/%d.ts\n", r.URL.Path, i)
		}
		playlist.WriteString("#EXT-X-ENDLIST\n")
		_, _ = io.WriteString(w, playlist.String())
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("master = %d %q", resp.StatusCode, body)
	}
	lines := strings.Split(body, "\n")
	audio := ParseHLSAttrList(strings.TrimPrefix(lines[1], "#EXT-X-MEDIA:"))["URI"]
	overflow := ParseHLSAttrList(strings.TrimPrefix(lines[2], "#EXT-X-MEDIA:"))["URI"]
	var representatives []string
	for _, ref := range []string{lines[4], audio} {
		resp, body = wave5ProxyGet(t, wave5LocalTarget(t, local, ref), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("VOD playlist = %d %q", resp.StatusCode, body)
		}
		lines := strings.Split(body, "\n")
		representatives = append(representatives, lines[3], lines[len(lines)-3])
	}
	resp, body = wave5ProxyGet(t, wave5LocalTarget(t, local, overflow), nil)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "too many segments") {
		t.Errorf("over-budget rendition = %d %q", resp.StatusCode, body)
	}
	for i, want := range []string{"/video/0.ts", "/video/4499.ts", "/audio/0.ts", "/audio/2999.ts"} {
		resp, body = wave5ProxyGet(t, wave5LocalTarget(t, local, representatives[i]), nil)
		if resp.StatusCode != http.StatusOK || body != want {
			t.Errorf("published segment %s = %d %q", want, resp.StatusCode, body)
		}
	}
}

func TestWave5HLSProxyReplacesLiveWindowWithinBudget(t *testing.T) {
	var registry HLSProxyTargets
	base, _ := url.Parse("https://origin.example/live.m3u8")
	token := registry.RegisterRoot(base.String(), HLSVariables{})
	var firstOld string
	for _, prefix := range []string{"old", "new"} {
		var playlist strings.Builder
		playlist.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
		for i := range maxHLSProxyTargets/2 + 1 {
			fmt.Fprintf(&playlist, "#EXTINF:2,\n%s/%d.ts\n", prefix, i)
		}
		body, err := rewriteSameOriginProxyPlaylist(playlist.String(), base, HLSVariables{}, &registry, true, token)
		if err != nil {
			t.Fatalf("publish %s window: %v", prefix, err)
		}
		for line := range strings.SplitSeq(body, "\n") {
			if capability, ok := strings.CutPrefix(line, "/p/"); ok {
				capability, _, _ = strings.Cut(capability, ".")
				if prefix == "old" && firstOld == "" {
					firstOld = capability
				}
				if _, _, ok := registry.Lookup(capability); !ok {
					t.Fatalf("%s window contains an evicted target", prefix)
				}
			}
		}
	}
	if _, _, ok := registry.Lookup(firstOld); firstOld == "" || ok {
		t.Error("expired live window did not make room for its replacement")
	}
}

func TestWave5HLSProxyReloadsRotatingVODSegmentURLs(t *testing.T) {
	const segments = 4500
	var generation atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vod.m3u8" {
			_, _ = fmt.Fprintf(w, "%s?%s", r.URL.Path, r.URL.RawQuery)
			return
		}
		sig := generation.Add(1)
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n")
		for i := range segments {
			_, _ = fmt.Fprintf(w, "#EXTINF:2,\n/vod/%d.ts?sig=%d\n", i, sig)
		}
		_, _ = io.WriteString(w, "#EXT-X-ENDLIST\n")
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/vod.m3u8")
	var previousLast string
	for gen := 1; gen <= 3; gen++ {
		resp, body := wave5ProxyGet(t, local, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("VOD generation %d = %d %q", gen, resp.StatusCode, body)
		}
		refs := wave5MediaReferences(body)
		if len(refs) != segments || strings.Contains(body, "?sig=") {
			t.Fatalf("generation %d has %d opaque segment references, want %d", gen, len(refs), segments)
		}
		for _, i := range []int{0, segments - 1} {
			wave5AssertSegment(t, local, refs[i], fmt.Sprintf("/vod/%d.ts?sig=%d", i, gen))
		}
		if previousLast != "" {
			wave5AssertSegment(t, local, previousLast, fmt.Sprintf("/vod/%d.ts?sig=%d", segments-1, gen-1))
		}
		previousLast = refs[segments-1]
	}
}

func TestWave5HLSProxyRetiresRotatedLiveRenditions(t *testing.T) {
	const segments = 4500
	renditions := []string{"/video?sig=one", "/video?sig=two", "/replacement?sig=three"}
	var generation atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n%s\n", renditions[generation.Load()])
		case "/video", "/replacement":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			for i := range segments {
				_, _ = fmt.Fprintf(w, "#EXTINF:2,\n/seg/%d.ts?%s\n", i, r.URL.RawQuery)
			}
		default:
			_, _ = fmt.Fprintf(w, "%s?%s", r.URL.Path, r.URL.RawQuery)
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	var previousRendition string
	for gen, rendition := range renditions {
		generation.Store(int32(gen))
		resp, body := wave5ProxyGet(t, local, nil)
		refs := wave5MediaReferences(body)
		if resp.StatusCode != http.StatusOK || len(refs) != 1 || refs[0] == previousRendition {
			t.Fatalf("master generation %d = %d %q", gen, resp.StatusCode, body)
		}
		current := refs[0]
		// A request for the previous rendition can complete after the master
		// refresh, but its segments must not consume the new rendition's budget.
		if previousRendition != "" {
			resp, body = wave5ProxyGet(t, wave5LocalTarget(t, local, previousRendition), nil)
			if refs := wave5MediaReferences(body); resp.StatusCode != http.StatusOK || len(refs) != segments {
				t.Fatalf("in-flight rendition = %d with %d segments", resp.StatusCode, len(refs))
			}
		}
		resp, body = wave5ProxyGet(t, wave5LocalTarget(t, local, current), nil)
		refs = wave5MediaReferences(body)
		if resp.StatusCode != http.StatusOK || len(refs) != segments {
			t.Fatalf("rendition %s = %d with %d segments", rendition, resp.StatusCode, len(refs))
		}
		_, signature, _ := strings.Cut(rendition, "?")
		for _, i := range []int{0, segments - 1} {
			wave5AssertSegment(t, local, refs[i], fmt.Sprintf("/seg/%d.ts?%s", i, signature))
		}
		previousRendition = current
	}
}

func wave5MediaReferences(body string) []string {
	var refs []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "/p/") {
			refs = append(refs, line)
		}
	}
	return refs
}

func wave5AssertSegment(t *testing.T, local, ref, want string) {
	t.Helper()
	resp, body := wave5ProxyGet(t, wave5LocalTarget(t, local, ref), nil)
	if resp.StatusCode != http.StatusOK || body != want {
		t.Fatalf("segment %s = %d %q", want, resp.StatusCode, body)
	}
}

func TestWave5HLSProxyRedirectCookieBuckets(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/set":
			if got := r.Header.Get("Cookie"); got != "" {
				t.Errorf("CDN received starting-origin cookies: %q", got)
			}
			http.SetCookie(w, &http.Cookie{Name: "cdn", Value: "two", Path: "/"})
			http.Redirect(w, r, "/manifest", http.StatusFound)
		case "/manifest":
			if got := r.Header.Get("Cookie"); got != "cdn=two" {
				t.Errorf("CDN manifest received cookies %q", got)
			}
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\nsegment.ts\n")
		case "/segment.ts":
			if got := r.Header.Get("Cookie"); got != "cdn=two" {
				t.Errorf("CDN segment received cookies %q", got)
			}
			_, _ = io.WriteString(w, "segment")
		case "/bounce":
			http.Redirect(w, r, r.URL.Query().Get("next"), http.StatusFound)
		}
	}))
	t.Cleanup(cdn.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/return":
			if got := r.Header.Get("Cookie"); got != "" {
				t.Errorf("redirect back replayed starting-origin cookies: %q", got)
			}
			_, _ = io.WriteString(w, "returned")
		case "/bounce-start":
			http.SetCookie(w, &http.Cookie{Name: "origin", Value: "one", Path: "/"})
			http.Redirect(w, r, cdn.URL+"/bounce?next="+url.QueryEscape("http://"+r.Host+"/return"), http.StatusFound)
		default:
			http.SetCookie(w, &http.Cookie{Name: "origin", Value: "one", Path: "/"})
			http.Redirect(w, r, cdn.URL+"/set", http.StatusFound)
		}
	}))
	t.Cleanup(origin.Close)

	local := wave5Proxy(t, origin.URL+"/start.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("redirected manifest = %d %q", resp.StatusCode, body)
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) < 3 {
		t.Fatalf("missing segment reference in %q", body)
	}
	resp, body = wave5ProxyGet(t, wave5LocalTarget(t, local, lines[2]), nil)
	if resp.StatusCode != http.StatusOK || body != "segment" {
		t.Errorf("CDN segment = %d %q", resp.StatusCode, body)
	}

	resp, body = wave5ProxyGet(t, wave5Proxy(t, origin.URL+"/bounce-start"), nil)
	if resp.StatusCode != http.StatusOK || body != "returned" {
		t.Errorf("redirect back = %d %q", resp.StatusCode, body)
	}
}

func TestWave5HLSProxyVariableIV(t *testing.T) {
	hexIV := "0x" + strings.Repeat("01234567", 4)
	for _, tc := range []struct {
		name, param, query string
		wantErr            bool
	}{
		{"valid", "iv", "?iv=" + hexIV, false},
		{"missing", "iv", "", true},
		{"invalid", "iv", "?iv=0x12%2CURI%3Dother", true},
		{"overflow", "iv", "?iv=" + hexIV + "0", true},
		{"hex credential", "access_token", "?access_token=" + hexIV, true},
		{"generic hex parameter", "value", "?value=" + hexIV[2:], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, _ := url.Parse("https://origin.example/a.m3u8" + tc.query)
			iv := "{$" + tc.param + "}"
			if tc.param == "value" {
				iv = "0x" + iv
			}
			manifest := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:11\n#EXT-X-DEFINE:QUERYPARAM=%q\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\",IV=%s\n#EXTINF:2,\nseg.ts\n", tc.param, iv)
			body, err := RewriteProxyHLSPlaylistWithVariablesBoundedErr(manifest, base, HLSVariables{}, 0, func(_, ext string, _ HLSVariables) (string, error) {
				return "/p/token" + ext, nil
			})
			if tc.wantErr {
				if !errors.Is(err, errHLSInvalidIV) || body != "" {
					t.Fatalf("invalid IV rewrite = %q, %v", body, err)
				}
			} else if err != nil || !strings.Contains(body, "IV="+hexIV) ||
				strings.Contains(body, "#EXT-X-DEFINE") || strings.Contains(body, "{$iv}") {
				t.Fatalf("valid IV rewrite = %q, %v", body, err)
			}
		})
	}
}

func TestWave5HLSProxyPartialManifestMetadataAndRetry(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		first      int
		second     int
		want       int
	}{
		{"known 200 partial", "/index.m3u8", 200, 0, 502},
		{"sniffed 200 partial retries to full", "/live", 200, 200, 200},
		{"206 retry is also partial", "/live", 206, 206, 502},
		{"206 retry masquerades as full", "/live", 206, 200, 502},
		{"206 retry preserves LL-HLS error", "/live", 206, 503, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hit := hits.Add(1)
				status := tc.first
				partial := true
				if hit == 2 {
					status = tc.second
					partial = tc.want == http.StatusBadGateway
				}
				var want []string
				if hit == 1 && tc.path == "/live" {
					want = []string{"bytes=0-30", `"abc"`}
				} else {
					want = []string{"", ""}
				}
				if got := []string{r.Header.Get("Range"), r.Header.Get("If-Range")}; !slices.Equal(got, want) {
					t.Errorf("request %d range headers = %v, want %v", hit, got, want)
				}
				contentType := "application/vnd.apple.mpegurl"
				if tc.path == "/live" {
					contentType = "application/octet-stream"
				}
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("ETag", `"upstream-manifest"`)
				if partial {
					w.Header().Set("Content-Range", "bytes 0-30/300")
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\norigin-secret.ts\n")
			}))
			t.Cleanup(srv.Close)

			local := wave5Proxy(t, srv.URL+tc.path)
			resp, body := wave5ProxyGet(t, local, http.Header{"Range": {"bytes=0-30"}, "If-Range": {`"abc"`}})
			wantHits := int32(1)
			if tc.second != 0 {
				wantHits = 2
			}
			if resp.StatusCode != tc.want || hits.Load() != wantHits || resp.Header.Get("ETag") != "" || strings.Contains(body, "origin-secret") {
				t.Fatalf("response = %d %v %q after %d fetches", resp.StatusCode, resp.Header, body, hits.Load())
			}
			if tc.want == http.StatusOK && (resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" || len(wave5MediaReferences(body)) != 1) {
				t.Fatalf("full response was not rewritten: %v %q", resp.Header, body)
			}
		})
	}
}

func TestWave5HLSProxyRejectsAnOpenNonManifestRetry(t *testing.T) {
	var hits atomic.Int32
	retryClosed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Range", "bytes 0-9/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(gzipTruncatedHeader)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		// Flush one decisive byte and keep the upstream body open until the
		// proxy closes it. A fixed minimum prefix read would also hang here.
		_, _ = io.WriteString(w, "x")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(retryClosed)
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/live")
	resp, body := wave5ProxyGet(t, local, http.Header{"Range": {"bytes=0-9"}})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "invalid HLS playlist") || hits.Load() != 2 {
		t.Fatalf("open-ended retry = %d %q after %d requests", resp.StatusCode, body, hits.Load())
	}
	select {
	case <-retryClosed:
	case <-time.After(time.Second):
		t.Fatal("proxy left the rejected retry open")
	}
}

func TestWave5HLSProxyValidatesChunkedGzipContentRangeOnWire(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	const manifest = "#EXTM3U\n#EXTINF:2,\nsegment.ts\n"
	if _, err := io.WriteString(gz, manifest); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	for _, delta := range []int{0, 1, -1} {
		t.Run(fmt.Sprintf("range delta %d", delta), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				size := compressed.Len() + delta
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
				w.(http.Flusher).Flush() // Send headers before net/http can infer Content-Length.
				_, _ = w.Write(compressed.Bytes())
			}))
			t.Cleanup(srv.Close)
			local := wave5Proxy(t, srv.URL+"/index.m3u8")
			resp, body := wave5ProxyGet(t, local, nil)
			if delta == 0 {
				if resp.StatusCode != http.StatusOK || len(wave5MediaReferences(body)) != 1 {
					t.Fatalf("exact wire range = %d %q", resp.StatusCode, body)
				}
			} else if resp.StatusCode != http.StatusBadGateway || strings.Contains(body, "#EXTM3U") {
				t.Fatalf("mismatched wire range = %d %q", resp.StatusCode, body)
			}
		})
	}
}

func TestWave5HLSProxyPreservesLLHLSErrorsAndSkipsRedirectBody(t *testing.T) {
	redirectClosed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall":
			w.Header().Set("Location", "/manifest.m3u8")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusFound)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(redirectClosed)
		case "/manifest.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if r.URL.Query().Get("_HLS_msn") == "1000" {
				w.Header().Set("Content-Encoding", "gzip") // This error body is intentionally invalid gzip.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, "private origin error")
			} else if r.URL.Query().Get("_HLS_msn") == "1001" {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "private origin error")
			} else {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n")
			}
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/stall")
	resp, body := wave5ProxyGet(t, local, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "/p/") {
		t.Fatalf("redirected manifest = %d %q", resp.StatusCode, body)
	}
	local = wave5Proxy(t, srv.URL+"/manifest.m3u8")
	for _, tc := range []struct {
		query, retry string
		status       int
	}{{"1000", "", 400}, {"1001", "2", 503}} {
		resp, body = wave5ProxyGet(t, local+"?_HLS_msn="+tc.query, nil)
		if resp.StatusCode != tc.status || body != "upstream media request failed\n" || resp.Header.Get("Retry-After") != tc.retry {
			t.Errorf("LL-HLS error = %d %v %q", resp.StatusCode, resp.Header, body)
		}
	}
	select {
	case <-redirectClosed:
	case <-time.After(time.Second):
		t.Error("stalled redirect body was left open")
	}
}

func TestWave5HLSRenditionReportDoesNotPinRetiredSegments(t *testing.T) {
	const segments = 4500
	var rotated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			rendition := "/old"
			if rotated.Load() {
				rendition = "/new"
			}
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/primary\n#EXT-X-STREAM-INF:BANDWIDTH=2000\n%s\n", rendition)
		case "/primary":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/primary/0.ts\n#EXT-X-RENDITION-REPORT:URI=\"/old\",LAST-MSN=0\n")
		case "/old", "/new":
			count := segments
			offset := 0
			if r.URL.Path == "/old" && rotated.Load() {
				// Refresh the retired rendition with a URL that is still live.
				// A brand new target would not fit a registry already filled by
				// the active rendition, and the stale reload must then fail
				// instead of answering 200 with a capability that was just
				// trimmed (see TestWave5HLSStaleReportReloadKeepsNewerParts).
				count, offset = 1, 4000
			}
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			for i := offset; i < offset+count; i++ {
				fmt.Fprintf(w, "#EXTINF:2,\n%s/%d.ts\n", r.URL.Path, i)
			}
		default:
			io.WriteString(w, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	fetchPlaylist := func(ref string, count int) string {
		t.Helper()
		resp, body := wave5ProxyGet(t, wave5LocalTarget(t, local, ref), nil)
		if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != count {
			t.Fatalf("playlist = HTTP %d with %d references, want %d", resp.StatusCode, got, count)
		}
		return body
	}
	resp, body := wave5ProxyGet(t, local, nil)
	refs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(refs) != 2 {
		t.Fatalf("initial master = HTTP %d %q", resp.StatusCode, body)
	}
	primary := fetchPlaylist(refs[0], 1)
	var report string
	for line := range strings.SplitSeq(primary, "\n") {
		if attrs, ok := strings.CutPrefix(line, "#EXT-X-RENDITION-REPORT:"); ok {
			report = ParseHLSAttrList(attrs)["URI"]
		}
	}
	if report != refs[1] {
		t.Fatalf("report URI = %q, want the existing rendition capability %q", report, refs[1])
	}
	fetchPlaylist(report, segments)

	rotated.Store(true)
	resp, body = wave5ProxyGet(t, local, nil)
	rotatedRefs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(rotatedRefs) != 2 || rotatedRefs[0] != refs[0] {
		t.Fatalf("rotated master = HTTP %d %q", resp.StatusCode, body)
	}
	replacement := wave5MediaReferences(fetchPlaylist(rotatedRefs[1], segments))
	wave5AssertSegment(t, local, replacement[0], "/new/0.ts")
	// The retired rendition can still refresh while its URL is live: the stale
	// response reuses an existing capability instead of adding one the full
	// registry could not retain.
	refreshed := wave5MediaReferences(fetchPlaylist(report, 1))
	wave5AssertSegment(t, local, refreshed[0], "/old/4000.ts")
}

func TestWave5HLSDeltaReloadKeepsSkippedLiveSegments(t *testing.T) {
	const (
		windowSize = 4500
		auxSize    = maxHLSProxyTargets - windowSize - 3
	)
	var offset atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/live\n#EXT-X-STREAM-INF:BANDWIDTH=2000\n/aux\n")
		case "/live", "/aux":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			start, count := 0, auxSize
			if r.URL.Path == "/live" {
				start, count = int(offset.Load()), windowSize
				fmt.Fprintf(w, "#EXT-X-MEDIA-SEQUENCE:%d\n", 100+start)
				if start > 0 {
					skipped := windowSize - 100
					fmt.Fprintf(w, "#EXT-X-SKIP:SKIPPED-SEGMENTS=%d\n", skipped)
					start, count = start+skipped, count-skipped
				}
			}
			for i := start; i < start+count; i++ {
				fmt.Fprintf(w, "#EXTINF:2,\n%s/%d.ts\n", r.URL.Path, i)
			}
		default:
			io.WriteString(w, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	refs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(refs) != 2 {
		t.Fatalf("master = HTTP %d %q", resp.StatusCode, body)
	}
	live, aux := wave5LocalTarget(t, local, refs[0]), wave5LocalTarget(t, local, refs[1])
	resp, body = wave5ProxyGet(t, live, nil)
	original := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(original) != windowSize {
		t.Fatalf("full live window = HTTP %d with %d references", resp.StatusCode, len(original))
	}
	// Make expired targets newer in the LRU than the skipped targets that
	// still belong to the live window.
	for i := range 20 {
		wave5AssertSegment(t, local, original[i], fmt.Sprintf("/live/%d.ts", i))
	}
	for _, start := range []int32{10, 20} {
		offset.Store(start)
		resp, body = wave5ProxyGet(t, live+"?_HLS_skip=YES", nil)
		if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != 100 {
			t.Fatalf("delta window = HTTP %d with %d references", resp.StatusCode, got)
		}
	}
	resp, body = wave5ProxyGet(t, aux, nil)
	if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != auxSize {
		t.Fatalf("auxiliary window = HTTP %d with %d references", resp.StatusCode, got)
	}
	for _, i := range []int{20, 39, 4419} {
		wave5AssertSegment(t, local, original[i], fmt.Sprintf("/live/%d.ts", i))
	}
	resp, _ = wave5ProxyGet(t, wave5LocalTarget(t, local, original[0]), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expired segment = HTTP %d, want 403 after filling the registry", resp.StatusCode)
	}
}

func TestWave5HLSHeadOmitsValidatorsForExtensionlessManifest(t *testing.T) {
	const manifest = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg.ts\n"
	for _, headStatus := range []int{http.StatusOK, http.StatusPartialContent} {
		t.Run(fmt.Sprintf("HEAD_%d", headStatus), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", fmt.Sprint(len(manifest)))
				w.Header().Set("ETag", `"origin"`)
				w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
				w.Header().Set("Content-MD5", "origin-checksum")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(manifest)-1, len(manifest)))
				w.Header().Set("Accept-Ranges", "bytes")
				if r.Method == http.MethodHead {
					// A HEAD probe may be rewritten by a later GET, so it must
					// never describe a byte range of the unrewritten body.
					if got := r.Header.Get("Range"); got != "" {
						t.Errorf("upstream HEAD received Range %q", got)
					}
					if got := r.Header.Get("If-Range"); got != "" {
						t.Errorf("upstream HEAD received If-Range %q", got)
					}
					w.WriteHeader(headStatus)
					return
				}
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, manifest)
			}))
			t.Cleanup(srv.Close)

			local := wave5Proxy(t, srv.URL+"/live")
			req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, local, nil)
			if err != nil {
				t.Fatal(err)
			}
			head, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			head.Body.Close()
			wantStatus := headStatus
			if headStatus == http.StatusPartialContent {
				// 206 requires Content-Range (RFC 9110 §15.3.7.1), but that
				// header describes unrewritten bytes and is stripped. The GET
				// path rewrites the full representation to 200, so the probe is
				// presented as a complete response instead.
				wantStatus = http.StatusOK
			}
			if head.StatusCode != wantStatus {
				t.Fatalf("HEAD = HTTP %d, want %d", head.StatusCode, wantStatus)
			}
			for _, name := range []string{"ETag", "Last-Modified", "Content-Length", "Content-MD5", "Content-Range", "Accept-Ranges"} {
				if got := head.Header.Get(name); got != "" {
					t.Errorf("HEAD forwarded %s = %q", name, got)
				}
			}
			resp, body := wave5ProxyGet(t, local, nil)
			if resp.StatusCode != http.StatusOK || len(wave5MediaReferences(body)) != 1 ||
				resp.Header.Get("Content-Length") != fmt.Sprint(len(body)) || body == manifest {
				t.Fatalf("GET = HTTP %d %v %q", resp.StatusCode, resp.Header, body)
			}
		})
	}
}

func TestWave5HLSHeadStripsClientRangeAndNormalizesPartial(t *testing.T) {
	var mu sync.Mutex
	var headRange, headIfRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			mu.Lock()
			headRange, headIfRange = r.Header.Get("Range"), r.Header.Get("If-Range")
			mu.Unlock()
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 10-19/100")
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n")
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/live")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=10-19")
	req.Header.Set("If-Range", `"stale"`)
	head, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	head.Body.Close()
	mu.Lock()
	gotRange, gotIfRange := headRange, headIfRange
	mu.Unlock()
	if gotRange != "" || gotIfRange != "" {
		t.Errorf("upstream HEAD received Range=%q If-Range=%q", gotRange, gotIfRange)
	}
	if head.StatusCode != http.StatusOK {
		t.Fatalf("HEAD = HTTP %d, want a normalized 200", head.StatusCode)
	}
	if got := head.Header.Get("Content-Range"); got != "" {
		t.Errorf("HEAD forwarded Content-Range %q", got)
	}
}

func TestWave5HLSOutOfOrderLiveReloadPreservesNewerSegments(t *testing.T) {
	const (
		windowSize = 4500
		auxSize    = maxHLSProxyTargets - windowSize - 3
	)
	olderStarted := make(chan struct{})
	releaseOlder := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOlder) }) }
	var liveReq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/live\n#EXT-X-STREAM-INF:BANDWIDTH=2000\n/aux\n")
		case "/live":
			reqNum := liveReq.Add(1)
			start := 100
			if reqNum == 1 {
				// First (older) reload blocks until the second (newer) reload has committed.
				close(olderStarted)
				select {
				case <-releaseOlder:
				case <-r.Context().Done():
					return
				}
			} else {
				start = 110
			}
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n", start)
			for i := start; i < start+windowSize; i++ {
				fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.ts\n", i)
			}
		case "/aux":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			for i := range auxSize {
				fmt.Fprintf(w, "#EXTINF:2,\n/aux/%d.ts\n", i)
			}
		default:
			io.WriteString(w, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	refs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(refs) != 2 {
		t.Fatalf("master = HTTP %d %q", resp.StatusCode, body)
	}
	live, aux := wave5LocalTarget(t, local, refs[0]), wave5LocalTarget(t, local, refs[1])

	olderCh := make(chan wave5FetchResult, 1)
	go func() { olderCh <- wave5Fetch(live) }()
	select {
	case <-olderStarted:
	case res := <-olderCh:
		t.Fatalf("older live reload finished before the newer reload could start: %+v", res)
	case <-time.After(10 * time.Second):
		t.Fatal("older live reload never reached the upstream")
	}

	// Newer reload starts second and finishes/commits first.
	resp, body = wave5ProxyGet(t, live, nil)
	newerRefs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(newerRefs) != windowSize {
		t.Fatalf("newer live reload = HTTP %d with %d refs", resp.StatusCode, len(newerRefs))
	}

	// Now let the older reload finish and commit out of order.
	release()
	var olderRes wave5FetchResult
	select {
	case olderRes = <-olderCh:
	case <-time.After(10 * time.Second):
		t.Fatal("older live reload did not finish after being released")
	}
	if olderRes.err != nil || olderRes.status != http.StatusOK || len(olderRes.refs) != windowSize {
		t.Fatalf("older live reload = HTTP %d with %d refs, err %v", olderRes.status, len(olderRes.refs), olderRes.err)
	}

	// Apply registry pressure via /aux; the newer reload's tail segments must
	// remain protected and never be evicted by the stale older reload.
	resp, body = wave5ProxyGet(t, aux, nil)
	if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != auxSize {
		t.Fatalf("aux reload = HTTP %d with %d refs", resp.StatusCode, got)
	}

	// Newest segments only present in the newer reload must still resolve.
	for _, idx := range []int{0, windowSize - 10, windowSize - 1} {
		wave5AssertSegment(t, local, newerRefs[idx], fmt.Sprintf("/live/%d.ts", 110+idx))
	}
	// Expired segment only present in the stale older reload must be evicted.
	resp, _ = wave5ProxyGet(t, wave5LocalTarget(t, local, olderRes.refs[0]), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("stale older segment = HTTP %d, want 403 under registry pressure", resp.StatusCode)
	}
}

func TestWave5HLSOutOfOrderLLHLSPartReloadPreservesNewerPart(t *testing.T) {
	// Registry-level so the retained generation can be asserted directly: the
	// old fixture filled the registry exactly to capacity, which left both
	// responses' part targets live and could not tell which generation won.
	for _, tc := range []struct {
		name           string
		olderParts     int
		newerParts     int
		wantFetchSeq   uint64
		retainedURLs   []string
		evictedPartURL string
	}{
		{
			name:         "newer reload has more parts",
			olderParts:   1,
			newerParts:   2,
			wantFetchSeq: 1,
			retainedURLs: []string{
				"https://origin.example/live/new-part-0.m4s",
				"https://origin.example/live/new-part-1.m4s",
			},
			evictedPartURL: "https://origin.example/live/old-part-0.m4s",
		},
		{
			name:         "part progress outranks fetch order",
			olderParts:   2,
			newerParts:   1,
			wantFetchSeq: 2,
			retainedURLs: []string{
				"https://origin.example/live/old-part-0.m4s",
				"https://origin.example/live/old-part-1.m4s",
			},
			evictedPartURL: "https://origin.example/live/new-part-0.m4s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var registry HLSProxyTargets
			base, err := url.Parse("https://origin.example/master.m3u8")
			if err != nil {
				t.Fatal(err)
			}
			root := registry.RegisterRoot(base.String(), HLSVariables{})
			commit := func(owner, text string, fetchSeq uint64) (string, error) {
				return rewriteSameOriginProxyPlaylistWithFetchSeq(text, base, HLSVariables{}, &registry, true, owner, fetchSeq)
			}

			master, err := commit(root, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/live\n", 1)
			if err != nil {
				t.Fatalf("master: %v", err)
			}
			variants := wave5PlainTokens(master)
			if len(variants) != 1 {
				t.Fatalf("master variants = %d, want 1", len(variants))
			}
			liveToken := variants[0]
			live := func(dir string, parts int) string {
				var b strings.Builder
				b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n")
				for i := range 10 {
					fmt.Fprintf(&b, "#EXTINF:2,\n/live/%d.ts\n", i)
				}
				for part := range parts {
					fmt.Fprintf(&b, "#EXT-X-PART:DURATION=0.5,URI=\"/live/%s-part-%d.m4s\"\n", dir, part)
				}
				return b.String()
			}

			// The older request finishes first; the newer response arrives afterwards
			// with the lower fetch order.
			olderBody, err := commit(liveToken, live("old", tc.olderParts), 2)
			if err != nil {
				t.Fatalf("older reload: %v", err)
			}
			newerBody, err := commit(liveToken, live("new", tc.newerParts), 1)
			if err != nil {
				t.Fatalf("newer reload: %v", err)
			}
			if got := len(wave5TagTokens(t, newerBody, "#EXT-X-PART")); got != tc.newerParts {
				t.Fatalf("newer response parts = %d, want %d", got, tc.newerParts)
			}
			generation, ok := registry.generations[liveToken]
			if !ok {
				t.Fatal("live variant generation missing")
			}
			wantParts := max(tc.olderParts, tc.newerParts)
			if generation.trailingParts != wantParts {
				t.Fatalf("retained trailing parts = %d, want %d", generation.trailingParts, wantParts)
			}
			if generation.fetchSeq != tc.wantFetchSeq {
				t.Fatalf("retained fetch order = %d, want %d from the response that supplied the URLs", generation.fetchSeq, tc.wantFetchSeq)
			}
			retainedTokens := make([]string, 0, len(generation.references))
			for _, ref := range generation.references {
				retainedTokens = append(retainedTokens, ref.token)
			}
			gotURLs := make([]string, 0, len(retainedTokens))
			for _, token := range retainedTokens {
				got, _, ok := registry.Lookup(token)
				if !ok {
					t.Fatalf("retained part %s is not live", token)
				}
				gotURLs = append(gotURLs, got)
			}
			wantURLs := slices.Clone(tc.retainedURLs)
			slices.Sort(gotURLs)
			slices.Sort(wantURLs)
			if !slices.Equal(gotURLs, wantURLs) {
				t.Fatalf("retained generation references %v, want %v", gotURLs, wantURLs)
			}

			// The part from the losing response is still registered but unretained.
			allParts := append(wave5TagTokens(t, olderBody, "#EXT-X-PART"), wave5TagTokens(t, newerBody, "#EXT-X-PART")...)
			evictedToken := ""
			for _, token := range allParts {
				if got, _, ok := registry.Lookup(token); ok && got == tc.evictedPartURL {
					evictedToken = token
				}
			}
			if evictedToken == "" {
				t.Fatalf("losing response's part %s is not registered", tc.evictedPartURL)
			}

			// Fill the registry past capacity: only the retained generation's part
			// targets are protected, so the losing response's part must be evicted.
			for i := 0; i < maxHLSProxyTargets+16; i++ {
				registry.Register(fmt.Sprintf("https://origin.example/filler/%d.ts", i), HLSVariables{})
			}
			for _, token := range retainedTokens {
				if _, _, ok := registry.Lookup(token); !ok {
					t.Fatalf("retained part %s was evicted under registry pressure", token)
				}
			}
			if _, _, ok := registry.Lookup(evictedToken); ok {
				t.Fatalf("losing response's part %s survived eviction", tc.evictedPartURL)
			}
		})
	}
}

func TestWave5HLSDeltaReloadPreservesSkippedKeysAndMaps(t *testing.T) {
	const (
		windowSize = 4500
		auxSize    = maxHLSProxyTargets - windowSize - 16
	)
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/live\n#EXT-X-STREAM-INF:BANDWIDTH=2000\n/aux\n")
		case "/live":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			switch phase.Load() {
			case 0:
				// Full window: segments 0..4449 use key1/init1; 4450..4499 use key2/init2.
				io.WriteString(w, "#EXT-X-MEDIA-SEQUENCE:100\n")
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/key1.bin\"\n")
				io.WriteString(w, "#EXT-X-MAP:URI=\"/init1.mp4\"\n")
				for i := 0; i < 4450; i++ {
					fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.m4s\n", i)
				}
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/key2.bin\"\n")
				io.WriteString(w, "#EXT-X-MAP:URI=\"/init2.mp4\"\n")
				for i := 4450; i < windowSize; i++ {
					fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.m4s\n", i)
				}
			case 1:
				// Delta window: skips 20..4469 (covering both key1/init1 and key2/init2)
				// and rotates explicit segments 4470..4519 to key3/init3.
				io.WriteString(w, "#EXT-X-MEDIA-SEQUENCE:120\n")
				io.WriteString(w, "#EXT-X-SKIP:SKIPPED-SEGMENTS=4450\n")
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/key3.bin\"\n")
				io.WriteString(w, "#EXT-X-MAP:URI=\"/init3.mp4\"\n")
				for i := 4470; i < 4520; i++ {
					fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.m4s\n", i)
				}
			default:
				// Advance past segment 4450 so key1/init1 are no longer needed by any skipped segment.
				io.WriteString(w, "#EXT-X-MEDIA-SEQUENCE:4560\n")
				io.WriteString(w, "#EXT-X-SKIP:SKIPPED-SEGMENTS=40\n")
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/key3.bin\"\n")
				io.WriteString(w, "#EXT-X-MAP:URI=\"/init3.mp4\"\n")
				for i := 4500; i < 4560; i++ {
					fmt.Fprintf(w, "#EXTINF:2,\n/live/%d.m4s\n", i)
				}
			}
		case "/aux":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			for i := range auxSize {
				fmt.Fprintf(w, "#EXTINF:2,\n/aux/%d.ts\n", i)
			}
		default:
			io.WriteString(w, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	extractTagURIs := func(body, prefix string) []string {
		var out []string
		for line := range strings.SplitSeq(body, "\n") {
			if attrs, ok := strings.CutPrefix(line, prefix); ok {
				if uri := ParseHLSAttrList(attrs)["URI"]; uri != "" {
					out = append(out, uri)
				}
			}
		}
		return out
	}

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	refs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(refs) != 2 {
		t.Fatalf("master = HTTP %d %q", resp.StatusCode, body)
	}
	live, aux := wave5LocalTarget(t, local, refs[0]), wave5LocalTarget(t, local, refs[1])

	resp, fullBody := wave5ProxyGet(t, live, nil)
	fullSegs := wave5MediaReferences(fullBody)
	fullKeys := extractTagURIs(fullBody, "#EXT-X-KEY:")
	fullMaps := extractTagURIs(fullBody, "#EXT-X-MAP:")
	if resp.StatusCode != http.StatusOK || len(fullSegs) != windowSize || len(fullKeys) != 2 || len(fullMaps) != 2 {
		t.Fatalf("full live = HTTP %d segs=%d keys=%d maps=%d", resp.StatusCode, len(fullSegs), len(fullKeys), len(fullMaps))
	}

	// Touch expired segments 0..19 so they sit ahead of key1/init1 in the LRU.
	for i := range 20 {
		wave5AssertSegment(t, local, fullSegs[i], fmt.Sprintf("/live/%d.m4s", i))
	}

	// Delta update rotates to key3/init3 without repeating key1/init1 or key2/init2.
	phase.Store(1)
	resp, deltaBody := wave5ProxyGet(t, live+"?_HLS_skip=YES", nil)
	deltaKeys := extractTagURIs(deltaBody, "#EXT-X-KEY:")
	deltaMaps := extractTagURIs(deltaBody, "#EXT-X-MAP:")
	if resp.StatusCode != http.StatusOK || len(deltaKeys) != 1 || len(deltaMaps) != 1 {
		t.Fatalf("delta live = HTTP %d keys=%d maps=%d", resp.StatusCode, len(deltaKeys), len(deltaMaps))
	}

	// Fill registry via /aux to apply eviction pressure.
	resp, body = wave5ProxyGet(t, aux, nil)
	if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != auxSize {
		t.Fatalf("aux = HTTP %d with %d refs", resp.StatusCode, got)
	}

	// Keys and init maps needed by skipped segments MUST survive registry pressure!
	wave5AssertSegment(t, local, fullKeys[0], "/key1.bin")
	wave5AssertSegment(t, local, fullMaps[0], "/init1.mp4")
	wave5AssertSegment(t, local, fullKeys[1], "/key2.bin")
	wave5AssertSegment(t, local, fullMaps[1], "/init2.mp4")
	wave5AssertSegment(t, local, deltaKeys[0], "/key3.bin")
	wave5AssertSegment(t, local, deltaMaps[0], "/init3.mp4")
	wave5AssertSegment(t, local, fullSegs[20], "/live/20.m4s")
	wave5AssertSegment(t, local, fullSegs[4469], "/live/4469.m4s")

	// Expired segment 0 must have been evicted.
	resp, _ = wave5ProxyGet(t, wave5LocalTarget(t, local, fullSegs[0]), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expired segment 0 = HTTP %d, want 403", resp.StatusCode)
	}
}

func TestWave5HLSRenditionReportOnlyDeltaUnderRegistryPressure(t *testing.T) {
	const (
		windowSize = 4500
		auxSize    = maxHLSProxyTargets - windowSize - 16
	)
	var offset atomic.Int32
	var auxBig atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			// /report is intentionally NOT listed in master; it is only reachable
			// through /primary's EXT-X-RENDITION-REPORT.
			io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\n/primary\n#EXT-X-STREAM-INF:BANDWIDTH=2000\n/aux\n")
		case "/primary":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/primary/0.ts\n#EXT-X-RENDITION-REPORT:URI=\"/report\",LAST-MSN=100\n")
		case "/report":
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			start := int(offset.Load())
			fmt.Fprintf(w, "#EXT-X-MEDIA-SEQUENCE:%d\n", 100+start)
			if start == 0 {
				io.WriteString(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/rkey1.bin\"\n#EXT-X-MAP:URI=\"/rinit1.mp4\"\n")
				for i := range windowSize {
					fmt.Fprintf(w, "#EXTINF:2,\n/report/%d.m4s\n", i)
				}
			} else {
				skipped := windowSize - 100
				fmt.Fprintf(w, "#EXT-X-SKIP:SKIPPED-SEGMENTS=%d\n", skipped)
				fmt.Fprintf(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"/rkey-%d.bin\"\n#EXT-X-MAP:URI=\"/rinit-%d.mp4\"\n", start, start)
				for i := start + skipped; i < start+windowSize; i++ {
					fmt.Fprintf(w, "#EXTINF:2,\n/report/%d.m4s\n", i)
				}
			}
		case "/aux":
			count := auxSize
			if auxBig.Load() {
				count = windowSize
			}
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
			for i := range count {
				fmt.Fprintf(w, "#EXTINF:2,\n/aux/%d.ts\n", i)
			}
		default:
			io.WriteString(w, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	local := wave5Proxy(t, srv.URL+"/master.m3u8")
	resp, body := wave5ProxyGet(t, local, nil)
	masterRefs := wave5MediaReferences(body)
	if resp.StatusCode != http.StatusOK || len(masterRefs) != 2 {
		t.Fatalf("master = HTTP %d %q", resp.StatusCode, body)
	}
	primary, aux := wave5LocalTarget(t, local, masterRefs[0]), wave5LocalTarget(t, local, masterRefs[1])

	resp, primaryBody := wave5ProxyGet(t, primary, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("primary = HTTP %d %q", resp.StatusCode, primaryBody)
	}
	var reportRef string
	for line := range strings.SplitSeq(primaryBody, "\n") {
		if attrs, ok := strings.CutPrefix(line, "#EXT-X-RENDITION-REPORT:"); ok {
			reportRef = ParseHLSAttrList(attrs)["URI"]
		}
	}
	if reportRef == "" {
		t.Fatalf("missing rendition report URI in %q", primaryBody)
	}
	report := wave5LocalTarget(t, local, reportRef)

	// Step 1: Full load of rendition-report-only playlist.
	resp, fullBody := wave5ProxyGet(t, report, nil)
	fullSegs := wave5MediaReferences(fullBody)
	var key1Ref, map1Ref string
	for line := range strings.SplitSeq(fullBody, "\n") {
		if attrs, ok := strings.CutPrefix(line, "#EXT-X-KEY:"); ok {
			key1Ref = ParseHLSAttrList(attrs)["URI"]
		}
		if attrs, ok := strings.CutPrefix(line, "#EXT-X-MAP:"); ok {
			map1Ref = ParseHLSAttrList(attrs)["URI"]
		}
	}
	if resp.StatusCode != http.StatusOK || len(fullSegs) != windowSize || key1Ref == "" || map1Ref == "" {
		t.Fatalf("full report = HTTP %d segs=%d key=%q map=%q", resp.StatusCode, len(fullSegs), key1Ref, map1Ref)
	}

	// Move expired segments 0..19 ahead of skipped segments in the LRU.
	for i := range 20 {
		wave5AssertSegment(t, local, fullSegs[i], fmt.Sprintf("/report/%d.m4s", i))
	}

	// Step 2: Consecutive delta loads on the rendition-report-only playlist.
	for _, off := range []int32{10, 20} {
		offset.Store(off)
		resp, deltaBody := wave5ProxyGet(t, report+"?_HLS_skip=YES", nil)
		if got := len(wave5MediaReferences(deltaBody)); resp.StatusCode != http.StatusOK || got != 100 {
			t.Fatalf("delta report off=%d = HTTP %d with %d refs", off, resp.StatusCode, got)
		}
	}

	// Step 3: Apply registry pressure via /aux; skipped segments and their key/map
	// must survive while expired segments 0..19 are evicted first.
	resp, body = wave5ProxyGet(t, aux, nil)
	if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != auxSize {
		t.Fatalf("aux = HTTP %d with %d refs", resp.StatusCode, got)
	}
	for _, idx := range []int{20, 39, 4419} {
		wave5AssertSegment(t, local, fullSegs[idx], fmt.Sprintf("/report/%d.m4s", idx))
	}
	wave5AssertSegment(t, local, key1Ref, "/rkey1.bin")
	wave5AssertSegment(t, local, map1Ref, "/rinit1.mp4")

	resp, _ = wave5ProxyGet(t, wave5LocalTarget(t, local, fullSegs[0]), nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expired report segment 0 = HTTP %d, want 403", resp.StatusCode)
	}

	// Step 4: Verify the rendition-report history does NOT pin budget when a
	// root-followed rendition needs 4500 segments (4500 + 4500 > 8192).
	auxBig.Store(true)
	resp, body = wave5ProxyGet(t, aux, nil)
	if got := len(wave5MediaReferences(body)); resp.StatusCode != http.StatusOK || got != windowSize {
		t.Fatalf("large root-followed aux = HTTP %d with %d refs, want 200 (rendition report must not pin budget)", resp.StatusCode, got)
	}
}

func TestWave5HLSVariablesDoNotPinSourceManifest(t *testing.T) {
	baseURL, err := url.Parse("https://origin.example/master.m3u8?token=secret123")
	if err != nil {
		t.Fatal(err)
	}
	manifest := "#EXTM3U\n" +
		"#EXT-X-DEFINE:NAME=\"host\",VALUE=\"cdn.example\"\n" +
		"#EXT-X-DEFINE:QUERYPARAM=\"token\"\n" +
		strings.Repeat("#padding-line-to-make-the-source-manifest-large\n", 4096) +
		"#EXT-X-STREAM-INF:BANDWIDTH=1000\n" +
		"https://{$host}/child.m3u8\n"
	manifestStart := uintptr(unsafe.Pointer(unsafe.StringData(manifest)))
	manifestEnd := manifestStart + uintptr(len(manifest))

	_, vars, err := ExpandHLSPlaylistWithVariablesBounded(manifest, baseURL, HLSVariables{}, 0)
	if err != nil {
		t.Fatalf("ExpandHLSPlaylistWithVariablesBounded: %v", err)
	}
	assertOutside := func(label, s string, start, end uintptr) {
		t.Helper()
		if len(s) == 0 {
			return
		}
		ptr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		if ptr >= start && ptr < end {
			t.Errorf("%s (%q) points into source manifest buffer", label, s)
		}
	}
	if len(vars.values) != 2 || len(vars.queryOrigins) != 1 {
		t.Fatalf("unexpected variable snapshot: values=%v queryOrigins=%v", vars.values, vars.queryOrigins)
	}
	for k, v := range vars.values {
		assertOutside("values key", k, manifestStart, manifestEnd)
		assertOutside("values value", v, manifestStart, manifestEnd)
	}
	for k, v := range vars.queryOrigins {
		assertOutside("queryOrigins key", k, manifestStart, manifestEnd)
		assertOutside("queryOrigins value", v, manifestStart, manifestEnd)
	}
	assertOutside("definitions", vars.definitions, manifestStart, manifestEnd)
	assertOutside("staticDefinitions", vars.staticDefinitions, manifestStart, manifestEnd)

	// Also verify IMPORT in a child manifest does not pin the child manifest buffer.
	childManifest := "#EXTM3U\n" +
		"#EXT-X-DEFINE:IMPORT=\"host\"\n" +
		"#EXT-X-DEFINE:IMPORT=\"token\"\n" +
		strings.Repeat("#child-padding-line\n", 4096) +
		"#EXTINF:2,\nhttps://{$host}/seg.ts\n"
	childStart := uintptr(unsafe.Pointer(unsafe.StringData(childManifest)))
	childEnd := childStart + uintptr(len(childManifest))
	_, childVars, err := ExpandHLSPlaylistWithVariablesBounded(childManifest, baseURL, vars, 0)
	if err != nil {
		t.Fatalf("child ExpandHLSPlaylistWithVariablesBounded: %v", err)
	}
	for k, v := range childVars.values {
		assertOutside("child values key", k, childStart, childEnd)
		assertOutside("child values value", v, childStart, childEnd)
	}
	for k, v := range childVars.queryOrigins {
		assertOutside("child queryOrigins key", k, childStart, childEnd)
		assertOutside("child queryOrigins value", v, childStart, childEnd)
	}
}
