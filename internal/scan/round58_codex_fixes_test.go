package scan

import (
	"net/http"
	"reflect"
	"testing"

	"kankan/internal/source"
)

// Codex P1-15: the managed HTTP scan client must resolve system proxies through the same
// dynamic resolver enhanced scans and source fetches use, so OS-level (macOS/Windows)
// proxy settings are honored instead of only net/http's environment snapshot.
func TestRound58CodexManagedScanClientUsesDynamicSystemProxy(t *testing.T) {
	for _, name := range []string{
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy",
		"NO_PROXY", "no_proxy", "No_Proxy", "No_proxy", "no_Proxy",
	} {
		t.Setenv(name, "")
	}

	client, err := newManagedScanHTTPClient(Config{Concurrency: 4})
	if err != nil {
		t.Fatalf("newManagedScanHTTPClient: %v", err)
	}
	tr := client.Transport.(*http.Transport)
	if tr.Proxy == nil {
		t.Fatal("managed scan transport has no proxy resolver")
	}
	if got, want := reflect.ValueOf(tr.Proxy).Pointer(), reflect.ValueOf(source.SystemProxyDynamic).Pointer(); got != want {
		t.Fatal("managed scan transport does not use source.SystemProxyDynamic (OS-level proxies are skipped)")
	}

	// ALL_PROXY is honored by the dynamic resolver but ignored by http.ProxyFromEnvironment.
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1080")
	req, err := http.NewRequest(http.MethodGet, "http://scan-origin.invalid/live.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := tr.Proxy(req)
	if err != nil || proxyURL == nil || proxyURL.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("dynamic system proxy for scan request = %v, %v, want socks5://127.0.0.1:1080", proxyURL, err)
	}

	// DisableSystemProxy still wins over every system setting.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	directClient, err := newManagedScanHTTPClient(Config{Concurrency: 4, DisableSystemProxy: true})
	if err != nil {
		t.Fatalf("newManagedScanHTTPClient(direct): %v", err)
	}
	directTransport := directClient.Transport.(*http.Transport)
	if directTransport.Proxy != nil {
		if directURL, directErr := directTransport.Proxy(req); directErr != nil || directURL != nil {
			t.Fatalf("DisableSystemProxy transport proxy = %v, %v, want a direct connection", directURL, directErr)
		}
	}
}
