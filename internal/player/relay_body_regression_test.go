package player

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/testmedia"
)

func TestRelayRangeFallbackOnlyRetriesOpenEndedZeroRange(t *testing.T) {
	for _, tc := range []struct {
		rangeHeader string
		wantStatus  int
		wantBody    string
	}{
		{"bytes=0-", http.StatusOK, "live transport stream"},
		{"bytes=0-15", http.StatusRequestedRangeNotSatisfiable, ""},
		{"bytes=0-15,32-47", http.StatusRequestedRangeNotSatisfiable, ""},
	} {
		t.Run(tc.rangeHeader, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", "bytes */0")
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = io.WriteString(w, "live transport stream")
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/media.ts"})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", tc.rangeHeader)
			client := &http.Client{Timeout: 3 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.wantStatus || string(body) != tc.wantBody {
				t.Fatalf("got HTTP %d body %q, error %v; want HTTP %d body %q", resp.StatusCode, body, err, tc.wantStatus, tc.wantBody)
			}
			if tc.wantStatus == http.StatusRequestedRangeNotSatisfiable && resp.Header.Get("Content-Range") != "bytes */0" {
				t.Fatalf("missing unsatisfiable Content-Range: %v", resp.Header)
			}
		})
	}
}

func TestRelayForwardsSniffedPrefixBeforeReusingBuffer(t *testing.T) {
	body := strings.Repeat("prefix", 128) + strings.Repeat("media", 20<<10)
	client := &http.Client{Transport: round28ProbeTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"video/mp2t"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	relay := NewRelayServer(false)
	defer relay.Close()
	session, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: "http://127.0.0.1/segment.ts", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	relay.handleProxy(w, httptest.NewRequest(http.MethodGet, session.LocalURL, nil))
	if w.Code != http.StatusOK || w.Body.String() != body {
		t.Fatalf("got HTTP %d with %d bytes, want HTTP 200 and all %d original bytes", w.Code, w.Body.Len(), len(body))
	}
}

func TestRelayRangedExtensionlessVariant(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant\n"
	const media = "#EXTM3U\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"part.mp4\",BYTERANGE=\"4@0\"\n#EXTINF:1,\n#EXT-X-BYTERANGE:4@4\npart.mp4\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = io.WriteString(w, master)
		case "/variant":
			http.ServeContent(w, r, "variant", time.Time{}, strings.NewReader(media))
		case "/part.mp4":
			http.ServeContent(w, r, "part.mp4", time.Time{}, strings.NewReader("initdata"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	for _, mode := range []string{"child", "preselected", "probed entry"} {
		t.Run(mode, func(t *testing.T) {
			relay := NewRelayServer(false)
			defer relay.Close()
			start := relay.StartHTTPProxySession
			opts := StreamOptions{URL: origin.URL + "/master.m3u8", HLSPreselect: mode == "preselected"}
			if mode == "probed entry" {
				start = relay.StartSession
				opts.URL = origin.URL + "/variant"
			}
			sess, err := start(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			variant := sess.LocalURL
			if mode == "child" {
				_, body := nativeProxyGet(t, origin.Client(), variant)
				variant = nativeProxyPlaylistURI(t, string(body), variant)
			}
			head, err := origin.Client().Head(variant)
			if err != nil {
				t.Fatal(err)
			}
			head.Body.Close()
			if head.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" || head.ContentLength != -1 || head.Header.Get("Accept-Ranges") != "" {
				t.Errorf("HEAD exposed the origin manifest's metadata: %v", head.Header)
			}
			getRange := func(target, byteRange string) (int, string) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Range", byteRange)
				resp, err := origin.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				return resp.StatusCode, string(data)
			}
			status, body := getRange(variant, "bytes=0-1")
			if status != http.StatusOK || !strings.Contains(body, "#EXT-X-DISCONTINUITY") || strings.Count(body, "/proxy/") != 2 {
				t.Fatalf("variant = HTTP %d %q", status, body)
			}
			part := nativeProxyPlaylistURI(t, body, variant)
			for _, tc := range []struct{ byteRange, want string }{{"bytes=0-3", "init"}, {"bytes=4-7", "data"}} {
				if status, got := getRange(part, tc.byteRange); status != http.StatusPartialContent || got != tc.want {
					t.Errorf("%s = HTTP %d %q, want 206 %q", tc.byteRange, status, got, tc.want)
				}
			}
		})
	}
}

func TestRelayConditionalMediaRange(t *testing.T) {
	const etag = `"version-2"`
	const body = "second version of segment"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "part.m4s", time.Time{}, strings.NewReader(body))
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	session, err := relay.StartNativeProxySession(t.Context(), StreamOptions{URL: origin.URL + "/part.m4s"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ifRange string
		status  int
		want    string
	}{
		{etag, http.StatusPartialContent, body[7:]},
		{`"version-1"`, http.StatusOK, body},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, session.LocalURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", "bytes=7-")
		req.Header.Set("If-Range", tc.ifRange)
		resp, err := origin.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || string(got) != tc.want || resp.Header.Get("ETag") != etag {
			t.Errorf("If-Range %s: HTTP %d, ETag %q, body %q, error %v", tc.ifRange, resp.StatusCode, resp.Header.Get("ETag"), got, err)
		}
	}
}

func TestRelayHEADMatchesDecodedGET(t *testing.T) {
	for _, tc := range []struct{ file, contentType, payload, encoding string }{
		{"live.m3u8", "application/vnd.apple.mpegurl", "#EXTM3U\n#EXTINF:1,\npart.ts\n", "GZip"},
		{"part.ts", "video/mp2t", "raw media payload", "GZip"},
		{"live.m3u8", "application/vnd.apple.mpegurl", "#EXTM3U\n#EXTINF:1,\npart.ts\n", "X-GZip"},
		{"part.ts", "video/mp2t", "raw media payload", "X-GZip"},
	} {
		t.Run(tc.encoding+"/"+tc.file, func(t *testing.T) {
			wire := testmedia.GzipPayload(t, []byte(tc.payload), 0, "")
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", tc.encoding)
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Content-Length", fmt.Sprint(len(wire)))
				if r.Method == http.MethodGet {
					_, _ = w.Write(wire)
				}
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			session, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/" + tc.file})
			if err != nil {
				t.Fatal(err)
			}
			get, body := nativeProxyGet(t, origin.Client(), session.LocalURL)
			if get.Uncompressed || get.Header.Get("Content-Encoding") != "" || len(body) == 0 {
				t.Fatalf("GET returned encoded media: headers %v, bytes %d", get.Header, len(body))
			}
			if tc.file == "part.ts" && string(body) != tc.payload {
				t.Fatalf("decoded GET = %q, want %q", body, tc.payload)
			}
			head, err := origin.Client().Head(session.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			head.Body.Close()
			if head.StatusCode != get.StatusCode || head.Header.Get("Content-Encoding") != "" || head.ContentLength != -1 || head.Header.Get("Content-Type") != get.Header.Get("Content-Type") {
				t.Fatalf("HEAD describes the compressed upstream: %v", head.Header)
			}
		})
	}
}

func TestRelayUpstreamBodyIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, path, contentType, encoding, prefix string
		wantStatus                                int
	}{
		{"gzip header", "/live.m3u8", "application/vnd.apple.mpegurl", "gzip", "", http.StatusBadGateway},
		{"playlist", "/live.m3u8", "application/vnd.apple.mpegurl", "", "#EXTM3U\n", http.StatusBadGateway},
		{"live media", "/live.ts", "video/mp2t", "", strings.Repeat("x", 256), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canceled := make(chan struct{})
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				_, _ = io.WriteString(w, tc.prefix)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(canceled)
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + tc.path, Timeout: 150 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: 2 * time.Second}
			resp, err := client.Get(sess.LocalURL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if tc.wantStatus == http.StatusOK {
				if err != io.ErrUnexpectedEOF {
					t.Fatalf("live body read error = %v, want unexpected EOF", err)
				}
			} else if err != nil {
				t.Fatalf("error reading the gateway error: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, tc.wantStatus, got)
			}
			if tc.wantStatus == http.StatusOK && string(got) != tc.prefix {
				t.Fatalf("relayed prefix = %q, want %q", got, tc.prefix)
			}
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("upstream request remained open after the idle timeout")
			}
		})
	}
}

func TestRelayBlockingReloadHasIndependentHeaderAndBodyBudgets(t *testing.T) {
	const timeout = 200 * time.Millisecond
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("_HLS_msn") != "4" {
			http.Error(w, "missing delivery directive", http.StatusBadRequest)
			return
		}
		time.Sleep(timeout + 50*time.Millisecond)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		for _, line := range []string{"#EXTM3U\n", "#EXT-X-VERSION:3\n", "#EXTINF:1.0,\n", "segment.ts\n"} {
			_, _ = io.WriteString(w, line)
			w.(http.Flusher).Flush()
			time.Sleep(timeout / 3)
		}
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/live.m3u8", Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(sess.LocalURL + "&_HLS_msn=4")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "/proxy/") {
		t.Fatalf("blocking reload = HTTP %d, %q, %v", resp.StatusCode, body, err)
	}
}

func TestRelayReloadsOriginalEntryWhenPreselectionSkips(t *testing.T) {
	for _, tc := range []struct {
		name         string
		playlist     string
		skipByCookie bool
	}{
		{"media playlist", "#EXTM3U\n#EXTINF:2,\nnext.ts\n", false},
		{"master with renditions and cookie", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"sound\",NAME=\"Main\",URI=\"audio.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=640x360,AUDIO=\"sound\"\nnext.ts\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var token atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/entry.m3u8":
					http.Redirect(w, r, fmt.Sprintf("/signed/%d/index.m3u8", token.Add(1)), http.StatusFound)
				case fmt.Sprintf("/signed/%d/index.m3u8", token.Load()):
					if tc.skipByCookie {
						http.SetCookie(w, &http.Cookie{Name: "session", Value: "test", Path: "/"})
					}
					w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
					_, _ = io.WriteString(w, tc.playlist)
				case fmt.Sprintf("/signed/%d/next.ts", token.Load()):
					_, _ = fmt.Fprintf(w, "segment %d", token.Load())
				default:
					http.NotFound(w, r)
				}
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			entry := origin.URL + "/entry.m3u8"
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: entry, HLSPreselect: true})
			if err != nil {
				t.Fatal(err)
			}
			if sess.OriginalURL != entry || (sess.SkippedReason != "") != tc.skipByCookie {
				t.Fatalf("session URL = %q, skip = %q", sess.OriginalURL, sess.SkippedReason)
			}
			client := &http.Client{Timeout: 2 * time.Second}
			get := func(url string) string {
				t.Helper()
				resp, err := client.Get(url)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("GET %s = HTTP %d, %q, %v", url, resp.StatusCode, body, err)
				}
				return string(body)
			}
			base, _, _ := strings.Cut(sess.LocalURL, "/proxy/")
			for want := 2; want <= 3; want++ {
				manifest := strings.TrimSpace(get(sess.LocalURL))
				lines := strings.Split(manifest, "\n")
				if got := get(base + lines[len(lines)-1]); got != fmt.Sprintf("segment %d", want) {
					t.Fatalf("segment from reload %d = %q", want, got)
				}
			}
		})
	}
}

func TestRelayRedirectUsesDestinationCookiesAndProtectsStartingOrigin(t *testing.T) {
	var aURL atomic.Value
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || strings.Contains(r.Header.Get("Cookie"), "a-secret") {
			t.Errorf("starting credentials reached destination %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/auth":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "b-session", Path: "/"})
			http.Redirect(w, r, "/playlist", http.StatusFound)
		case "/playlist":
			if got := r.Header.Get("Cookie"); got != "sid=b-session" {
				t.Errorf("destination cookie = %q, want sid=b-session", got)
			}
			http.Redirect(w, r, aURL.Load().(string)+"/return", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dest.Close()
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			if r.Header.Get("Authorization") != "Bearer a-secret" || r.Header.Get("Cookie") != "manual=a-secret" {
				t.Error("starting request did not send its configured credentials")
			}
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "a-secret", Path: "/"})
			http.Redirect(w, r, dest.URL+"/auth", http.StatusFound)
		case "/return":
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Error("starting credentials were replayed after a cross-origin bounce")
			}
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "poison", Path: "/"})
			_, _ = io.WriteString(w, "return response")
		default:
			http.NotFound(w, r)
		}
	}))
	defer start.Close()
	aURL.Store(start.URL)

	relay := NewRelayServer(false)
	defer relay.Close()
	startURL := start.URL + "/start"
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL: startURL, Headers: map[string]string{"Authorization": "Bearer a-secret", "Cookie": "manual=a-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(sess.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "return response" {
		t.Fatalf("redirect chain = HTTP %d, %q, %v", resp.StatusCode, body, err)
	}
	if got := r56CookieNames(sess.jar.Cookies(r56URL(t, startURL))); got != "sid=a-secret" {
		t.Fatalf("starting jar after bounce = %q", got)
	}
}

func TestRelayDoesNotHangDrainingRedirectBody(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/entry.m3u8" {
			w.Header().Set("Location", "/live.m3u8")
			w.Header().Set("Content-Length", "8")
			w.WriteHeader(http.StatusFound)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:1,\nsegment.ts\n")
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{URL: origin.URL + "/entry.m3u8", Timeout: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(sess.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "/proxy/") {
		t.Fatalf("playlist after stalled redirect = HTTP %d, %q, %v", resp.StatusCode, body, err)
	}
}

// TestRelayManifestContentEncodingHardening pins Wave-7 R2-C1: identity is not
// a coding, so an identity-labelled manifest must still be sniffed and
// rewritten, while a coding this relay cannot decode must fail closed instead
// of streaming unrewritten manifest bytes to the player.
func TestRelayManifestContentEncodingHardening(t *testing.T) {
	const manifest = "#EXTM3U\n#EXTINF:4,\nsegment-1.ts\n"
	for _, tc := range []struct {
		name         string
		path         string
		contentType  string
		encodings    []string
		wantStatus   int
		wantRewrites bool
	}{
		{"identity extensionless manifest", "/live", "application/octet-stream", []string{"identity"}, http.StatusOK, true},
		{"identity m3u8 manifest", "/live.m3u8", "application/vnd.apple.mpegurl", []string{"identity"}, http.StatusOK, true},
		{"deflate manifest", "/live.m3u8", "application/vnd.apple.mpegurl", []string{"deflate"}, http.StatusBadGateway, false},
		{"br manifest", "/live.m3u8", "application/vnd.apple.mpegurl", []string{"br"}, http.StatusBadGateway, false},
		// Header.Get only sees the first line; the empty one must not hide gzip.
		{"multi-header coding", "/live.m3u8", "application/vnd.apple.mpegurl", []string{"", "gzip"}, http.StatusBadGateway, false},
		// An extensionless URL with a generic label is still a manifest
		// candidate: an undecodable coding must not stream it unrewritten.
		{"deflate extensionless octet-stream", "/live", "application/octet-stream", []string{"deflate"}, http.StatusBadGateway, false},
		{"br extensionless empty type", "/live", "", []string{"br"}, http.StatusBadGateway, false},
		{"multi-header extensionless xml", "/live", "application/xml", []string{"", "gzip"}, http.StatusBadGateway, false},
		{"duplicate gzip extensionless text", "/live", "text/plain", []string{"gzip", "gzip"}, http.StatusBadGateway, false},
		// A .mpd URL mislabeled as media must be identified by its DASH hint,
		// not by the origin's Content-Type.
		{"deflate mpd mislabeled video", "/manifest.mpd", "video/mp4", []string{"deflate"}, http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				for _, encoding := range tc.encodings {
					w.Header().Add("Content-Encoding", encoding)
				}
				_, _ = io.WriteString(w, manifest)
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
				URL: origin.URL + tc.path, DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			resp, body := nativeProxyGet(t, origin.Client(), sess.LocalURL)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("HTTP %d, want %d: %q", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantRewrites {
				if !strings.Contains(string(body), "/proxy/") || strings.Contains(string(body), "segment-1.ts") {
					t.Fatalf("identity manifest was not rewritten: %q", body)
				}
				if got := resp.Header.Get("Content-Type"); got != "application/vnd.apple.mpegurl" {
					t.Fatalf("rewritten Content-Type = %q", got)
				}
			}
		})
	}
}

// TestRelayForwardsOrdinaryMediaAndRanges pins the other half of R2-C1: plain
// media, including a binary 206 slice, still streams through untouched.
func TestRelayForwardsOrdinaryMediaAndRanges(t *testing.T) {
	payload := make([]byte, 64<<10)
	for i := range payload {
		payload[i] = byte(i)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "movie.mp4", time.Time{}, bytes.NewReader(payload))
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/movie.mp4", DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, body := nativeProxyGet(t, origin.Client(), sess.LocalURL)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("full media = HTTP %d, %d bytes", resp.StatusCode, len(body))
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=10-19")
	rangeResp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rangeResp.Body.Close()
	rangeBody, err := io.ReadAll(rangeResp.Body)
	if err != nil || rangeResp.StatusCode != http.StatusPartialContent ||
		!bytes.Equal(rangeBody, payload[10:20]) || rangeResp.Header.Get("Content-Range") == "" {
		t.Fatalf("range media = HTTP %d, %q, %v", rangeResp.StatusCode, rangeBody, err)
	}
}

// TestRelayRejectsEncodedManifestOnGenericURLs checks that the relay rejects
// opaque bodies regardless of the URL suffix or claimed media type.
func TestRelayRejectsEncodedManifestOnGenericURLs(t *testing.T) {
	const manifest = "#EXTM3U\n#EXTINF:4,\nsegment-1.ts\n"
	for _, tc := range []struct {
		name        string
		path        string
		contentType string
		status      int
		encodings   []string
		rangeHeader string
	}{
		{"extensionless deflate 200", "/live", "application/octet-stream", http.StatusOK, []string{"deflate"}, ""},
		{"extensionless br 206", "/live", "application/octet-stream", http.StatusPartialContent, []string{"br"}, "bytes=0-15"},
		{"empty content type multi-header 200", "/live", "", http.StatusOK, []string{"", "gzip"}, ""},
		{"xml text duplicate gzip 200", "/live", "application/xml", http.StatusOK, []string{"gzip", "gzip"}, ""},
		{"plain text deflate 206", "/live", "text/plain", http.StatusPartialContent, []string{"deflate"}, "bytes=0-15"},
		{"mpd mislabeled video deflate", "/manifest.mpd", "video/mp4", http.StatusOK, []string{"deflate"}, ""},
		{"php deflate 200", "/live.php", "application/octet-stream", http.StatusOK, []string{"deflate"}, ""},
		{"xml br 206", "/manifest.xml", "application/xml", http.StatusPartialContent, []string{"br"}, "bytes=0-15"},
		{"numeric suffix duplicate gzip 200", "/stream.1", "application/octet-stream", http.StatusOK, []string{"gzip, gzip"}, ""},
		{"extensionless binary octet-stream 200", "/live", "binary/octet-stream", http.StatusOK, []string{"br"}, ""},
		{"extensionless binary octet-stream 206", "/live", "binary/octet-stream", http.StatusPartialContent, []string{"deflate"}, "bytes=0-15"},
		{"extensionless video 200", "/live", "video/mp4", http.StatusOK, []string{"deflate"}, ""},
		{"extensionless video 206", "/live", "video/mp4", http.StatusPartialContent, []string{"gzip, gzip"}, "bytes=0-15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				for _, encoding := range tc.encodings {
					w.Header().Add("Content-Encoding", encoding)
				}
				if tc.status == http.StatusPartialContent {
					w.Header().Set("Content-Range", "bytes 0-15/16")
					w.WriteHeader(http.StatusPartialContent)
				}
				_, _ = io.WriteString(w, manifest)
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
				URL: origin.URL + tc.path, DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("%s = HTTP %d %q; want 502", tc.name, resp.StatusCode, body)
			}
		})
	}
}

func TestRelayRetriesGzipPartialWithOversizedManifestPrelude(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest string
	}{
		{"DASH comment", "<!--" + strings.Repeat("x", maxPartialGzipDASHPrefix) + "--><MPD><Period/></MPD>"},
		{"HLS whitespace", strings.Repeat("\u00a0", maxPartialGzipHLSPlaintext/2) + "#EXTM3U\n#EXTINF:4,\nsegment.ts\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := testmedia.GzipPayload(t, []byte(tc.manifest), 0, "")
			contentRange := fmt.Sprintf("bytes 0-%d/%d", len(wire)-1, len(wire))
			var fullHits atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Encoding", "gzip")
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Range", contentRange)
					w.WriteHeader(http.StatusPartialContent)
				} else {
					fullHits.Add(1)
				}
				_, _ = w.Write(wire)
			}))
			defer origin.Close()
			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
				URL: origin.URL + "/live", DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", len(wire)-1))
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway || fullHits.Load() != 1 {
				t.Fatalf("oversized prelude = HTTP %d, %d full requests; want 502 after one unranged retry", resp.StatusCode, fullHits.Load())
			}
		})
	}
}

// TestRelayInspectsCompressedPartialDASHManifest pins the DASH half of
// Wave-7 R2-C1: an extensionless 206 whose gzip member decompresses to an MPD
// is recognized, retried without a Range, decoded, and rewritten instead of
// streaming raw manifest XML to the player.
func TestRelayInspectsCompressedPartialDASHManifest(t *testing.T) {
	var origin *httptest.Server
	var compressed bytes.Buffer
	var rangeHits, fullHits atomic.Int32
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			rangeHits.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", compressed.Len()-1, compressed.Len()))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(compressed.Bytes())
			return
		}
		fullHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer origin.Close()
	manifest := fmt.Sprintf(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"><Period><AdaptationSet><Representation><SegmentTemplate media="%s/media/seg$Number$.m4s" initialization="%s/media/init.mp4"/></Representation></AdaptationSet></Period></MPD>`, origin.URL, origin.URL)
	writer := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(writer, manifest); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/dash-entry", DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", compressed.Len()-1))
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != dashMediaType {
		t.Fatalf("compressed partial DASH = HTTP %d %q, type %q", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "/proxy/") || !strings.Contains(string(body), "seg$Number$.m4s") {
		t.Fatalf("DASH manifest was not rewritten: %q", body)
	}
	if rangeHits.Load() != 1 || fullHits.Load() < 1 {
		t.Fatalf("origin hits = range %d full %d; want one ranged probe and a full refetch", rangeHits.Load(), fullHits.Load())
	}
}

// TestRelayForwardsExtensionlessBinaryPartial pins the passthrough half of
// R2-C1: an identity-coded extensionless 206 slice of binary media carries no
// coding for the relay to decode, so it streams through untouched.
func TestRelayForwardsExtensionlessBinaryPartial(t *testing.T) {
	payload := make([]byte, 64<<10)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "stream", time.Time{}, bytes.NewReader(payload))
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/stream", DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=100-199")
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, payload[100:200]) {
		t.Fatalf("binary 206 = HTTP %d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestRelayForwardsDecisiveGzipBinaryPartial(t *testing.T) {
	wire := testmedia.GzipPayload(t, []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), 0, "")
	contentRange := fmt.Sprintf("bytes 0-%d/%d", len(wire)-1, len(wire))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			t.Error("binary gzip response triggered an unranged retry")
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Range", contentRange)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(wire)
	}))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL: origin.URL + "/live", DisableSystemProxy: true, HTTPClient: origin.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", len(wire)-1))
	resp, err := origin.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Encoding") != "gzip" ||
		resp.Header.Get("Content-Range") != contentRange || !bytes.Equal(body, wire) {
		t.Fatalf("gzip binary response = HTTP %d, headers %v, body %x", resp.StatusCode, resp.Header, body)
	}
}

func TestRelayGzipRetryKeepsProbeBufferUntilClassifiedAndCopied(t *testing.T) {
	for _, tc := range []struct {
		name            string
		manifest        string
		wantContentType string
		wantContains    []string
	}{
		{
			name:            "hls",
			manifest:        "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n",
			wantContentType: "application/vnd.apple.mpegurl",
			wantContains:    []string{"#EXTM3U", "/proxy/", "#EXT-X-ENDLIST"},
		},
		{
			name:            "dash",
			manifest:        `<MPD type="static"><BaseURL>media/</BaseURL><Period><AdaptationSet><Representation id="1"><SegmentTemplate media="seg-$Number$.m4s"/></Representation></AdaptationSet></Period></MPD>`,
			wantContentType: dashMediaType,
			wantContains:    []string{"<MPD", "/proxy/", "/dash/", "seg-$Number$.m4s"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := testmedia.GzipPayload(t, []byte(tc.manifest), 0, "")
			truncated := wire[:4]
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(truncated)-1, len(wire)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(truncated)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(wire)
			}))
			defer origin.Close()

			var hookCalls atomic.Int32
			prevHook := testBeforeGzipRetryClassify
			testBeforeGzipRetryClassify = func() {
				hookCalls.Add(1)
				// Deterministically pop from the pool and clobber its bytes.
				// If handleProxy returned probeBufp before classifying/copying,
				// this pops and overwrites that exact buffer on the same P.
				reused := relayCopyBufPool.Get().(*[32 << 10]byte)
				for i := range 512 {
					reused[i] = 'X'
				}
				relayCopyBufPool.Put(reused)
			}
			t.Cleanup(func() { testBeforeGzipRetryClassify = prevHook })

			relay := NewRelayServer(false)
			defer relay.Close()
			sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
				URL: origin.URL + "/stream", DisableSystemProxy: true, HTTPClient: origin.Client(),
			})
			if err != nil {
				t.Fatal(err)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", "bytes=0-3")
			resp, err := origin.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if hookCalls.Load() != 1 {
				t.Fatalf("gzip retry probe hook calls = %d, want 1", hookCalls.Load())
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("got HTTP %d body %q, want HTTP 200", resp.StatusCode, string(body))
			}
			if gotCT := resp.Header.Get("Content-Type"); gotCT != tc.wantContentType {
				t.Fatalf("Content-Type = %q, want %q", gotCT, tc.wantContentType)
			}
			text := string(body)
			if strings.Contains(text, "XXXXXXXX") {
				t.Fatalf("rewritten manifest was corrupted by pooled buffer reuse: %q", text)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(text, want) {
					t.Fatalf("rewritten manifest missing %q: %q", want, text)
				}
			}
		})
	}
}
