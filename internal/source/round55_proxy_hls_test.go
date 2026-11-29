package source

import (
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"testing"
	"time"
)

func TestRound55MixedCaseNoProxy(t *testing.T) {
	resetRound55ProxyEnv(t)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8920")
	t.Setenv("No_Proxy", "iptv.example, iptv.example")
	bypassed := []string{"http://iptv.example/live.m3u8"}
	if runtime.GOOS != "windows" {
		// Distinct spellings coexist on Unix and contribute to the same bypass list.
		t.Setenv("NO_PROXY", "upper.example")
		t.Setenv("no_proxy", "lower.example, upper.example")
		bypassed = append(bypassed, "http://upper.example/live", "http://lower.example/live")
	}
	client, err := NewHTTPClient(time.Second, ProxyConfig{UseSystemProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := CaptureSystemProxySnapshot()
	for _, target := range bypassed {
		checkRound55Proxy(t, target, "", SystemProxyDynamic, BaseHTTPTransport(client.Transport).Proxy, snapshot.ProxyFunc())
	}
	checkRound55Proxy(t, "http://elsewhere.example/live.m3u8", "http://127.0.0.1:8920",
		SystemProxyDynamic, BaseHTTPTransport(client.Transport).Proxy, snapshot.ProxyFunc())
	if got := EffectiveSystemProxyForURL(bypassed[0]); got != "" {
		t.Errorf("EffectiveSystemProxyForURL(%q) = %q, want direct", bypassed[0], got)
	}
	const changed = "http://new.example/live.m3u8"
	key := snapshot.TransportKey(changed)
	t.Setenv("No_Proxy", "new.example")
	checkRound55Proxy(t, changed, "", SystemProxyDynamic)
	checkRound55Proxy(t, changed, "http://127.0.0.1:8920", snapshot.ProxyFunc())
	if key == CaptureSystemProxySnapshot().TransportKey(changed) || key != snapshot.TransportKey(changed) {
		t.Error("proxy snapshot keys did not retain their captured bypass rules")
	}
}

func TestRound55PortlessSystemSOCKSProxy(t *testing.T) {
	resetRound55ProxyEnv(t)
	const target = "http://iptv.example/live.m3u8"
	for _, tc := range []struct{ proxy, want string }{
		{"socks5://proxy.example", "socks5://proxy.example:1080"},
		{"socks5h://user:p%40ss@proxy.example", "socks5h://user:p%40ss@proxy.example:1080"},
		{"socks5://[::1]", "socks5://[::1]:1080"},
		{"socks5h://[fe80::1%25en0]", "socks5h://[fe80::1%25en0]:1080"},
		{"socks5://proxy.example:1081", "socks5://proxy.example:1081"},
	} {
		t.Run(tc.proxy, func(t *testing.T) {
			t.Setenv("ALL_PROXY", tc.proxy)
			checkRound55Proxy(t, target, tc.want, SystemProxyDynamic, CaptureSystemProxySnapshot().ProxyFunc())
			if got := EffectiveSystemProxyForURL(target); got != tc.want {
				t.Errorf("effective proxy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRound55MixedCaseNoProxyWithoutEndpoint(t *testing.T) {
	resetRound55ProxyEnv(t)
	t.Setenv("No_Proxy", "iptv.example")
	native := nativeSystemProxy
	t.Cleanup(func() { nativeSystemProxy = native })
	nativeSystemProxy = func(*http.Request) (*url.URL, error) {
		t.Error("native resolver called with an explicit bypass policy")
		return nil, nil
	}
	checkRound55Proxy(t, "http://iptv.example/live.m3u8", "", SystemProxyDynamic, CaptureSystemProxySnapshot().ProxyFunc())
}

func resetRound55ProxyEnv(t *testing.T) {
	t.Helper()
	for _, key := range proxyEnvNames {
		t.Setenv(key, "")
	}
	clearAllNoProxyEnv(t)
}

func checkRound55Proxy(t *testing.T, target, want string, resolvers ...func(*http.Request) (*url.URL, error)) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, resolve := range resolvers {
		proxy, err := resolve(req)
		var got string
		if proxy != nil {
			got = proxy.String()
		}
		if err != nil || got != want {
			t.Errorf("resolver %d for %q = %q, %v, want %q", i, target, got, err, want)
		}
	}
}

func TestRound55HLSProxyTargetsBounded(t *testing.T) {
	var targets HLSProxyTargets
	const capEntries = 4096
	const segments = 5500
	const rootURL = "https://iptv.example/master.m3u8"
	root := targets.RegisterRoot(rootURL, HLSVariables{})
	const variantURL = "https://iptv.example/live.m3u8"
	withDefinition := HLSVariables{definitions: "#EXT-X-DEFINE:NAME=\"id\",VALUE=\"live\"\n"}
	active := targets.Register(variantURL, withDefinition)
	stale := targets.Register(variantURL, HLSVariables{})
	if active == stale {
		t.Fatal("different inherited variables received the same token")
	}
	var first, last string
	for i := range segments {
		raw := fmt.Sprintf("https://iptv.example/seg-%d.ts", i)
		token := targets.Register(raw, HLSVariables{})
		if i == 0 {
			first = token
		}
		last = token
		if len(targets.targets) > capEntries || len(targets.tokens) > capEntries {
			t.Fatalf("registry exceeded %d entries after segment %d (%d targets, %d tokens)", capEntries, i, len(targets.targets), len(targets.tokens))
		}
		if i%100 == 0 {
			if got, inherited, ok := targets.Lookup(active); !ok || got != variantURL || inherited.Definitions() != withDefinition.Definitions() {
				t.Fatalf("active variant lookup = %q, %q, %t", got, inherited.Definitions(), ok)
			}
		}
	}
	if _, _, ok := targets.Lookup(first); ok {
		t.Error("oldest segment still resolves after eviction")
	}
	lastURL := fmt.Sprintf("https://iptv.example/seg-%d.ts", segments-1)
	if got, _, ok := targets.Lookup(last); !ok || got != lastURL {
		t.Errorf("last segment lookup = %q, %t, want %q", got, ok, lastURL)
	}
	if got := targets.Register(lastURL, HLSVariables{}); got != last {
		t.Error("recent URL was assigned a second token")
	}
	if got, _, ok := targets.Lookup(root); !ok || got != rootURL {
		t.Errorf("published master lookup = %q, %t, want %q", got, ok, rootURL)
	}
	if got := targets.Register(variantURL, HLSVariables{}); got == stale {
		t.Error("evicted variant still has its old reverse token")
	}
	targets.Clear()
	if len(targets.targets) != 0 || len(targets.tokens) != 0 {
		t.Error("clear retained target entries")
	}
	if _, _, ok := targets.Lookup(root); ok {
		t.Error("published master still resolves after clear")
	}
	if got := targets.RegisterRoot(rootURL, HLSVariables{}); got == root {
		t.Error("registry reused the cleared token")
	}
}
