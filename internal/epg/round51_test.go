package epg

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound51MemberGuideCacheKeepsRequestIdentity(t *testing.T) {
	writeGuide := func(w http.ResponseWriter, title string) {
		fmt.Fprintf(w, `<tv><programme start="20260101000000 +0000" stop="20260101235959 +0000" channel="demo-a"><title>%s</title></programme></tv>`, title)
	}
	var directHits, proxyHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		writeGuide(w, "demo-a")
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL.String() != origin.URL+"/demo-a.xml" {
			t.Errorf("requested guide = %s", r.URL)
		}
		writeGuide(w, "demo-b")
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()

	endpoint := origin.URL + "/demo-a.xml"
	first := &model.Config{ID: "demo-a", EPGURL: endpoint}
	second := &model.Config{ID: "demo-b", URLTvgs: []string{endpoint, endpoint}}
	merged := &model.Config{ID: "demo-c", Type: model.ConfigTypeMerge, URLTvgs: []string{endpoint}}
	ch := model.Channel{model.KeyTvgID: "demo-a", model.KeyMergeSourceID: first.ID}
	specs := BuildSourcePriorityWithMergeMembers(merged, ch, []*model.Config{first, second}, endpoint, endpoint)
	if len(specs) != 3 || specs[0].MergeMemberID != first.ID || specs[1].MergeMemberID != second.ID || specs[2].MergeMemberID != "" {
		t.Fatalf("guide order and deduplication = %+v", specs)
	}
	specs[0].Client = origin.Client()
	specs[1].Client = &http.Client{Transport: transport}
	// Even if the transport keys are identical, different members own their cache entries.
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	check := func(mgr *Manager, fromCache bool) {
		t.Helper()
		for i, title := range []string{"demo-a", "demo-b"} {
			got := mgr.Lookup(t.Context(), nil, ch, specs[i:i+1], now)
			if got.Current == nil || got.Current.Title != title || got.Attempts[0].FromCache != fromCache {
				t.Fatalf("member %q, cached=%t, result=%+v", specs[i].MergeMemberID, fromCache, got)
			}
		}
	}
	mgr := NewManager(dir, time.Hour)
	check(mgr, false)
	check(mgr, true)
	check(NewManager(dir, time.Hour), true)
	if directHits.Load() != 1 || proxyHits.Load() != 1 {
		t.Fatalf("direct requests=%d, proxy requests=%d", directHits.Load(), proxyHits.Load())
	}

	a := SourceSpec{URL: endpoint, Headers: map[string]string{"Authorization": "Bearer demo-a", "X-Demo": "demo-b"}}
	b := SourceSpec{URL: endpoint, Headers: map[string]string{"authorization": " Bearer demo-a ", "x-demo": "demo-b"}}
	if guideCacheKey(a) != guideCacheKey(b) {
		t.Fatal("equivalent effective headers have different request identities")
	}
	b.Headers["authorization"] = "Bearer demo-b"
	if guideCacheKey(a) == guideCacheKey(b) {
		t.Fatal("different authorization shares the same cache key")
	}
}

func TestRound51ExplicitGuideCredentialScope(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("redirect leaked credentials to %s", r.URL)
		}
		fmt.Fprint(w, `<tv><programme start="20260101000000 +0000" stop="20260101235959 +0000" channel="demo-a"><title>demo-a</title></programme></tv>`)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("demo-c")
		if r.Header.Get("Authorization") != "Bearer demo-c" || err != nil || cookie.Value != "demo-b" {
			t.Errorf("explicit guide request omitted its credentials")
		}
		http.Redirect(w, r, target.URL+"/demo-a.xml", http.StatusFound)
	}))
	defer origin.Close()
	ch := model.Channel{model.KeyTvgID: "demo-a"}
	for _, kind := range []model.ConfigType{model.ConfigTypeMerge, model.ConfigTypeLocal, model.ConfigTypeBlank, model.ConfigTypeRemote} {
		t.Run(string(kind), func(t *testing.T) {
			cfg := &model.Config{
				Type: kind, EPGURL: origin.URL + "/demo-a.xml", URLTvgs: []string{target.URL + "/demo-b.xml"},
				Headers: map[string]string{"Authorization": "Bearer demo-c", "Cookie": (&http.Cookie{Name: "demo-c", Value: "demo-b"}).String()},
			}
			if kind == model.ConfigTypeRemote {
				cfg.RemoteURL = target.URL + "/demo-a.m3u"
			}
			specs := BuildSourcePriority(cfg, "")
			if len(specs) != 2 || specs[0].URL != cfg.EPGURL {
				t.Fatalf("guide order = %+v", specs)
			}
			if kind == model.ConfigTypeRemote {
				if len(specs[0].Headers) != 0 || len(specs[1].Headers) != 2 {
					t.Fatalf("remote headers: explicit cross-origin=%v, embedded same-origin=%v", specs[0].Headers, specs[1].Headers)
				}
				return
			}
			if len(specs[1].Headers) != 0 {
				t.Fatalf("embedded guide received %v", specs[1].Headers)
			}
			result := NewManager("", time.Hour).Lookup(t.Context(), origin.Client(), ch, specs, time.Now())
			if len(result.Programs) != 1 || result.Programs[0].Title != "demo-a" || result.Attempts[1].Attempted {
				t.Fatalf("explicit guide lookup = %+v", result)
			}
		})
	}
}

func TestRound51MemberGuideFallsThroughUnauthorized(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		calls = append(calls, auth)
		if auth != "demo-a" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `<tv><programme start="20260101000000 +0000" stop="20260101235959 +0000" channel="demo-a"><title>demo-a</title></programme></tv>`)
	}))
	defer server.Close()
	ch := model.Channel{model.KeyTvgID: "demo-a", model.KeyMergeSourceID: "demo-b"}
	members := []*model.Config{{ID: "demo-b"}}
	for _, id := range []string{"demo-c", "demo-a"} {
		members = append(members, &model.Config{
			ID: id, RemoteURL: server.URL + "/" + id + ".m3u", EPGURL: "/demo-a.xml",
			Headers: map[string]string{"Authorization": "Bearer " + id},
		})
	}
	merged := &model.Config{Type: model.ConfigTypeMerge, URLTvgs: []string{server.URL + "/demo-a.xml"}}
	specs := BuildSourcePriorityWithMergeMembers(merged, ch, members, "")
	mgr := NewManager(t.TempDir(), time.Hour)
	got := mgr.Lookup(t.Context(), server.Client(), ch, specs, time.Now())
	server.Close()
	if len(got.Attempts) != 2 || !strings.Contains(got.Attempts[0].Error, "HTTP 401") || !got.Attempts[1].Success ||
		len(got.Programs) != 1 || strings.Join(calls, ",") != "demo-c,demo-a" {
		t.Fatalf("calls = %q, result = %+v", calls, got)
	}
}
