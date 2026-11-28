package source_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound38RedirectHostProxyChangesInvalidateXMLTV(t *testing.T) {
	const guideURL = "http://demo-a.test/demo-a.xml"
	var redirectHits, hitsA, hitsB atomic.Int32
	proxy := func(title string, hits *atomic.Int32) *url.URL {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.URL.String() != guideURL {
				t.Errorf("proxy received %s, want %s", r.URL, guideURL)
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
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, guideURL, http.StatusFound)
	}))
	defer redirect.Close()
	var active atomic.Pointer[url.URL]
	active.Store(proxyA)
	source.SetRound38NativeProxy(t, func(req *http.Request) (*url.URL, error) {
		if req.URL.String() == guideURL {
			return active.Load(), nil
		}
		return nil, nil
	})

	dir := t.TempDir()
	initial := redirect.URL + "/demo-a.xml"
	key := source.CaptureSystemProxySnapshot().TransportKey(initial)
	ch := model.Channel{model.KeyTvgID: "demo-a"}
	lookup := func(manager *epg.Manager, title string, cached bool, a, b int32) {
		t.Helper()
		snap := source.CaptureSystemProxySnapshot()
		spec := epg.SourceSpec{
			URL: initial, TransportKey: snap.TransportKey(initial),
			CacheValid: func() bool { return snap.CacheValid(initial) },
			NativeHops: snap.ObservedNativeHops, ValidateHops: snap.ValidateNativeHops,
		}
		if spec.TransportKey != key {
			t.Fatalf("redirect-only native proxy change affected the initial transport key")
		}
		tr := &http.Transport{Proxy: snap.ProxyFunc()}
		defer tr.CloseIdleConnections()
		result := manager.Lookup(t.Context(), &http.Client{Transport: tr}, ch, []epg.SourceSpec{spec}, time.Now())
		if len(result.Programs) != 1 || result.Programs[0].Title != title ||
			len(result.Attempts) != 1 || !result.Attempts[0].Success || result.Attempts[0].FromCache != cached {
			t.Fatalf("lookup = %+v, want title=%q cache=%t", result, title, cached)
		}
		if gotA, gotB, gotRedirect := hitsA.Load(), hitsB.Load(), redirectHits.Load(); gotA != a || gotB != b || gotRedirect != a+b {
			t.Fatalf("upstream calls = (%d, %d, %d), want (%d, %d, %d)", gotA, gotB, gotRedirect, a, b, a+b)
		}
	}

	manager := epg.NewManager(dir, time.Hour)
	lookup(manager, "demo-a", false, 1, 0)
	lookup(manager, "demo-a", true, 1, 0)
	active.Store(proxyB)
	lookup(manager, "demo-b", false, 1, 1)
	lookup(manager, "demo-b", true, 1, 1)
	active.Store(proxyA)
	lookup(manager, "demo-a", false, 2, 1)

	manager = epg.NewManager(dir, time.Hour)
	lookup(manager, "demo-a", true, 2, 1)
	active.Store(proxyB)
	lookup(epg.NewManager(dir, time.Hour), "demo-b", false, 2, 2)
	manager = epg.NewManager(dir, time.Hour)
	lookup(manager, "demo-b", true, 2, 2)
	lookup(manager, "demo-b", true, 2, 2)
	active.Store(proxyA)
	// A disk hit must also attach the metadata to the in-memory entry.
	lookup(manager, "demo-a", false, 3, 2)
	lookup(epg.NewManager(dir, time.Hour), "demo-a", true, 3, 2)
}
