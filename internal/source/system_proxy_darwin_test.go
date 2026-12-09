//go:build darwin && !ios && (amd64 || arm64)

package source

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

func TestDarwinCFNetworkPACFullURLResolution(t *testing.T) {
	const pacScript = `
function FindProxyForURL(url, host) {
	// Empty path vs "/" distinction:
	if (url === "http://pac.example.test" || url === "https://pac.example.test:8443") {
		return "PROXY 127.0.0.1:8899";
	}
	// Escaped path preservation (%2F vs /):
	if (url.indexOf("/escaped/a%2Fb/stream.m3u8") !== -1) {
		return "PROXY 127.0.0.1:8877";
	}
	// Query-specific bypass:
	if (url.indexOf("bypass=1") !== -1 || url.indexOf("direct=1") !== -1) {
		return "DIRECT";
	}
	// ForceQuery ("?") rule:
	if (url === "http://pac.example.test/?") {
		return "SOCKS5 127.0.0.1:1080";
	}
	// Path-specific bypass:
	if (url.indexOf("/direct/ch1") !== -1 || url.indexOf("/direct/live.m3u8") !== -1) {
		return "DIRECT";
	}
	// Path-specific SOCKS route:
	if (url.indexOf("/socks/ch2") !== -1) {
		return "SOCKS 127.0.0.1:1080";
	}
	// Default root / other paths use HTTP proxy:
	return "PROXY 127.0.0.1:8888";
}
`

	cases := []struct {
		name      string
		targetURL string
		wantProxy string // "" means DIRECT (nil)
	}{
		{
			name:      "root slash uses default proxy",
			targetURL: "http://pac.example.test/",
			wantProxy: "http://127.0.0.1:8888",
		},
		{
			name:      "empty path preserved verbatim without coercion to slash",
			targetURL: "http://pac.example.test",
			wantProxy: "http://127.0.0.1:8899",
		},
		{
			name:      "https with port and empty path preserved verbatim",
			targetURL: "https://user:secret@PAC.EXAMPLE.TEST:8443#frag",
			wantProxy: "http://127.0.0.1:8899",
		},
		{
			name:      "path-specific DIRECT rule",
			targetURL: "http://pac.example.test/direct/ch1#section",
			wantProxy: "",
		},
		{
			name:      "non-bypassed path on same host uses proxy",
			targetURL: "http://pac.example.test/proxied/ch1",
			wantProxy: "http://127.0.0.1:8888",
		},
		{
			name:      "query-specific DIRECT rule on root path",
			targetURL: "http://pac.example.test/?bypass=1",
			wantProxy: "",
		},
		{
			name:      "query-specific DIRECT rule on empty path",
			targetURL: "http://user:pw@pac.example.test?bypass=1#ignored",
			wantProxy: "",
		},
		{
			name:      "non-matching query on same path uses proxy",
			targetURL: "http://pac.example.test/?bypass=0",
			wantProxy: "http://127.0.0.1:8888",
		},
		{
			name:      "escaped path %2F preserved verbatim",
			targetURL: "http://pac.example.test/escaped/a%2Fb/stream.m3u8",
			wantProxy: "http://127.0.0.1:8877",
		},
		{
			name:      "ForceQuery trailing question mark preserved",
			targetURL: "http://pac.example.test/?",
			wantProxy: "socks5://127.0.0.1:1080",
		},
		{
			name:      "SOCKS path rule maps to socks5",
			targetURL: "http://pac.example.test/socks/ch2",
			wantProxy: "socks5://127.0.0.1:1080",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := darwinEvalPACScript(pacScript, tc.targetURL)
			if err != nil {
				t.Fatalf("darwinEvalPACScript(%q) error: %v", tc.targetURL, err)
			}
			if gotStr := fmtURL(got); gotStr != tc.wantProxy {
				t.Fatalf("darwinEvalPACScript(%q) = %q, want %q", tc.targetURL, gotStr, tc.wantProxy)
			}
		})
	}
}

func TestDarwinCFNetworkPACURLAndConcurrentRaceSafety(t *testing.T) {
	const pacBody = `
function FindProxyForURL(url, host) {
	if (url.indexOf("/direct/") !== -1 || url.indexOf("?bypass=1") !== -1) {
		return "DIRECT";
	}
	return "PROXY 127.0.0.1:8888";
}
`
	pacSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		_, _ = io.WriteString(w, pacBody)
	}))
	defer pacSrv.Close()

	pacFileURL := pacSrv.URL + "/proxy.pac"
	gotDirect, err := darwinEvalPACURL(pacFileURL, "https://stream.example.test/direct/ch1.m3u8")
	if err != nil || gotDirect != nil {
		t.Fatalf("darwinEvalPACURL(/direct/ch1.m3u8) = (%v, %v), want (nil, nil)", gotDirect, err)
	}
	gotQueryDirect, err := darwinEvalPACURL(pacFileURL, "https://stream.example.test/live/ch1.m3u8?bypass=1")
	if err != nil || gotQueryDirect != nil {
		t.Fatalf("darwinEvalPACURL(?bypass=1) = (%v, %v), want (nil, nil)", gotQueryDirect, err)
	}
	gotProxied, err := darwinEvalPACURL(pacFileURL, "https://stream.example.test/live/ch1.m3u8")
	if err != nil || fmtURL(gotProxied) != "http://127.0.0.1:8888" {
		t.Fatalf("darwinEvalPACURL(/live/ch1.m3u8) = (%v, %v), want http://127.0.0.1:8888", gotProxied, err)
	}

	// Concurrent CFRunLoop PAC evaluation across goroutines under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			target := fmt.Sprintf("https://concurrent.example.test/live/%d.m3u8", id)
			want := "http://127.0.0.1:8888"
			if id%2 == 0 {
				target = fmt.Sprintf("https://concurrent.example.test/direct/%d.m3u8?bypass=1", id)
				want = ""
			}
			got, evalErr := darwinEvalPACScript(pacBody, target)
			if evalErr != nil {
				errs <- evalErr
				return
			}
			if fmtURL(got) != want {
				errs <- fmt.Errorf("goroutine %d: target %q -> %q, want %q", id, target, fmtURL(got), want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestDarwinSanitizeTargetURLAndBoundedTTLCache(t *testing.T) {
	uCredFrag, err := url.Parse("HTTPS://alice:s3cr3t@Example.COM:8443/live/a%2Fb.m3u8?token=xyz&p=1#frag")
	if err != nil {
		t.Fatal(err)
	}
	gotSanitized, ok := sanitizeDarwinProxyTargetURL(uCredFrag)
	const wantSanitized = "https://example.com:8443/live/a%2Fb.m3u8?token=xyz&p=1"
	if !ok || gotSanitized != wantSanitized {
		t.Fatalf("sanitizeDarwinProxyTargetURL = (%q, %v), want (%q, true)", gotSanitized, ok, wantSanitized)
	}

	uEmptyPath, _ := url.Parse("http://user:pass@Example.COM#top")
	gotEmpty, okEmpty := sanitizeDarwinProxyTargetURL(uEmptyPath)
	if !okEmpty || gotEmpty != "http://example.com" {
		t.Fatalf("empty path sanitized = (%q, %v), want (\"http://example.com\", true)", gotEmpty, okEmpty)
	}

	uSlashPath, _ := url.Parse("http://Example.COM/#top")
	gotSlash, okSlash := sanitizeDarwinProxyTargetURL(uSlashPath)
	if !okSlash || gotSlash != "http://example.com/" {
		t.Fatalf("slash path sanitized = (%q, %v), want (\"http://example.com/\", true)", gotSlash, okSlash)
	}

	// Verify bounded TTL cache keys by full canonical URL (distinguishing "" vs "/", path, and query),
	// honors TTL expiration, clones returned *url.URL values, and stays bounded at maxItems.
	nowTime := time.Unix(1_700_000_000, 0)
	var calls atomic.Int64
	c := newDarwinProxyCache(10*time.Second, 256, func() time.Time { return nowTime }, func(target string) *url.URL {
		calls.Add(1)
		switch target {
		case "http://example.com":
			return &url.URL{Scheme: "http", Host: "127.0.0.1:8801"}
		case "http://example.com/":
			return &url.URL{Scheme: "http", Host: "127.0.0.1:8802"}
		case "http://example.com/direct":
			return nil
		case "http://example.com/?bypass=1":
			return nil
		default:
			return &url.URL{Scheme: "http", Host: "127.0.0.1:8888"}
		}
	})

	if p := c.lookup("http://example.com"); fmtURL(p) != "http://127.0.0.1:8801" {
		t.Fatalf("empty-path lookup = %q, want http://127.0.0.1:8801", fmtURL(p))
	}
	if p := c.lookup("http://example.com/"); fmtURL(p) != "http://127.0.0.1:8802" {
		t.Fatalf("slash-path lookup = %q, want http://127.0.0.1:8802", fmtURL(p))
	}
	if p := c.lookup("http://example.com/direct"); p != nil {
		t.Fatalf("/direct lookup = %v, want nil", p)
	}
	if p := c.lookup("http://example.com/?bypass=1"); p != nil {
		t.Fatalf("/?bypass=1 lookup = %v, want nil", p)
	}
	if calls.Load() != 4 {
		t.Fatalf("resolver calls = %d, want 4 distinct full-URL lookups", calls.Load())
	}

	// Mutating returned *url.URL must not corrupt cached entry, and repeat lookups hit cache.
	mutated := c.lookup("http://example.com/")
	mutated.Host = "corrupted:9999"
	if again := c.lookup("http://example.com/"); fmtURL(again) != "http://127.0.0.1:8802" || calls.Load() != 4 {
		t.Fatalf("cached lookup after caller mutation = %q (calls=%d), want http://127.0.0.1:8802 (calls=4)", fmtURL(again), calls.Load())
	}

	// Advance past 10s TTL -> re-resolves.
	nowTime = nowTime.Add(11 * time.Second)
	_ = c.lookup("http://example.com/")
	if calls.Load() != 5 {
		t.Fatalf("resolver calls after TTL expiry = %d, want 5", calls.Load())
	}

	// Fill > 256 distinct URLs and ensure map size never exceeds 256.
	for i := range 320 {
		_ = c.lookup(fmt.Sprintf("https://example.com/ch/%d.m3u8?seq=%d", i, i))
		c.mu.Lock()
		n := len(c.entries)
		c.mu.Unlock()
		if n > 256 {
			t.Fatalf("cache entries = %d, exceeded max bound 256", n)
		}
	}
}

func TestDarwinPACURLNativeFallbackPreservesPathAndQuery(t *testing.T) {
	const pacScript = `
function FindProxyForURL(url, host) {
	if (url === "https://stream.example.test/path?q=1") {
		return "PROXY 127.0.0.1:9021";
	}
	return "PROXY 127.0.0.1:9022";
}
`
	var goForbiddenHits, cfServedHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.UserAgent()
		if strings.Contains(ua, "Go-http-client") || !strings.Contains(ua, "CFNetwork") {
			goForbiddenHits.Add(1)
			http.Error(w, "forbidden to Go-http-client", http.StatusForbidden)
			return
		}
		cfServedHits.Add(1)
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		_, _ = io.WriteString(w, pacScript)
	}))
	defer srv.Close()

	const targetURL = "https://stream.example.test/path?q=1"

	// 1. Test darwinEvalPACURL when Go's HTTP fetch gets 403 and CFNetwork serves PAC.
	got, err := darwinEvalPACURL(srv.URL+"/corp-1.pac", targetURL)
	if err != nil {
		t.Fatalf("darwinEvalPACURL error: %v", err)
	}
	if gotStr := fmtURL(got); gotStr != "http://127.0.0.1:9021" {
		t.Fatalf("darwinEvalPACURL(%q) = %q, want http://127.0.0.1:9021 (full path+query preserved)", targetURL, gotStr)
	}
	if goForbiddenHits.Load() < 1 || cfServedHits.Load() < 1 {
		t.Fatalf("expected Go 403 hit and CFNetwork 200 hit, got go403=%d cf200=%d",
			goForbiddenHits.Load(), cfServedHits.Load())
	}

	// 2. Test a.proxies(list, ...) kCFProxyTypeAutoConfigurationURL path directly with an uncached PAC URL.
	a := darwinCF()
	if a == nil {
		t.Fatal("darwinCF unavailable")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(a.poolPush)
	defer purego.SyscallN(a.poolPop, pool)

	targetRef := a.createCFURL(targetURL)
	if targetRef == 0 {
		t.Fatal("createCFURL(targetURL) returned 0")
	}
	defer a.release(targetRef)

	pacRef := a.createCFURL(srv.URL + "/corp-2.pac")
	if pacRef == 0 {
		t.Fatal("createCFURL(pacURL) returned 0")
	}
	defer a.release(pacRef)

	dict := objc.ID(objc.GetClass("NSMutableDictionary")).Send(objc.RegisterName("dictionary"))
	selSetObj := objc.RegisterName("setObject:forKey:")
	dict.Send(selSetObj, objc.ID(a.typePACURL), objc.ID(a.keyType))
	dict.Send(selSetObj, objc.ID(pacRef), objc.ID(a.keyPACURL))
	arr := objc.ID(objc.GetClass("NSArray")).Send(objc.RegisterName("arrayWithObject:"), dict)

	deadline := time.Now().Add(effectiveDarwinPACTimeout())
	gotFromList := firstSupportedDarwinProxy(a.proxies(uintptr(arr), targetRef, targetURL, deadline))
	if gotStr := fmtURL(gotFromList); gotStr != "http://127.0.0.1:9021" {
		t.Fatalf("a.proxies(typePACURL) = %q, want http://127.0.0.1:9021", gotStr)
	}
}

func TestDarwinPACURLOversized403ErrorBodyStillFallsBackToNSURLSession(t *testing.T) {
	const pacScript = `
function FindProxyForURL(url, host) {
	if (url === "https://stream.example.test/path?q=1") {
		return "PROXY 127.0.0.1:9021";
	}
	return "PROXY 127.0.0.1:9022";
}
`
	oversizedForbiddenBody := strings.Repeat("E", darwinPACMaxBytes+1)
	var goForbiddenHits, cfServedHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.UserAgent()
		if strings.Contains(ua, "Go-http-client") || !strings.Contains(ua, "CFNetwork") {
			goForbiddenHits.Add(1)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, oversizedForbiddenBody)
			return
		}
		cfServedHits.Add(1)
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		_, _ = io.WriteString(w, pacScript)
	}))
	defer srv.Close()

	const targetURL = "https://stream.example.test/path?q=1"

	// 1. darwinEvalPACURL must still fall back to NSURLSession after a 403 with a >1 MiB error body.
	got, err := darwinEvalPACURL(srv.URL+"/corp-oversized-403-1.pac", targetURL)
	if err != nil {
		t.Fatalf("darwinEvalPACURL error: %v", err)
	}
	if gotStr := fmtURL(got); gotStr != "http://127.0.0.1:9021" {
		t.Fatalf("darwinEvalPACURL(%q) = %q, want http://127.0.0.1:9021 (full path+query preserved)", targetURL, gotStr)
	}
	if goForbiddenHits.Load() != 1 || cfServedHits.Load() != 1 {
		t.Fatalf("after darwinEvalPACURL expected go403=1 cf200=1, got go403=%d cf200=%d",
			goForbiddenHits.Load(), cfServedHits.Load())
	}

	// 2. System proxy list path (a.proxies with kCFProxyTypeAutoConfigurationURL) must also select 127.0.0.1:9021.
	a := darwinCF()
	if a == nil {
		t.Fatal("darwinCF unavailable")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(a.poolPush)
	defer purego.SyscallN(a.poolPop, pool)

	targetRef := a.createCFURL(targetURL)
	if targetRef == 0 {
		t.Fatal("createCFURL(targetURL) returned 0")
	}
	defer a.release(targetRef)

	pacRef := a.createCFURL(srv.URL + "/corp-oversized-403-2.pac")
	if pacRef == 0 {
		t.Fatal("createCFURL(pacURL) returned 0")
	}
	defer a.release(pacRef)

	dict := objc.ID(objc.GetClass("NSMutableDictionary")).Send(objc.RegisterName("dictionary"))
	selSetObj := objc.RegisterName("setObject:forKey:")
	dict.Send(selSetObj, objc.ID(a.typePACURL), objc.ID(a.keyType))
	dict.Send(selSetObj, objc.ID(pacRef), objc.ID(a.keyPACURL))
	arr := objc.ID(objc.GetClass("NSArray")).Send(objc.RegisterName("arrayWithObject:"), dict)

	deadline := time.Now().Add(effectiveDarwinPACTimeout())
	gotFromList := firstSupportedDarwinProxy(a.proxies(uintptr(arr), targetRef, targetURL, deadline))
	if gotStr := fmtURL(gotFromList); gotStr != "http://127.0.0.1:9021" {
		t.Fatalf("a.proxies(typePACURL) = %q, want http://127.0.0.1:9021", gotStr)
	}
	if goForbiddenHits.Load() != 2 || cfServedHits.Load() != 2 {
		t.Fatalf("after a.proxies expected go403=2 cf200=2, got go403=%d cf200=%d",
			goForbiddenHits.Load(), cfServedHits.Load())
	}
}

func TestDarwinPACFetchSingleSharedDeadlineAndZeroIdleSockets(t *testing.T) {
	t.Run("stalled_pac_download_honors_single_timeout_budget", func(t *testing.T) {
		const testBudget = 160 * time.Millisecond
		darwinPACTimeoutOverrideNs.Store(int64(testBudget))
		defer darwinPACTimeoutOverrideNs.Store(0)

		unblock := make(chan struct{})
		defer close(unblock)
		stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer stalledSrv.Close()

		start := time.Now()
		got, err := darwinEvalPACURL(stalledSrv.URL+"/stalled.pac", "https://stream.example.test/live/ch1.m3u8?q=1")
		elapsed := time.Since(start)
		if err != nil || got != nil {
			t.Fatalf("stalled darwinEvalPACURL = (%v, %v), want (nil, nil)", got, err)
		}
		// Must complete within ~1x budget (allow scheduling headroom < 1.8x), never 2x+ across Go + fallback.
		if elapsed >= 290*time.Millisecond {
			t.Fatalf("stalled PAC fetch took %v (budget=%v), exceeded single-deadline budget", elapsed, testBudget)
		}
	})

	t.Run("stalled_cfnetwork_fallback_after_go_403_honors_single_timeout_budget", func(t *testing.T) {
		const testBudget = 160 * time.Millisecond
		darwinPACTimeoutOverrideNs.Store(int64(testBudget))
		defer darwinPACTimeoutOverrideNs.Store(0)

		unblock := make(chan struct{})
		defer close(unblock)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.UserAgent(), "Go-http-client") {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer srv.Close()

		start := time.Now()
		got, err := darwinEvalPACURL(srv.URL+"/stalled-after-403.pac", "https://stream.example.test/live/ch1.m3u8?q=1")
		elapsed := time.Since(start)
		if err != nil || got != nil {
			t.Fatalf("stalled fallback darwinEvalPACURL = (%v, %v), want (nil, nil)", got, err)
		}
		if elapsed >= 290*time.Millisecond {
			t.Fatalf("Go 403 + stalled CFNetwork fallback took %v (budget=%v), exceeded single-deadline budget", elapsed, testBudget)
		}
	})

	t.Run("twenty_pac_endpoints_leave_zero_idle_sockets", func(t *testing.T) {
		const endpointCount = 20
		var openConns atomic.Int64
		servers := make([]*httptest.Server, 0, endpointCount)
		defer func() {
			for _, s := range servers {
				s.Close()
			}
		}()

		for i := range endpointCount {
			port := 9100 + i
			pacBody := fmt.Sprintf(`function FindProxyForURL(url, host) { return "PROXY 127.0.0.1:%d"; }`, port)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
				_, _ = io.WriteString(w, pacBody)
			}))
			srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				switch state {
				case http.StateNew:
					openConns.Add(1)
				case http.StateClosed, http.StateHijacked:
					openConns.Add(-1)
				}
			}
			srv.Start()
			servers = append(servers, srv)
		}

		for i, srv := range servers {
			want := fmt.Sprintf("http://127.0.0.1:%d", 9100+i)
			got, err := darwinEvalPACURL(srv.URL+"/proxy.pac", "https://stream.example.test/ch.m3u8")
			if err != nil || fmtURL(got) != want {
				t.Fatalf("endpoint %d: got (%v, %v), want %s", i, got, err, want)
			}
		}

		deadline := time.Now().Add(250 * time.Millisecond)
		for openConns.Load() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if rem := openConns.Load(); rem != 0 {
			t.Fatalf("lingering open/idle PAC sockets across %d servers = %d, want 0", endpointCount, rem)
		}
	})
}

func TestDarwinPACHTTPSDirectiveAndInvalidPortSelection(t *testing.T) {
	cases := []struct {
		name      string
		pacReturn string
		wantProxy string
	}{
		{
			name:      "HTTPS directive preserved ahead of HTTP PROXY",
			pacReturn: "HTTPS 127.0.0.1:8911; PROXY 127.0.0.1:8912",
			wantProxy: "https://127.0.0.1:8911",
		},
		{
			name:      "HTTPS bracketed IPv6 with explicit port",
			pacReturn: "HTTPS [::1]:8911; PROXY 127.0.0.1:8912",
			wantProxy: "https://[::1]:8911",
		},
		{
			name:      "HTTPS hostname without port defaults to 443",
			pacReturn: "HTTPS proxy.example.test; PROXY 127.0.0.1:8912",
			wantProxy: "https://proxy.example.test:443",
		},
		{
			name:      "HTTPS bracketed IPv6 without port defaults to 443",
			pacReturn: "HTTPS [2001:db8::1]; PROXY 127.0.0.1:8912",
			wantProxy: "https://[2001:db8::1]:443",
		},
		{
			name:      "HTTPS long FQDN exceeding 63 hex chars",
			pacReturn: "HTTPS very-long-secure-proxy-gateway-01.corp.example.test:8443",
			wantProxy: "https://very-long-secure-proxy-gateway-01.corp.example.test:8443",
		},
		{
			name:      "PROXY port > 65535 skipped in favor of next valid proxy",
			pacReturn: "PROXY 127.0.0.1:70000; PROXY 127.0.0.1:8080",
			wantProxy: "http://127.0.0.1:8080",
		},
		{
			name:      "PROXY port 0 skipped in favor of next valid proxy",
			pacReturn: "PROXY 127.0.0.1:0; PROXY 127.0.0.1:8080",
			wantProxy: "http://127.0.0.1:8080",
		},
		{
			name:      "PROXY 32-bit overflow port skipped in favor of next valid proxy",
			pacReturn: "PROXY 127.0.0.1:4294967376; PROXY 127.0.0.1:8080",
			wantProxy: "http://127.0.0.1:8080",
		},
		{
			name:      "HTTPS invalid port > 65535 skipped in favor of fallback proxy",
			pacReturn: "HTTPS 127.0.0.1:70000; HTTPS 127.0.0.1:8443",
			wantProxy: "https://127.0.0.1:8443",
		},
		{
			name:      "SOCKS5 invalid port > 65535 skipped in favor of valid SOCKS5",
			pacReturn: "SOCKS5 127.0.0.1:70000; SOCKS5 127.0.0.1:1080",
			wantProxy: "socks5://127.0.0.1:1080",
		},
		{
			name:      "lone invalid port falls open to direct",
			pacReturn: "PROXY 127.0.0.1:70000",
			wantProxy: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`function FindProxyForURL(url, host) { return %q; }`, tc.pacReturn)
			got, err := darwinEvalPACScript(script, "https://stream.example.test/live/ch1.m3u8?token=abc")
			if err != nil {
				t.Fatalf("darwinEvalPACScript error: %v", err)
			}
			if gotStr := fmtURL(got); gotStr != tc.wantProxy {
				t.Fatalf("PAC %q -> %q, want %q", tc.pacReturn, gotStr, tc.wantProxy)
			}
		})
	}

	// Direct check on a.server() when CFDictionary carries out-of-range ports (0, 70000, >32-bit).
	a := darwinCF()
	if a == nil {
		t.Fatal("darwinCF unavailable")
	}
	pool, _, _ := purego.SyscallN(a.poolPush)
	defer purego.SyscallN(a.poolPop, pool)

	hostRef := a.stringCreate(0, "127.0.0.1", cfStringEncodingUTF8)
	defer a.release(hostRef)
	selDict := objc.RegisterName("dictionary")
	selSetObj := objc.RegisterName("setObject:forKey:")
	selNum := objc.RegisterName("numberWithLongLong:")
	for _, badPort := range []int64{-1, 0, 65536, 70000, (1 << 32) + 80} {
		d := objc.ID(objc.GetClass("NSMutableDictionary")).Send(selDict)
		n := objc.ID(objc.GetClass("NSNumber")).Send(selNum, badPort)
		d.Send(selSetObj, objc.ID(hostRef), objc.ID(a.keyHost))
		d.Send(selSetObj, n, objc.ID(a.keyPort))
		if got := a.server("http", uintptr(d)); got != "" {
			t.Fatalf("a.server with invalid port %d = %q, want empty string", badPort, got)
		}
	}
}

func TestDarwinFilePACLiteralPercentAndIPv6Zone25(t *testing.T) {
	t.Run("file_pac_with_literal_percent20_in_filename", func(t *testing.T) {
		dir := t.TempDir()
		const pacContent = `
function FindProxyForURL(url, host) {
	if (url === "https://stream.example.test/live/ch.m3u8?token=1") {
		return "PROXY 127.0.0.1:8951";
	}
	return "PROXY 127.0.0.1:8952";
}
`
		literalPctPath := filepath.Join(dir, "route%20name.pac")
		if err := os.WriteFile(literalPctPath, []byte(pacContent), 0o600); err != nil {
			t.Fatal(err)
		}
		filePACURL := (&url.URL{Scheme: "file", Path: literalPctPath}).String()
		if !strings.Contains(filePACURL, "route%2520name.pac") {
			t.Fatalf("expected encoded %%2520 in file URL, got %q", filePACURL)
		}
		got, err := darwinEvalPACURL(filePACURL, "https://stream.example.test/live/ch.m3u8?token=1")
		if err != nil {
			t.Fatalf("darwinEvalPACURL(%q) error: %v", filePACURL, err)
		}
		if gotStr := fmtURL(got); gotStr != "http://127.0.0.1:8951" {
			t.Fatalf("darwinEvalPACURL(%q) = %q, want http://127.0.0.1:8951", filePACURL, gotStr)
		}

		// Also verify file with an actual space in filename ("route name.pac" -> route%20name.pac in URL) still works.
		spacePath := filepath.Join(dir, "route name.pac")
		if err := os.WriteFile(spacePath, []byte(pacContent), 0o600); err != nil {
			t.Fatal(err)
		}
		spacePACURL := (&url.URL{Scheme: "file", Path: spacePath}).String()
		gotSpace, err := darwinEvalPACURL(spacePACURL, "https://stream.example.test/live/ch.m3u8?token=1")
		if err != nil || fmtURL(gotSpace) != "http://127.0.0.1:8951" {
			t.Fatalf("darwinEvalPACURL(%q) = (%v, %v), want http://127.0.0.1:8951", spacePACURL, gotSpace, err)
		}
	})

	t.Run("ipv6_zone_25en0_preserved_in_sanitize_and_pac_eval", func(t *testing.T) {
		parsed, err := url.Parse("http://user:pw@[FE80::1%2525en0]:8080/live?q=1#frag")
		if err != nil {
			t.Fatalf("url.Parse failed: %v", err)
		}
		sanitized, ok := sanitizeDarwinProxyTargetURL(parsed)
		const wantSanitized = "http://[fe80::1%2525en0]:8080/live?q=1"
		if !ok || sanitized != wantSanitized {
			t.Fatalf("sanitizeDarwinProxyTargetURL = (%q, %v), want (%q, true)", sanitized, ok, wantSanitized)
		}
		reparsed, err := url.Parse(sanitized)
		if err != nil {
			t.Fatalf("re-parse sanitized URL %q failed: %v", sanitized, err)
		}
		addr, err := netip.ParseAddr(reparsed.Hostname())
		if err != nil {
			t.Fatalf("netip.ParseAddr(%q) failed: %v", reparsed.Hostname(), err)
		}
		if addr.Zone() != "25en0" {
			t.Fatalf("reparsed IPv6 zone = %q, want %q", addr.Zone(), "25en0")
		}

		const zonePAC = `
function FindProxyForURL(url, host) {
	if (url === "http://[fe80::1%2525en0]/live") {
		return "PROXY 127.0.0.1:8961";
	}
	return "DIRECT";
}
`
		got, err := darwinEvalPACScript(zonePAC, "http://[FE80::1%2525en0]/live")
		if err != nil {
			t.Fatalf("darwinEvalPACScript with IPv6 zone 25en0 error: %v", err)
		}
		if gotStr := fmtURL(got); gotStr != "http://127.0.0.1:8961" {
			t.Fatalf("darwinEvalPACScript(IPv6 zone 25en0) = %q, want http://127.0.0.1:8961", gotStr)
		}
	})
}
