package source

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestRound56CodexCrossOriginRedirectStripsCustomAPIKey(t *testing.T) {
	var seenKey, seenLang string
	originB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("X-API-Key")
		seenLang = r.Header.Get("Accept-Language")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CH1\nhttp://example.test/1.ts\n")
	}))
	defer originB.Close()

	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "secret-api-key" {
			http.Error(w, "missing api key on origin A", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, originB.URL+"/list.m3u", http.StatusFound)
	}))
	defer originA.Close()

	headers := map[string]string{
		"X-API-Key":       "secret-api-key",
		"Accept-Language": "en-US",
	}
	if _, err := FetchRemote(context.Background(), originA.Client(), originA.URL+"/list.m3u", headers); err != nil {
		t.Fatalf("FetchRemote: %v", err)
	}
	if seenKey != "" {
		t.Fatalf("cross-origin redirect leaked X-API-Key = %q", seenKey)
	}
	if seenLang != "en-US" {
		t.Fatalf("safe Accept-Language header = %q, want en-US", seenLang)
	}
}

func TestRound56CodexHLSDefineExpansionBudgetRejectsBomb(t *testing.T) {
	chunk := strings.Repeat("a", 8192)
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString(`#EXT-X-DEFINE:NAME="big",VALUE="` + chunk + "\"\n")
	// 256 refs * 8 KiB = 2 MiB > 64 KiB budget while raw playlist is only ~10 KiB.
	for i := 0; i < 64; i++ {
		b.WriteString("#EXTINF:2,\n")
		b.WriteString("https://example.test/{$big}{$big}{$big}{$big}.ts\n")
	}
	base, _ := url.Parse("https://example.test/index.m3u8")
	if _, _, err := ExpandHLSPlaylistWithVariablesBounded(b.String(), base, HLSVariables{}, 64<<10); !errors.Is(err, ErrHLSPlaylistTooLarge) {
		t.Fatalf("ExpandHLSPlaylistWithVariablesBounded err = %v, want ErrHLSPlaylistTooLarge", err)
	}
	if _, err := RewriteProxyHLSPlaylistWithVariablesBounded(b.String(), base, HLSVariables{}, 64<<10, func(absURL, ext string, _ HLSVariables) string {
		return "/p/x" + ext
	}); !errors.Is(err, ErrHLSPlaylistTooLarge) {
		t.Fatalf("RewriteProxyHLSPlaylistWithVariablesBounded err = %v, want ErrHLSPlaylistTooLarge", err)
	}
}

func TestRound56CodexRejectsMalformedProxyUserinfoPathQueryFragment(t *testing.T) {
	bad := []string{
		"http://alice:80/rest@proxy.example:8080",
		"http://proxy.example:8080/path",
		"http://proxy.example:8080?token=1",
		"http://proxy.example:8080#frag",
		"socks5h://user:pass@proxy.example:1080/path?mode=1",
	}
	for _, raw := range bad {
		if u, err := ParseProxyURL("", raw); err == nil {
			t.Errorf("ParseProxyURL(%q) = %v, want validation error", raw, u)
		}
		if _, err := NewHTTPClient(0, ProxyConfig{UseCustomProxy: true, CustomProxyAddr: raw}); err == nil {
			t.Errorf("NewHTTPClient(%q) succeeded, want error", raw)
		}
	}
	if u, err := ParseProxyURL("", "http://proxy.example:8080/"); err != nil || u.Host != "proxy.example:8080" {
		t.Errorf("root slash proxy rejected: u=%v err=%v", u, err)
	}
}

func TestRound56CodexHLSResolvedURICumulativeBudgetAndRegistryCap(t *testing.T) {
	longDir := "/" + strings.Repeat("d", 4096) + "/"
	base, err := url.Parse("https://cdn.example.test" + longDir + "index.m3u8")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n")
	for i := 0; i < 40; i++ {
		pl.WriteString("#EXTINF:2,\n")
		pl.WriteString("s" + strings.Repeat("0", 2) + ".ts\n")
	}
	registered := 0
	_, err = RewriteProxyHLSPlaylistWithVariablesBounded(pl.String(), base, HLSVariables{}, 32<<10, func(absURL, ext string, _ HLSVariables) string {
		registered++
		return "/p/tok" + ext
	})
	if !errors.Is(err, ErrHLSPlaylistTooLarge) {
		t.Fatalf("RewriteProxyHLSPlaylistWithVariablesBounded err = %v, want ErrHLSPlaylistTooLarge", err)
	}
	if registered >= 10 {
		t.Fatalf("registered %d oversized resolved URIs before budget cutoff, want < 10", registered)
	}

	// Single resolved URI exceeding MaxHLSResolvedURILen must be rejected before proxyURI runs.
	hugeBase, _ := url.Parse("https://cdn.example.test/" + strings.Repeat("x", MaxHLSResolvedURILen) + "/index.m3u8")
	calls := 0
	if _, err := RewriteProxyHLSPlaylistWithVariablesBounded("#EXTM3U\n#EXTINF:2,\nseg.ts\n", hugeBase, HLSVariables{}, MaxExpandedHLSPlaylistBytes, func(string, string, HLSVariables) string {
		calls++
		return "/p/x.ts"
	}); !errors.Is(err, ErrHLSPlaylistTooLarge) || calls != 0 {
		t.Fatalf("single oversized URI: err=%v calls=%d, want ErrHLSPlaylistTooLarge and 0 calls", err, calls)
	}

	// HLSProxyTargets must evict old entries once totalBytes exceeds maxHLSProxyRegistryBytes while keeping root.
	var targets HLSProxyTargets
	rootTok := targets.RegisterRoot("https://cdn.example.test/root.m3u8", HLSVariables{})
	payload := strings.Repeat("z", 60<<10)
	for i := 0; i < 400; i++ {
		targets.Register("https://cdn.example.test/"+string(rune('a'+(i%26)))+strings.Repeat("k", i%17)+"/"+payload, HLSVariables{})
	}
	if _, _, ok := targets.Lookup(rootTok); !ok {
		t.Fatal("root token evicted under byte pressure")
	}
	if targets.totalBytes > maxHLSProxyRegistryBytes {
		t.Fatalf("HLSProxyTargets totalBytes = %d > cap %d", targets.totalBytes, maxHLSProxyRegistryBytes)
	}
}

func TestRound56CodexCanonicalOriginPreservesIPv6ZoneCase(t *testing.T) {
	oLower := CanonicalOrigin("http://[fe80::1%25en0]/live.m3u8")
	oUpper := CanonicalOrigin("http://[fe80::1%25EN0]/live.m3u8")
	if oLower == "" || oUpper == "" || oLower == oUpper {
		t.Fatalf("IPv6 zone case collapsed: lower=%q upper=%q", oLower, oUpper)
	}
	if CanonicalOrigin("HTTP://[FE80::1%25en0]:80/a") != oLower {
		t.Fatalf("CanonicalOrigin failed to canonicalize scheme/hex/default port: got %q want %q",
			CanonicalOrigin("HTTP://[FE80::1%25en0]:80/a"), oLower)
	}
}

func TestRound56CodexSystemProxyInvalidFailsClosed(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://bad.proxy:8080/path")
	t.Setenv("HTTPS_PROXY", "http://bad.proxy:8080/path")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	env, cleanup, err := MediaSubprocessProxyEnv(nil, "https://stream.example.test/live.m3u8", "", true, false, false)
	if cleanup != nil {
		cleanup()
	}
	if err == nil {
		t.Fatalf("MediaSubprocessProxyEnv succeeded with invalid system proxy (env=%v), want fail-closed error", env)
	}
}
