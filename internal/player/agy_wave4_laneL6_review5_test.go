package player

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// AGY Wave-4 Lane L6 (Codex 6.2 Sol High Re-Review #5) finding 1:
// Go preserves a custom Host override across a non-absolute redirect (a
// relative path, and also a scheme-relative "//host/path" Location). The
// relay's cross-origin credential strip deleted headers but left req.Host
// untouched, so the new origin received the previous origin's virtual Host.
func TestAGYWave4LaneL6CrossOriginRedirectClearsCustomHost(t *testing.T) {
	const virtualHost = "virtual.origin.example"

	var mu sync.Mutex
	var seen []string
	record := func(host string) {
		mu.Lock()
		seen = append(seen, host)
		mu.Unlock()
	}

	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r.Host)
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()
	destURL, err := url.Parse(dest.URL)
	if err != nil {
		t.Fatal(err)
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			// Scheme-relative: no scheme, so net/http treats it as a relative
			// redirect and carries the custom Host override along.
			http.Redirect(w, r, "//"+destURL.Host+"/next", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/same-next", http.StatusFound)
		case "/same-next":
			record(r.Host)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	fetch := func(t *testing.T, path string) string {
		t.Helper()
		client := wrapRelayScopedClientNominated(origin.Client(), nil, origin.URL+path, true, nil)
		req, err := http.NewRequest(http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = virtualHost
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			t.Fatalf("redirect for %s reached no destination request", path)
		}
		host := seen[len(seen)-1]
		seen = seen[:len(seen)-1]
		return host
	}

	if got := fetch(t, "/cross"); got == virtualHost {
		t.Errorf("cross-origin destination received the previous origin's virtual Host %q", got)
	}
	if got := fetch(t, "/same"); got != virtualHost {
		t.Errorf("same-origin redirect Host = %q, want the custom Host preserved (%q)", got, virtualHost)
	}
}

// AGY Wave-4 Lane L6 (Codex 6.2 Sol High Re-Review #5) finding 2:
// net/http adds jar cookies inside Client.send after CheckRedirect returns, so
// deleting the nominated Cookie header there cannot stop a Set-Cookie from the
// first response being replayed on the next hop. A nominated Cookie must keep
// the jar detached from the client for the whole redirect chain.
func TestAGYWave4LaneL6NominatedCookieNotResentOnRedirect(t *testing.T) {
	var mu sync.Mutex
	var next []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.SetCookie(w, &http.Cookie{Name: "lane6session", Value: "sid=secret", Path: "/"})
			http.Redirect(w, r, "/next", http.StatusFound)
		case "/next":
			mu.Lock()
			next = append(next, r.Header.Clone())
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	startURL, err := url.Parse(srv.URL + "/start")
	if err != nil {
		t.Fatal(err)
	}

	do := func(t *testing.T, nominated map[string]struct{}) (http.Header, *originScopedCookieJar) {
		t.Helper()
		jar := newOriginScopedCookieJar()
		client := wrapRelayScopedClientNominated(srv.Client(), jar, srv.URL+"/start", true, nominated)
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("redirect request: %v", err)
		}
		_ = resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		if len(next) == 0 {
			t.Fatal("redirect hop did not reach /next")
		}
		h := next[len(next)-1]
		next = next[:len(next)-1]
		return h, jar
	}

	h, jar := do(t, map[string]struct{}{"cookie": {}})
	if got := h.Get("Cookie"); got != "" {
		t.Errorf("nominated Cookie was replayed on the same-origin redirect: %q", got)
	}
	if stored := jar.Cookies(startURL); len(stored) != 0 {
		t.Errorf("nominated Cookie was stored in the jar: %v", stored)
	}

	// Control: without the nomination, the same-origin redirect carries the
	// cookie the jar learned from the first response.
	h, _ = do(t, nil)
	if got := h.Get("Cookie"); !strings.Contains(got, "lane6session=") {
		t.Errorf("control redirect Cookie = %q, want the jar cookie", got)
	}
}

// laneL6StartServer serves canned HTTP/1.1 responses on a raw loopback
// listener. The handler receives the request line and a 1-based request
// ordinal; returning closes the connection, which lets a test deliver fewer
// bytes than Content-Length promised.
func laneL6StartServer(t *testing.T, handle func(conn net.Conn, requestLine string, n int)) (baseURL string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	requests := 0
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			requests++
			n := requests
			mu.Unlock()
			go func(conn net.Conn, n int) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				for {
					header, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if header == "\r\n" || header == "\n" {
						break
					}
				}
				handle(conn, strings.TrimSpace(line), n)
			}(conn, n)
		}
	}()
	return "http://" + ln.Addr().String()
}

// AGY Wave-4 Lane L6 (Codex 6.2 Sol High Re-Review #5) finding 3:
// probeEntryPlaylistPrefix discarded the body read error, so a response that
// advertised more bytes than it delivered and closed mid-body after sending
// "#EXTM3U" was accepted as a playlist and escalated an ordinary MP4 entry to
// the full media probe. A truncated body is inconclusive, not a match.
func TestAGYWave4LaneL6TruncatedEntryPrefixIsInconclusive(t *testing.T) {
	truncatedURL := laneL6StartServer(t, func(conn net.Conn, _ string, _ int) {
		// Content-Length promises 200 bytes, but only the playlist signature is
		// delivered before the connection closes: net/http reports
		// io.ErrUnexpectedEOF from the body.
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.apple.mpegurl\r\nContent-Length: 200\r\nConnection: close\r\n\r\n")
		_, _ = io.WriteString(conn, "#EXTM3U\n#EXT-X-VERSION:3\n")
	})
	opts := StreamOptions{URL: truncatedURL + "/clip.mp4", DisableSystemProxy: true, Timeout: 5 * time.Second}
	if probeEntryPlaylistPrefix(t.Context(), opts) {
		t.Fatal("truncated entry response was accepted as an HLS playlist prefix")
	}

	cleanURL := laneL6StartServer(t, func(conn net.Conn, _ string, _ int) {
		const body = "#EXTM3U\n"
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.apple.mpegurl\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\nConnection: close\r\n\r\n"+body)
	})
	cleanOpts := opts
	cleanOpts.URL = cleanURL + "/clip.mp4"
	if !probeEntryPlaylistPrefix(t.Context(), cleanOpts) {
		t.Fatal("clean complete short playlist prefix was rejected")
	}
}

// AGY Wave-4 Lane L6 (Codex 6.2 Sol High Re-Review #5) finding 3, end to end:
// a truncated entry sniff must keep the native MP4 proxy fast path instead of
// running the full media probe that escalates the entry to FFmpeg.
func TestAGYWave4LaneL6TruncatedEntryPrefixKeepsProxyFastPath(t *testing.T) {
	mp4 := laneL5TestH264MP4()
	baseURL := laneL6StartServer(t, func(conn net.Conn, requestLine string, n int) {
		if n == 1 {
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.apple.mpegurl\r\nContent-Length: 200\r\nConnection: close\r\n\r\n")
			_, _ = io.WriteString(conn, "#EXTM3U\n#EXT-X-VERSION:3\n")
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: video/mp4\r\nAccept-Ranges: none\r\nContent-Length: "+strconv.Itoa(len(mp4))+"\r\nConnection: close\r\n\r\n")
		if !strings.HasPrefix(requestLine, http.MethodHead+" ") {
			_, _ = conn.Write(mp4)
		}
	})

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                baseURL + "/clip.mp4",
		HLSPreselect:       true,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()
	if sess.RelayMode != "hls-proxy" {
		t.Fatalf("RelayMode = %q, want hls-proxy after a truncated sniff", sess.RelayMode)
	}
	if sess.entryIsPlaylist {
		t.Fatal("truncated sniff classified the plain MP4 entry as a playlist")
	}
	if !strings.Contains(sess.LocalURL, "stream.mp4") {
		t.Fatalf("LocalURL = %q, want the native .mp4 proxy fast path", sess.LocalURL)
	}
}

// AGY Wave-4 Lane L6 (Codex 6.2 Sol High Re-Review #5) finding 4:
// deleting the User-Agent key makes net/http send its own "Go-http-client/1.1"
// on the wire. A Connection-nominated User-Agent must keep the key present
// with an empty value so no agent at all is sent, on the entry sniff and on
// the full media probe alike.
func TestAGYWave4LaneL6NominatedUserAgentAbsentOnProbes(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "none")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	probe := func(t *testing.T, userAgent string) {
		t.Helper()
		mu.Lock()
		seen = nil
		mu.Unlock()
		opts := StreamOptions{
			URL:                srv.URL + "/clip.mp4",
			UserAgent:          userAgent,
			HLSPreselect:       true,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
			Headers:            map[string]string{"Connection": "User-Agent"},
		}
		if probeEntryPlaylistPrefix(t.Context(), opts) {
			t.Fatal("MP4 body was accepted as an HLS playlist prefix")
		}
		_ = probeHTTPMedia(t.Context(), opts)

		mu.Lock()
		headers := append([]http.Header(nil), seen...)
		mu.Unlock()
		if len(headers) < 2 {
			t.Fatalf("saw %d probe requests, want the entry sniff and the media probe", len(headers))
		}
		for i, h := range headers {
			if values, exists := h["User-Agent"]; exists {
				t.Errorf("probe request %d sent a nominated User-Agent %q", i, values)
			}
		}
	}

	t.Run("configured agent", func(t *testing.T) { probe(t, "Kankan-Secret/1.0") })
	t.Run("fallback agent", func(t *testing.T) { probe(t, "") })
}

// Codex Re-Review #6 Finding 1: a scheme-relative redirect from a search-relative
// hostname ("cam.example") to its DNS-rooted spelling ("cam.example.") is cross-origin
// and must clear custom Host overrides and credential headers.
func TestAGYWave4LaneL6TrailingDotRedirectClearsCustomHost(t *testing.T) {
	base := &http.Client{}
	wrapped := wrapRelayScopedClientNominated(base, nil, "http://cam.example/start", true, nil)

	firstReq, err := http.NewRequest(http.MethodGet, "http://cam.example/start", nil)
	if err != nil {
		t.Fatalf("new first request: %v", err)
	}
	firstReq.Host = "virtual.origin.example"
	firstReq.Header.Set("Authorization", "Bearer secret")

	nextReq, err := http.NewRequest(http.MethodGet, "http://cam.example./next", nil)
	if err != nil {
		t.Fatalf("new next request: %v", err)
	}
	nextReq.Host = "virtual.origin.example"
	nextReq.Header.Set("Authorization", "Bearer secret")

	if err := wrapped.CheckRedirect(nextReq, []*http.Request{firstReq}); err != nil {
		t.Fatalf("CheckRedirect returned unexpected error: %v", err)
	}
	if nextReq.Host != "" {
		t.Fatalf("trailing-dot redirect retained custom Host %q", nextReq.Host)
	}
	if got := nextReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("trailing-dot redirect retained Authorization %q", got)
	}
}

// Codex Re-Review #6 Finding 2: a response truncated AFTER the first 512 bytes must
// still be treated as inconclusive (return false) by probeEntryPlaylistPrefix.
func TestAGYWave4LaneL6TruncatedAfter512BytesIsInconclusive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	bodyPrefix := "#EXTM3U\n#EXT-X-VERSION:3\n" + strings.Repeat("# padding-comment-line\n", 30)
	if len(bodyPrefix) <= 512 {
		t.Fatalf("test fixture prefix too short: %d", len(bodyPrefix))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 4096)
		_, _ = conn.Read(buf)
		// Advertise more bytes than we send, send >512 bytes starting with #EXTM3U, then drop TCP.
		resp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			len(bodyPrefix)+512, bodyPrefix)
		_, _ = io.WriteString(conn, resp)
	}()

	opts := StreamOptions{
		URL:     "http://" + ln.Addr().String() + "/stream",
		Timeout: 2 * time.Second,
	}
	if got := probeEntryPlaylistPrefix(context.Background(), opts); got {
		t.Fatal("probeEntryPlaylistPrefix returned true for response truncated after 512 bytes")
	}
	<-done
}

// Codex Re-Review #6 Finding 3: noncanonical header keys inserted by a caller's
// CheckRedirect must still be stripped when nominated by Connection.
func TestAGYWave4LaneL6RedirectStripsNoncanonicalNominatedKeys(t *testing.T) {
	base := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			req.Header["cookie"] = []string{"sid=leaked"}
			req.Header["user-agent"] = []string{"EvilLowercaseUA/1.0"}
			req.Header["x-hop"] = []string{"leaked-hop"}
			return nil
		},
	}
	nominated := map[string]struct{}{
		"cookie":     {},
		"user-agent": {},
		"x-hop":      {},
	}
	wrapped := wrapRelayScopedClientNominated(base, nil, "http://127.0.0.1:8080/start", true, nominated)

	firstReq, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/start", nil)
	if err != nil {
		t.Fatalf("new first request: %v", err)
	}
	nextReq, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/next", nil)
	if err != nil {
		t.Fatalf("new next request: %v", err)
	}

	if err := wrapped.CheckRedirect(nextReq, []*http.Request{firstReq}); err != nil {
		t.Fatalf("CheckRedirect returned unexpected error: %v", err)
	}
	if _, exists := nextReq.Header["cookie"]; exists {
		t.Fatalf("noncanonical nominated cookie survived: %v", nextReq.Header["cookie"])
	}
	if _, exists := nextReq.Header["x-hop"]; exists {
		t.Fatalf("noncanonical nominated x-hop survived: %v", nextReq.Header["x-hop"])
	}
	if _, exists := nextReq.Header["user-agent"]; exists {
		t.Fatalf("noncanonical nominated user-agent survived: %v", nextReq.Header["user-agent"])
	}
	if got, exists := nextReq.Header["User-Agent"]; !exists || len(got) != 1 || got[0] != "" {
		t.Fatalf("canonical User-Agent sentinel missing: exists=%v got=%v", exists, got)
	}
}

// Codex Re-Review #7 Finding 1: canonicalOrigin must keep DNS-rooted hostnames
// distinct from search-relative hostnames so HLS variant probes, playback, and
// origin-scoped cookies enforce the same boundary as redirects.
func TestAGYWave4LaneL6CanonicalOriginDistinguishesTrailingDot(t *testing.T) {
	undotted := canonicalOrigin("http://cam.example/live.m3u8")
	dotted := canonicalOrigin("http://cam.example./live.m3u8")
	if undotted == "" || dotted == "" {
		t.Fatalf("expected non-empty origins, got undotted=%q dotted=%q", undotted, dotted)
	}
	if undotted == dotted {
		t.Fatalf("canonicalOrigin collapsed dotted and undotted hosts: %q == %q", undotted, dotted)
	}
	jar := newOriginScopedCookieJar()
	uUndotted, _ := url.Parse("http://cam.example/live.m3u8")
	uDotted, _ := url.Parse("http://cam.example./variant.m3u8")
	jar.SetCookies(uUndotted, []*http.Cookie{{Name: "sid", Value: "secret"}})
	if got := jar.Cookies(uDotted); len(got) != 0 {
		t.Fatalf("cookie jar leaked undotted cookies to dotted host: %+v", got)
	}
}

// Codex Re-Review #7 Finding 2: probeEntryPlaylistPrefix must reject 206 Partial
// Content and 200 OK responses carrying a partial Content-Range as inconclusive.
func TestAGYWave4LaneL6EntrySniffRejectsPartialResponses(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		contentRange string
		want         bool
	}{
		{name: "206 partial content", status: http.StatusPartialContent, contentRange: "bytes 0-29/100", want: false},
		{name: "200 with partial Content-Range", status: http.StatusOK, contentRange: "bytes 0-29/100", want: false},
		{name: "200 with unknown total Content-Range", status: http.StatusOK, contentRange: "bytes 0-29/*", want: false},
		{name: "200 complete playlist", status: http.StatusOK, contentRange: "", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				if tc.contentRange != "" {
					w.Header().Set("Content-Range", tc.contentRange)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n")
			}))
			defer srv.Close()

			got := probeEntryPlaylistPrefix(context.Background(), StreamOptions{
				URL:     srv.URL + "/stream",
				Timeout: 2 * time.Second,
			})
			if got != tc.want {
				t.Fatalf("probeEntryPlaylistPrefix() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Codex Re-Review #7 Finding 3: a nominated Authorization header must also clear
// req.URL.User so net/http cannot regenerate Basic Authorization on a same-origin hop.
func TestAGYWave4LaneL6RedirectClearsURLUserWhenAuthorizationNominated(t *testing.T) {
	nominated := map[string]struct{}{"authorization": {}}
	wrapped := wrapRelayScopedClientNominated(&http.Client{}, nil, "http://user:pass@127.0.0.1:8080/start", true, nominated)

	firstReq, err := http.NewRequest(http.MethodGet, "http://user:pass@127.0.0.1:8080/start", nil)
	if err != nil {
		t.Fatalf("new first request: %v", err)
	}
	nextReq, err := http.NewRequest(http.MethodGet, "http://user:pass@127.0.0.1:8080/next", nil)
	if err != nil {
		t.Fatalf("new next request: %v", err)
	}
	nextReq.Header.Set("Authorization", "Basic dXNlcjpwYXNz")

	if err := wrapped.CheckRedirect(nextReq, []*http.Request{firstReq}); err != nil {
		t.Fatalf("CheckRedirect returned unexpected error: %v", err)
	}
	if nextReq.URL.User != nil {
		t.Fatalf("nominated Authorization left URL.User populated: %v", nextReq.URL.User)
	}
	if got := nextReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("nominated Authorization survived redirect: %q", got)
	}
}

// Codex Re-Review #8 Finding 1: Unicode IDNA dot separators (U+3002, U+FF0E, U+FF61)
// map to a DNS root trailing dot before dialing, so both origin helpers must treat
// them as DNS-rooted (distinct from undotted search-relative hostnames).
func TestAGYWave4LaneL6IDNATrailingDotDistinguishesOrigin(t *testing.T) {
	undotted := canonicalOrigin("http://cam.example/live.m3u8")
	undottedRedirect := canonicalRedirectOrigin("http://cam.example/live.m3u8")
	for _, host := range []string{"cam.example\u3002", "cam.example\uff0e", "cam.example\uff61"} {
		u := "http://" + host + "/live.m3u8"
		gotOrigin := canonicalOrigin(u)
		gotRedirect := canonicalRedirectOrigin(u)
		if gotOrigin == "" || gotOrigin == undotted {
			t.Fatalf("canonicalOrigin(%q) = %q, must differ from undotted %q", u, gotOrigin, undotted)
		}
		if gotRedirect == "" || gotRedirect == undottedRedirect {
			t.Fatalf("canonicalRedirectOrigin(%q) = %q, must differ from undotted %q", u, gotRedirect, undottedRedirect)
		}
		if gotOrigin != canonicalOrigin("http://cam.example./live.m3u8") {
			t.Fatalf("canonicalOrigin(%q) = %q, want dotted origin %q", u, gotOrigin, canonicalOrigin("http://cam.example./live.m3u8"))
		}
	}
}

// Codex Re-Review #8 Finding 2: probeEntryPlaylistPrefix must reject blank or
// purported-full Content-Range headers on 200 OK (including mismatched short bodies).
func TestAGYWave4LaneL6EntrySniffRejectsAnyContentRangeOn200(t *testing.T) {
	for _, tc := range []struct {
		name string
		val  string
	}{
		{name: "blank Content-Range", val: ""},
		{name: "purported full Content-Range with short body", val: "bytes 0-99/100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header()["Content-Range"] = []string{tc.val}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n")
			}))
			defer srv.Close()

			if got := probeEntryPlaylistPrefix(context.Background(), StreamOptions{
				URL:     srv.URL + "/stream",
				Timeout: 2 * time.Second,
			}); got {
				t.Fatalf("probeEntryPlaylistPrefix() = true for %s, want false", tc.name)
			}
		})
	}
}

// Codex Re-Review #8 Finding 3: initial playback fetch through the proxy must
// clear upReq.URL.User when Authorization is Connection-nominated so net/http
// does not synthesize Basic Authorization before CheckRedirect runs.
func TestAGYWave4LaneL6PlaybackFetchStripsURLUserWhenAuthorizationNominated(t *testing.T) {
	var authSeenMu sync.Mutex
	var authSeen []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authSeenMu.Lock()
		authSeen = append(authSeen, r.Header.Get("Authorization"))
		authSeenMu.Unlock()
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg.ts\n")
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = io.WriteString(w, "ts-payload")
	}))
	defer origin.Close()

	u, err := url.Parse(origin.URL + "/live.m3u8")
	if err != nil {
		t.Fatalf("parse origin: %v", err)
	}
	u.User = url.UserPassword("alice", "secret")

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL: u.String(),
		Headers: map[string]string{
			"Connection":    "Authorization",
			"Authorization": "Bearer explicit-token",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET local proxy: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)

	authSeenMu.Lock()
	got := append([]string(nil), authSeen...)
	authSeenMu.Unlock()
	if len(got) == 0 {
		t.Fatal("origin never received playback fetch")
	}
	for i, hdr := range got {
		if hdr != "" {
			t.Fatalf("request %d leaked Authorization %q despite Connection: Authorization", i, hdr)
		}
	}
}
