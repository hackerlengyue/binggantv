package player

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/source"
)

// AGY Wave-4 Lane L7 (Codex 6.2 Sol High Re-Review #9) finding 1:
// an IPv4 literal written with a DNS root dot ("127.0.0.1.") is a DNS name,
// not the address "127.0.0.1". Both origin helpers stripped the dot before
// checking for an IP literal, so the dotted spelling collapsed onto the
// undotted origin: redirect scoping, HLS probes, playback and the cookie jar
// all treated them as the same origin.
func TestAGYWave4LaneL7NumericDNSRootDotStaysDistinct(t *testing.T) {
	undottedOrigin := canonicalOrigin("http://127.0.0.1/live.m3u8")
	undottedRedirect := canonicalRedirectOrigin("http://127.0.0.1/live.m3u8")
	if undottedOrigin == "" || undottedRedirect == "" {
		t.Fatalf("undotted origin helpers returned empty: %q %q", undottedOrigin, undottedRedirect)
	}
	for _, host := range []string{"127.0.0.1.", "127.0.0.1。", "127.0.0.1．"} {
		raw := "http://" + host + "/live.m3u8"
		gotOrigin := canonicalOrigin(raw)
		gotRedirect := canonicalRedirectOrigin(raw)
		if gotOrigin == "" || gotOrigin == undottedOrigin {
			t.Errorf("canonicalOrigin(%q) = %q, must differ from undotted %q", raw, gotOrigin, undottedOrigin)
		}
		if gotRedirect == "" || gotRedirect == undottedRedirect {
			t.Errorf("canonicalRedirectOrigin(%q) = %q, must differ from undotted %q", raw, gotRedirect, undottedRedirect)
		}
	}

	// The distinction must hold across the redirect scope: a Location that only
	// adds the DNS root dot is cross-origin and loses the origin's credentials.
	opts := StreamOptions{Headers: map[string]string{"Authorization": "Bearer secret"}}
	scope := scopeRTSPRedirect("http://127.0.0.1/live.m3u8", "http://127.0.0.1./next.m3u8", opts)
	if scope.Refused {
		t.Fatal("root-dotted redirect was refused")
	}
	if got, ok := localTestHeaderValue(scope.Headers, "Authorization"); ok {
		t.Errorf("root-dotted redirect kept the origin's Authorization = %q", got)
	}

	// Origin-scoped cookies follow the same boundary.
	jar := newOriginScopedCookieJar()
	plain, err := url.Parse("http://127.0.0.1/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	dotted, err := url.Parse("http://127.0.0.1./variant.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(plain, []*http.Cookie{{Name: "sid", Value: "secret"}})
	if got := jar.Cookies(dotted); len(got) != 0 {
		t.Fatalf("cookie jar leaked cookies across the DNS root dot: %+v", got)
	}
}

// AGY Wave-4 Lane L7 finding 2: an RTSP redirect strips Connection (and every
// field it nominated) from the adopted header map, so the nomination survives
// only in opts.nominatedHeaders. The fusion audio options used to recompute
// the nomination from the already-stripped map, losing it; the audio probe and
// playback could then send the nominated User-Agent and synthesize Basic
// Authorization from the audio URL's userinfo.
func TestAGYWave4LaneL7FusionAudioKeepsCapturedConnectionNomination(t *testing.T) {
	const configuredUA = "Kankan-Review9/1.0"
	var mu sync.Mutex
	var seen []http.Header
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/aac")
		w.Header().Set("Content-Length", "5")
		_, _ = io.WriteString(w, "audio")
	}))
	defer audio.Close()
	audioURL, err := url.Parse(audio.URL)
	if err != nil {
		t.Fatal(err)
	}
	audioWithUser := "http://user:pass@" + audioURL.Host + "/audio.aac"

	// StartSession's RTSP redirect adoption: a cross-origin Location drops the
	// Connection field and the fields it nominated from the header map.
	opts := StreamOptions{
		URL:          "rtsp://127.0.0.1/live",
		RTSPRedirect: true,
		UserAgent:    configuredUA,
		Referer:      "http://127.0.0.1/portal",
		Headers: map[string]string{
			"Connection":    "User-Agent, Authorization",
			"Authorization": "Bearer primary-secret",
		},
		DisableSystemProxy: true,
		Timeout:            3 * time.Second,
	}
	scoped := scopeRTSPRedirect(opts.URL, "https://primary.example/live.m3u8", opts)
	if scoped.Refused {
		t.Fatal("cross-origin redirect was refused")
	}
	nominated := opts.connectionNominated()
	if !nominatedHas(nominated, "user-agent") || !nominatedHas(nominated, "authorization") {
		t.Fatalf("setup lost the Connection nomination: %v", nominated)
	}
	opts.nominatedHeaders = nominated
	opts.URL = scoped.URL
	opts.Headers = scoped.Headers
	opts.Referer = scoped.Referer
	opts.UserAgent = ""
	if _, ok := localTestHeaderValue(opts.Headers, "Connection"); ok {
		t.Fatal("setup kept Connection in the stripped header map")
	}
	opts.FusionAudioURL = audioWithUser

	audioOpts := fusionAudioOptions(opts)
	if !nominatedHas(audioOpts.connectionNominated(), "user-agent") {
		t.Fatal("fusion audio options lost the nominated User-Agent")
	}
	if !nominatedHas(audioOpts.connectionNominated(), "authorization") {
		t.Fatal("fusion audio options lost the nominated Authorization")
	}

	// The probe sends its own requests through the derived options.
	_ = probeHTTPMedia(t.Context(), audioOpts)

	// The playback proxy session inherits the same options.
	relay := NewRelayServer(false)
	defer relay.Close()
	addr, epoch, _, err := relay.ensureStarted()
	if err != nil {
		t.Fatal(err)
	}
	audioSess, err := relay.startHTTPProxySession(t.Context(), addr, epoch, audioOpts, "", nil)
	if err != nil {
		t.Fatalf("start audio proxy session: %v", err)
	}
	defer audioSess.Stop()
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Get(audioSess.LocalURL)
	if err != nil {
		t.Fatalf("fetch audio proxy session: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	mu.Lock()
	headers := append([]http.Header(nil), seen...)
	mu.Unlock()
	if len(headers) < 2 {
		t.Fatalf("audio origin saw %d requests, want probe and playback", len(headers))
	}
	for _, h := range headers {
		if got := h.Get("User-Agent"); got != "" {
			t.Errorf("audio origin received User-Agent %q despite the nomination", got)
		}
		if got := h.Get("Authorization"); got != "" {
			t.Errorf("audio origin received Authorization %q despite the nomination", got)
		}
	}
}

// AGY Wave-4 Lane L7 finding 3: a Connection header that nominates Range,
// If-Range or Accept-Encoding makes those fields hop-by-hop. The probe and the
// playback fetch used to set Range/If-Range/Accept-Encoding after filtering,
// and net/http's transport injects its own Accept-Encoding: gzip on any GET
// without a Range, so the nomination leaked onto the wire (including across
// redirect hops).
func TestAGYWave4LaneL7NominatedRangeAndEncodingStayOffWire(t *testing.T) {
	type recorded struct {
		method string
		path   string
		header http.Header
	}
	assertQuiet := func(t *testing.T, seen []recorded) {
		t.Helper()
		if len(seen) == 0 {
			t.Fatal("origin saw no requests")
		}
		for _, req := range seen {
			for _, name := range []string{"Range", "If-Range", "Accept-Encoding"} {
				if got := req.header.Get(name); got != "" {
					t.Errorf("%s %s sent %s = %q, must stay off the wire", req.method, req.path, name, got)
				}
			}
		}
	}
	sawHeader := func(seen []recorded, name, want string) bool {
		for _, req := range seen {
			if req.header.Get(name) == want {
				return true
			}
		}
		return false
	}

	t.Run("probe", func(t *testing.T) {
		var mu sync.Mutex
		var seen []recorded
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, recorded{method: r.Method, path: r.URL.Path, header: r.Header.Clone()})
			mu.Unlock()
			// Both a media body and a media playlist exercise the ranged and
			// the full-GET (transport gzip) request builders.
			if r.URL.Path == "/live.m3u8" {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n#EXT-X-ENDLIST\n")
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "4")
			_, _ = io.WriteString(w, "data")
		}))
		defer origin.Close()

		run := func(t *testing.T, path string, headers map[string]string) []recorded {
			t.Helper()
			_ = probeHTTPMedia(t.Context(), StreamOptions{
				URL:                origin.URL + path,
				Headers:            headers,
				DisableSystemProxy: true,
				Timeout:            3 * time.Second,
			})
			mu.Lock()
			defer mu.Unlock()
			out := append([]recorded(nil), seen...)
			seen = nil
			return out
		}

		// Control first: without a nomination the probe asks for a byte range
		// and negotiates gzip, proving the assertions can see those fields.
		if control := run(t, "/live.mp4", nil); !sawHeader(control, "Range", "bytes=0-511") {
			t.Fatalf("control probe sent no Range: %v", control)
		}
		if control := run(t, "/live.m3u8", nil); !sawHeader(control, "Accept-Encoding", "gzip") {
			t.Fatalf("control playlist probe did not negotiate gzip: %v", control)
		}

		nominated := map[string]string{"Connection": "Range, If-Range, Accept-Encoding"}
		assertQuiet(t, run(t, "/live.mp4", nominated))
		assertQuiet(t, run(t, "/live.m3u8", nominated))
	})

	t.Run("playback", func(t *testing.T) {
		var mu sync.Mutex
		var seen []recorded
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, recorded{method: r.Method, path: r.URL.Path, header: r.Header.Clone()})
			mu.Unlock()
			if r.URL.Path == "/live.mp4" {
				http.Redirect(w, r, "/final.mp4", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "4")
			_, _ = io.WriteString(w, "data")
		}))
		defer origin.Close()

		run := func(t *testing.T, headers map[string]string) []recorded {
			t.Helper()
			relay := NewRelayServer(false)
			defer relay.Close()
			addr, epoch, _, err := relay.ensureStarted()
			if err != nil {
				t.Fatal(err)
			}
			sess, err := relay.startHTTPProxySession(t.Context(), addr, epoch, StreamOptions{
				URL:                origin.URL + "/live.mp4",
				Headers:            headers,
				DisableSystemProxy: true,
				Timeout:            3 * time.Second,
			}, "", nil)
			if err != nil {
				t.Fatalf("start proxy session: %v", err)
			}
			defer sess.Stop()
			req, err := http.NewRequest(http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-3")
			req.Header.Set("If-Range", `"etag"`)
			resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
			if err != nil {
				t.Fatalf("fetch proxy session: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			out := append([]recorded(nil), seen...)
			seen = nil
			return out
		}

		// Control: downstream seek headers reach the origin when nothing is
		// nominated, including the redirect hop.
		control := run(t, nil)
		if !sawHeader(control, "Range", "bytes=0-3") || !sawHeader(control, "If-Range", `"etag"`) {
			t.Fatalf("control playback did not forward the seek headers: %v", control)
		}
		var redirectHop bool
		for _, req := range control {
			if req.path == "/final.mp4" && req.header.Get("Range") == "bytes=0-3" {
				redirectHop = true
			}
		}
		if !redirectHop {
			t.Fatalf("control redirect hop lost the seek headers: %v", control)
		}

		nominated := map[string]string{"Connection": "Range, If-Range, Accept-Encoding"}
		assertQuiet(t, run(t, nominated))
	})
}

// Codex Re-Review #10 Finding 1: playback fetches with Connection: Accept-Encoding
// must reuse the session's pre-configured DisableCompression transport across
// segments (preserving HTTP keep-alive and ensuring Session.Stop closes all idle
// connections cleanly).
func TestAGYWave4LaneL7NominatedAcceptEncodingReusesSessionTransport(t *testing.T) {
	var mu sync.Mutex
	var remoteAddrs []string
	var acceptEncodings []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if strings.HasSuffix(r.URL.Path, ".ts") {
			remoteAddrs = append(remoteAddrs, r.RemoteAddr)
			acceptEncodings = append(acceptEncodings, r.Header.Get("Accept-Encoding"))
		}
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n#EXTINF:4.0,\nseg2.ts\n#EXT-X-ENDLIST\n")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "ts-payload")
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL: origin.URL + "/live.m3u8",
		Headers: map[string]string{
			"Connection":      "Accept-Encoding",
			"Accept-Encoding": "br",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	// Fetch rewritten playlist and extract the two proxied segment URLs.
	plResp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET playlist: %v", err)
	}
	plBody, _ := io.ReadAll(plResp.Body)
	plResp.Body.Close()

	var segURLs []string
	base, _ := url.Parse(sess.LocalURL)
	for _, line := range strings.Split(string(plBody), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := base.Parse(line)
		if err != nil {
			t.Fatalf("parse segment URL %q: %v", line, err)
		}
		segURLs = append(segURLs, u.String())
	}
	if len(segURLs) != 2 {
		t.Fatalf("expected 2 segment URLs, got %d in %q", len(segURLs), string(plBody))
	}
	for _, segURL := range segURLs {
		resp, err := http.Get(segURL)
		if err != nil {
			t.Fatalf("GET segment %s: %v", segURL, err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}

	mu.Lock()
	addrs := append([]string(nil), remoteAddrs...)
	encs := append([]string(nil), acceptEncodings...)
	mu.Unlock()
	if len(addrs) != 2 {
		t.Fatalf("expected 2 segment hits, got %d", len(addrs))
	}
	for i, enc := range encs {
		if enc != "" {
			t.Fatalf("segment %d sent nominated Accept-Encoding %q", i, enc)
		}
	}
	if addrs[0] != addrs[1] {
		t.Fatalf("segments did not reuse keep-alive connection: %q != %q", addrs[0], addrs[1])
	}
}

// Codex Re-Review #10 Finding 2: standalone ResolveHLSPreselect with nil client
// or source.DefaultHTTPClient must suppress Accept-Encoding: gzip when nominated.
func TestAGYWave4LaneL7StandaloneResolveHLSPreselectSuppressesNominatedAcceptEncoding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client func() *http.Client
	}{
		{name: "nil default client", client: func() *http.Client { return nil }},
		{name: "source.DefaultHTTPClient", client: func() *http.Client { return source.DefaultHTTPClient(5 * time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var gotEnc []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotEnc = append(gotEnc, r.Header.Get("Accept-Encoding"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=1280x720\n720p.m3u8\n")
			}))
			defer srv.Close()

			res, err := ResolveHLSPreselect(context.Background(), tc.client(), srv.URL+"/master.m3u8", DPIMain, map[string]string{
				"Connection":      "Accept-Encoding",
				"Accept-Encoding": "gzip",
			}, "TestUA/1.0")
			if err != nil {
				t.Fatalf("ResolveHLSPreselect: %v", err)
			}
			if res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
				t.Fatalf("unexpected resolution: %+v", res)
			}
			mu.Lock()
			encs := append([]string(nil), gotEnc...)
			mu.Unlock()
			if len(encs) == 0 {
				t.Fatal("origin never received preselect request")
			}
			for i, enc := range encs {
				if enc != "" {
					t.Fatalf("request %d sent nominated Accept-Encoding %q", i, enc)
				}
			}
		})
	}
}

// Codex Re-Review #11 Findings 1, 2, 3:
//  1. Standalone ResolveHLSPreselect with Connection: Accept-Encoding must
//     preserve a caller's source.WithRestrictedDialGuard (blocking restricted
//     dials even on an initially restricted host, and preserving its proxy policy).
//  2. Standalone ResolveHLSPreselect with nil client + Connection: Accept-Encoding
//     must preserve source.DefaultHTTPClient's retry/backoff on transient EOF.
//  3. A supplied client with nil Transport must not panic when http.DefaultTransport
//     has been replaced with a custom non-*http.Transport RoundTripper.
func TestAGYWave4LaneL7StandalonePreselectPreservesGuardRetryAndCustomDefault(t *testing.T) {
	t.Run("preserves restricted dial guard on loopback target", func(t *testing.T) {
		var hits sync.Mutex
		hitCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Lock()
			hitCount++
			hits.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n720p.m3u8\n")
		}))
		defer srv.Close()

		guarded := source.WithRestrictedDialGuard(&http.Client{Timeout: 5 * time.Second})
		defer guarded.CloseIdleConnections()

		_, err := ResolveHLSPreselect(context.Background(), guarded, srv.URL+"/master.m3u8", DPIMain, map[string]string{
			"Connection": "Accept-Encoding",
		}, "TestUA/1.0")
		if err == nil {
			t.Fatal("expected restricted dial guard to reject loopback target, got nil error")
		}
		hits.Lock()
		gotHits := hitCount
		hits.Unlock()
		if gotHits != 0 {
			t.Fatalf("restricted dial guard was bypassed: server received %d hits", gotHits)
		}
	})

	t.Run("preserves retry on transient EOF for nil client", func(t *testing.T) {
		var mu sync.Mutex
		attempts := 0
		var gotEnc []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			attempts++
			n := attempts
			gotEnc = append(gotEnc, r.Header.Get("Accept-Encoding"))
			mu.Unlock()
			if n == 1 {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n720p.m3u8\n")
		}))
		defer srv.Close()

		res, err := ResolveHLSPreselect(context.Background(), nil, srv.URL+"/master.m3u8", DPIMain, map[string]string{
			"Connection": "Accept-Encoding",
		}, "TestUA/1.0")
		if err != nil {
			t.Fatalf("expected transient EOF retry to succeed, got %v", err)
		}
		if res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
			t.Fatalf("unexpected resolution: %+v", res)
		}
		mu.Lock()
		gotAttempts := attempts
		encs := append([]string(nil), gotEnc...)
		mu.Unlock()
		if gotAttempts < 2 {
			t.Fatalf("expected at least 2 attempts (retry), got %d", gotAttempts)
		}
		for i, enc := range encs {
			if enc != "" {
				t.Fatalf("attempt %d sent nominated Accept-Encoding %q", i, enc)
			}
		}
	})

	t.Run("nil Transport with custom DefaultTransport does not panic", func(t *testing.T) {
		origDefault := http.DefaultTransport
		defer func() { http.DefaultTransport = origDefault }()

		called := false
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n720p.m3u8\n")),
				Request:    req,
			}, nil
		})

		res, err := ResolveHLSPreselect(context.Background(), &http.Client{Timeout: 5 * time.Second}, "http://127.0.0.1/master.m3u8", DPIMain, map[string]string{
			"Connection": "Accept-Encoding",
		}, "TestUA/1.0")
		if err != nil {
			t.Fatalf("ResolveHLSPreselect failed: %v", err)
		}
		if !called || res == nil || !strings.HasSuffix(res.URL, "/720p.m3u8") {
			t.Fatalf("unexpected result: called=%v res=%+v", called, res)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
