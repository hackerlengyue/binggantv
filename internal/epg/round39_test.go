package epg

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound39XMLTVValidatesConcurrentRedirectProxy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		joinEarly   bool
		switchProxy bool
		cacheCheck  bool
	}{
		{"replace a flight with observed proxy drift", false, true, false},
		{"retry a joined flight marked invalid", true, true, true},
		{"retry a joined flight with stale observed hops", true, true, false},
		{"coalesce with unchanged routing", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			manager := NewManager(t.TempDir(), time.Hour)
			dir := manager.cacheDir
			const guideURL = "http://demo-a.test/demo-a.xml"
			ch := model.Channel{model.KeyTvgID: "demo-a"}

			var hitsA, hitsB, redirects atomic.Int32
			atOrigin, releaseOrigin := make(chan struct{}), make(chan struct{})
			atA, releaseA := make(chan struct{}), make(chan struct{})
			wait := func(ch <-chan struct{}, step string) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("timed out waiting for %s", step)
				}
			}
			proxy := func(title string, hits *atomic.Int32) *url.URL {
				t.Helper()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.String() != guideURL {
						t.Errorf("proxy received %s, want %s", r.URL, guideURL)
					}
					if hits.Add(1) == 1 && title == "demo-a" {
						close(atA)
						select {
						case <-releaseA:
						case <-r.Context().Done():
							return
						}
					}
					_, _ = fmt.Fprintf(w, `<tv><channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="20261128100000 +0000" stop="20261128110000 +0000"><title>%s</title></programme></tv>`, title)
				}))
				t.Cleanup(server.Close)
				u, err := url.Parse(server.URL)
				if err != nil {
					t.Fatal(err)
				}
				return u
			}
			proxyA, proxyB := proxy("demo-a", &hitsA), proxy("demo-b", &hitsB)
			var active atomic.Pointer[url.URL]
			active.Store(proxyA)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if redirects.Add(1) == 1 {
					close(atOrigin)
					select {
					case <-releaseOrigin:
					case <-r.Context().Done():
						return
					}
				}
				http.Redirect(w, r, guideURL, http.StatusFound)
			}))
			t.Cleanup(origin.Close)

			// Each caller observes its own proxy decisions, as the native proxy snapshot does.
			lookup := func(manager *Manager) LookupResult {
				var mu sync.Mutex
				hops := make(map[string]string)
				transport := &http.Transport{Proxy: func(req *http.Request) (*url.URL, error) {
					if req.URL.String() != guideURL {
						return nil, nil
					}
					current := active.Load()
					mu.Lock()
					hops[guideURL] = current.String()
					mu.Unlock()
					return current, nil
				}}
				defer transport.CloseIdleConnections()
				spec := SourceSpec{
					URL: origin.URL + "/demo-a.xml", TransportKey: "demo-a",
					NativeHops: func() map[string]string {
						mu.Lock()
						defer mu.Unlock()
						return maps.Clone(hops)
					},
					ValidateHops: func(observed map[string]string) bool {
						return observed[guideURL] == active.Load().String()
					},
				}
				if tc.cacheCheck {
					spec.CacheValid = func() bool { return spec.ValidateHops(spec.NativeHops()) }
				}
				return manager.Lookup(ctx, &http.Client{Transport: transport}, ch, []SourceSpec{spec}, time.Now())
			}
			run := func() <-chan LookupResult {
				result := make(chan LookupResult, 1)
				go func() { result <- lookup(manager) }()
				return result
			}
			assertLookup := func(result <-chan LookupResult, title string, cached bool) {
				t.Helper()
				select {
				case got := <-result:
					if len(got.Programs) != 1 || got.Programs[0].Title != title ||
						len(got.Attempts) != 1 || !got.Attempts[0].Success || got.Attempts[0].FromCache != cached {
						t.Fatalf("lookup = %+v, want title=%q and cached=%t", got, title, cached)
					}
				case <-ctx.Done():
					t.Fatalf("timed out waiting for %q lookup", title)
				}
			}
			waitForJoin := func() {
				t.Helper()
				tick := time.NewTicker(time.Millisecond)
				defer tick.Stop()
				for {
					manager.mu.Lock()
					joined := false
					for _, f := range manager.flights {
						joined = f.waiters == 2
					}
					manager.mu.Unlock()
					if joined {
						return
					}
					select {
					case <-tick.C:
					case <-ctx.Done():
						t.Fatal("second lookup did not join the flight")
					}
				}
			}
			// Release held responses before server cleanup, including after a test failure.
			var onceOrigin, onceA sync.Once
			unblockOrigin := func() { onceOrigin.Do(func() { close(releaseOrigin) }) }
			unblockA := func() { onceA.Do(func() { close(releaseA) }) }
			defer unblockOrigin()
			defer unblockA()

			first := run()
			wait(atOrigin, "the initial request")
			var second <-chan LookupResult
			if tc.joinEarly {
				second = run()
				waitForJoin()
			}
			unblockOrigin()
			wait(atA, "the held proxy A response")
			if tc.switchProxy {
				active.Store(proxyB)
			}
			if second == nil {
				second = run()
				if tc.switchProxy {
					// A's response is still held when B completes.
					assertLookup(second, "demo-b", false)
					second = nil
				} else {
					waitForJoin()
				}
			}
			unblockA()
			assertLookup(first, "demo-a", false)
			wantTitle, wantB := "demo-a", int32(0)
			if tc.switchProxy {
				wantTitle, wantB = "demo-b", 1
			}
			if second != nil {
				assertLookup(second, wantTitle, false)
			}

			for _, cachedManager := range []*Manager{manager, NewManager(dir, time.Hour)} {
				result := make(chan LookupResult, 1)
				result <- lookup(cachedManager)
				assertLookup(result, wantTitle, true)
			}
			if a, b, r := hitsA.Load(), hitsB.Load(), redirects.Load(); a != 1 || b != wantB || r != a+b {
				t.Fatalf("requests = (%d, %d, %d), want (%d, %d, %d)", a, b, r, 1, wantB, 1+wantB)
			}
		})
	}
}
