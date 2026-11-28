package source

import (
	"net/http"
	"net/url"
	"testing"
)

// SetRound38NativeProxy lets the external integration test exercise the native
// resolver and the EPG package, which imports source, in the same test.
func SetRound38NativeProxy(t *testing.T, resolve func(*http.Request) (*url.URL, error)) {
	t.Helper()
	for _, name := range proxyEnvNames {
		t.Setenv(name, "")
	}
	previous := nativeSystemProxy
	t.Cleanup(func() { nativeSystemProxy = previous })
	nativeSystemProxy = resolve
}

func TestRound38NativeSnapshotValidatesHostSpecificHops(t *testing.T) {
	const initial = "http://127.0.0.1/demo-a.xml"
	const redirect = "http://demo-a.test/demo-a.xml"
	const first = "http://127.0.0.1:8080"
	const second = "http://127.0.0.1:8081"
	active := first
	SetRound38NativeProxy(t, func(req *http.Request) (*url.URL, error) {
		if req.URL.String() == redirect {
			return url.Parse(active)
		}
		return nil, nil
	})
	snap := CaptureSystemProxySnapshot()
	key := snap.TransportKey(initial)
	resolve := func(raw string, want string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := proxyDecisionKey(snap.ProxyFunc()(req)); got != want {
			t.Fatalf("proxy decision for %s = %q, want %q", raw, got, want)
		}
	}
	resolve(initial, "")
	resolve(redirect, first)
	hops := snap.ObservedNativeHops()
	if len(hops) != 1 || hops[redirect] != first || !snap.CacheValid(initial) || !snap.ValidateNativeHops(hops) {
		t.Fatalf("stable host-specific proxy was not eligible for caching: %v", hops)
	}
	hops[redirect] = second
	if snap.ObservedNativeHops()[redirect] != first {
		t.Fatal("observed hop map shared the snapshot's internal state")
	}
	hops = snap.ObservedNativeHops()

	active = second
	reopened := CaptureSystemProxySnapshot()
	if reopened.TransportKey(initial) != key || reopened.ValidateNativeHops(hops) || snap.CacheValid(initial) {
		t.Fatal("redirect change escaped validation or changed the initial cache key")
	}
	resolve(redirect, second)
	if snap.CacheValid(initial) {
		t.Fatal("snapshot accepted two different proxy decisions for the same request URL")
	}
	if !reopened.ValidateNativeHops(snap.ObservedNativeHops()) {
		t.Fatal("current native decisions did not validate")
	}

	// Compare against every initial URL, including previously probed URLs that
	// were not requested and are distinct from the original cache key.
	reopened.TransportKey(redirect)
	active = first
	if reopened.CacheValid(initial) {
		t.Fatal("snapshot ignored an earlier probe for another URL")
	}
	t.Setenv("HTTP_PROXY", first)
	if reopened.ValidateNativeHops(hops) || !reopened.ValidateNativeHops(nil) {
		t.Fatal("native hop validation ignored the appearance of proxy environment settings")
	}
	envSnapshot := CaptureSystemProxySnapshot()
	if envSnapshot.ObservedNativeHops() != nil || envSnapshot.ValidateNativeHops(hops) {
		t.Fatal("environment snapshot accepted native hop metadata")
	}
}
