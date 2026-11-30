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
)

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
			if err != nil {
				t.Fatal(err)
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
