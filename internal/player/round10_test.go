package player

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRound10HLSCredentialsDoNotCrossOrigins(t *testing.T) {
	var mu sync.Mutex
	var variantAuth, variantProxyAuth, variantCookie, variantUA string
	variantSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		variantAuth = r.Header.Get("Authorization")
		variantProxyAuth = r.Header.Get("Proxy-Authorization")
		variantCookie = r.Header.Get("Cookie")
		variantUA = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nseg0.ts\n")
	}))
	defer variantSrv.Close()

	masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "master_sid", Value: "secret-cookie"})
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1920x1080\n"+variantSrv.URL+"/high.m3u8\n")
	}))
	defer masterSrv.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL:          masterSrv.URL + "/master.m3u8",
		HLSPreselect: true,
		PreferredDPI: DPIHigh,
		UserAgent:    "TestAgent/1.0",
		Headers: map[string]string{
			"Authorization":       "Bearer top-secret",
			"Proxy-Authorization": "Basic cHJveHk6c2VjcmV0",
			"Cookie":              "cfg=1",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET LocalURL: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if variantAuth != "" {
		t.Fatalf("cross-origin preselected variant received Authorization=%q", variantAuth)
	}
	if variantProxyAuth != "" {
		t.Fatalf("cross-origin preselected variant received Proxy-Authorization=%q", variantProxyAuth)
	}
	if variantCookie != "" {
		t.Fatalf("cross-origin preselected variant received Cookie=%q", variantCookie)
	}
	if variantUA != "TestAgent/1.0" {
		t.Fatalf("non-credential User-Agent was not preserved: got %q", variantUA)
	}
}

func TestRound10RelayAndPreselectStripCredentialsAcrossPortOrSchemeRedirect(t *testing.T) {
	// Cross-port redirect on the exact same loopback host (127.0.0.1:portA -> 127.0.0.1:portB).
	var mu sync.Mutex
	var targetAuth, targetProxyAuth, targetCookie string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetAuth = r.Header.Get("Authorization")
		targetProxyAuth = r.Header.Get("Proxy-Authorization")
		targetCookie = r.Header.Get("Cookie")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nseg0.ts\n")
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/redirected.m3u8", http.StatusFound)
	}))
	defer originSrv.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	sess, err := relay.StartSession(context.Background(), StreamOptions{
		URL:          originSrv.URL + "/live.m3u8",
		HLSPreselect: false,
		Headers: map[string]string{
			"Authorization":       "Bearer secret-token",
			"Proxy-Authorization": "Basic YTpz",
			"Cookie":              "sid=xyz",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET LocalURL: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	mu.Lock()
	if targetAuth != "" || targetProxyAuth != "" || targetCookie != "" {
		t.Fatalf("cross-port redirect leaked credentials: auth=%q proxyAuth=%q cookie=%q", targetAuth, targetProxyAuth, targetCookie)
	}
	mu.Unlock()

	// Verify scheme downgrade (https -> http) and A -> B -> A bounce via CheckRedirect directly.
	wrapped := wrapSameOriginClient(&http.Client{})
	req1, _ := http.NewRequest(http.MethodGet, "https://example.test:8443/start", nil)
	req1.Header.Set("Authorization", "Bearer s")
	req1.Header.Set("Proxy-Authorization", "Basic p")
	req1.Header.Set("Cookie", "k=v")

	reqScheme, _ := http.NewRequest(http.MethodGet, "http://example.test:8443/downgrade", nil)
	reqScheme.Header = req1.Header.Clone()
	if err := wrapped.CheckRedirect(reqScheme, []*http.Request{req1}); err != nil {
		t.Fatalf("CheckRedirect scheme: %v", err)
	}
	if reqScheme.Header.Get("Authorization") != "" || reqScheme.Header.Get("Proxy-Authorization") != "" || reqScheme.Header.Get("Cookie") != "" {
		t.Fatalf("scheme downgrade retained credentials: %+v", reqScheme.Header)
	}

	// Bounce A -> B -> A must also strip credentials.
	reqHopB, _ := http.NewRequest(http.MethodGet, "https://other.test:8443/b", nil)
	reqBounceA, _ := http.NewRequest(http.MethodGet, "https://example.test:8443/back", nil)
	reqBounceA.Header = req1.Header.Clone()
	if err := wrapped.CheckRedirect(reqBounceA, []*http.Request{req1, reqHopB}); err != nil {
		t.Fatalf("CheckRedirect bounce: %v", err)
	}
	if reqBounceA.Header.Get("Authorization") != "" || reqBounceA.Header.Get("Cookie") != "" {
		t.Fatalf("cross-origin bounce retained credentials: %+v", reqBounceA.Header)
	}

	// Same-origin redirect keeps credentials.
	reqSame, _ := http.NewRequest(http.MethodGet, "https://example.test:8443/same", nil)
	reqSame.Header = req1.Header.Clone()
	if err := wrapped.CheckRedirect(reqSame, []*http.Request{req1}); err != nil {
		t.Fatalf("CheckRedirect same: %v", err)
	}
	if reqSame.Header.Get("Authorization") != "Bearer s" || reqSame.Header.Get("Cookie") != "k=v" {
		t.Fatalf("same-origin redirect stripped credentials: %+v", reqSame.Header)
	}
}

func TestRound10RelayCloseDuringPreselectDoesNotRegisterDeadSession(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nlow.m3u8\n")
	}))
	defer srv.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	type startRes struct {
		sess *Session
		err  error
	}
	resCh := make(chan startRes, 1)
	go func() {
		sess, err := relay.StartSession(context.Background(), StreamOptions{
			URL:          srv.URL + "/master.m3u8",
			HLSPreselect: true,
			PreferredDPI: DPILow,
			Timeout:      5 * time.Second,
		})
		resCh <- startRes{sess: sess, err: err}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HLS preselect request")
	}

	if err := relay.Close(); err != nil {
		t.Fatalf("relay.Close: %v", err)
	}
	close(release)

	select {
	case res := <-resCh:
		if res.err == nil {
			if res.sess != nil {
				res.sess.Stop()
			}
			t.Fatal("expected StartSession to fail after RelayServer.Close, but it succeeded")
		}
		if res.sess != nil {
			t.Fatalf("expected nil session on closed relay, got %+v", res.sess)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("StartSession hung after RelayServer.Close")
	}

	relay.mu.RLock()
	n := len(relay.sessions)
	relay.mu.RUnlock()
	if n != 0 {
		t.Fatalf("closed relay still has %d registered session(s); want 0", n)
	}
	if !strings.Contains(srv.URL, "http://") {
		t.Fatal("unexpected server URL")
	}
}
