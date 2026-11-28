package epg

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound40JoinedXMLTVRetriesFailedFlightAfterProxyDrift(t *testing.T) {
	for _, tc := range []struct {
		name        string
		switchProxy bool
		statusB     int
	}{
		{"redirect proxy changed", true, http.StatusOK},
		{"redirect proxy unchanged", false, http.StatusOK},
		{"replacement proxy also fails", true, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const redirectURL = "http://demo-a.test/demo-a.xml"
			atA, releaseA := make(chan struct{}), make(chan struct{})
			var hitsA, hitsB, redirects atomic.Int32
			proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.String() != redirectURL {
					t.Errorf("proxy A received %q, want %q", r.URL, redirectURL)
				}
				if hitsA.Add(1) == 1 {
					close(atA)
					select {
					case <-releaseA:
					case <-r.Context().Done():
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxyA.Close()
			var releaseOnce sync.Once
			unblockA := func() { releaseOnce.Do(func() { close(releaseA) }) }
			defer unblockA()
			proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.String() != redirectURL {
					t.Errorf("proxy B received %q, want %q", r.URL, redirectURL)
				}
				hitsB.Add(1)
				w.WriteHeader(tc.statusB)
				if tc.statusB == http.StatusOK {
					_, _ = io.WriteString(w, `<tv><channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="20261128100000 +0000" stop="20261128110000 +0000"><title>demo-b</title></programme></tv>`)
				}
			}))
			defer proxyB.Close()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				redirects.Add(1)
				http.Redirect(w, r, redirectURL, http.StatusFound)
			}))
			defer origin.Close()

			a, err := url.Parse(proxyA.URL)
			if err != nil {
				t.Fatal(err)
			}
			b, err := url.Parse(proxyB.URL)
			if err != nil {
				t.Fatal(err)
			}
			var active atomic.Pointer[url.URL]
			active.Store(a)
			manager := NewManager(t.TempDir(), time.Hour)

			lookup := func() <-chan LookupResult {
				var mu sync.Mutex
				hops := make(map[string]string)
				transport := &http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
					if r.URL.String() != redirectURL {
						return nil, nil
					}
					proxy := active.Load()
					mu.Lock()
					hops[redirectURL] = proxy.String()
					mu.Unlock()
					return proxy, nil
				}}
				spec := SourceSpec{
					URL: origin.URL + "/demo-a.xml", TransportKey: "demo-a",
					NativeHops: func() map[string]string {
						mu.Lock()
						defer mu.Unlock()
						return maps.Clone(hops)
					},
					ValidateHops: func(observed map[string]string) bool {
						return observed[redirectURL] == active.Load().String()
					},
				}
				result := make(chan LookupResult, 1)
				go func() {
					defer transport.CloseIdleConnections()
					ch := model.Channel{model.KeyTvgID: "demo-a"}
					result <- manager.Lookup(ctx, &http.Client{Transport: transport}, ch, []SourceSpec{spec}, time.Now())
				}()
				return result
			}
			await := func(result <-chan LookupResult) LookupResult {
				t.Helper()
				select {
				case got := <-result:
					return got
				case <-ctx.Done():
					t.Fatal("lookup did not finish")
					return LookupResult{}
				}
			}
			assertError := func(result LookupResult, status string) {
				t.Helper()
				if len(result.Programs) != 0 || len(result.Attempts) != 1 || result.Attempts[0].Success ||
					!strings.Contains(result.Attempts[0].Error, status) {
					t.Fatalf("lookup = %+v, want %s", result, status)
				}
			}

			owner := lookup()
			select {
			case <-atA:
			case <-ctx.Done():
				t.Fatal("owner request did not reach proxy A")
			}
			joined := lookup()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				manager.mu.Lock()
				shared := false
				for _, f := range manager.flights {
					shared = f.waiters == 2
				}
				manager.mu.Unlock()
				if shared {
					break
				}
				select {
				case <-tick.C:
				case <-ctx.Done():
					t.Fatal("second lookup did not join the held flight")
				}
			}
			wantB := int32(0)
			if tc.switchProxy {
				active.Store(b)
				wantB = 1
			}
			unblockA()
			assertError(await(owner), "HTTP 502")
			result := await(joined)
			switch {
			case !tc.switchProxy:
				assertError(result, "HTTP 502")
			case tc.statusB != http.StatusOK:
				assertError(result, "HTTP 503")
			default:
				if len(result.Programs) != 1 || result.Programs[0].Title != "demo-b" ||
					len(result.Attempts) != 1 || !result.Attempts[0].Success || result.Attempts[0].FromCache {
					t.Fatalf("retried lookup = %+v, want a fresh demo-b program", result)
				}
			}
			if a, b, r := hitsA.Load(), hitsB.Load(), redirects.Load(); a != 1 || b != wantB || r != 1+wantB {
				t.Errorf("requests = (%d, %d, %d), want (1, %d, %d)", a, b, r, wantB, 1+wantB)
			}
		})
	}
}
