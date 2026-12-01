package player

import (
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
