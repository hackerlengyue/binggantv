package epg

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func TestRound38XMLTVHopMetadataLifecycle(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, round35Guide)
	}))
	defer server.Close()

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	const hop = "http://demo-a.test/demo-a.xml"
	const proxy = "http://127.0.0.1:8080"
	wantHops := map[string]string{hop: proxy}
	spec := SourceSpec{
		URL: server.URL + "/demo-a.xml", TransportKey: "demo-a",
		NativeHops: func() map[string]string { return wantHops },
		ValidateHops: func(hops map[string]string) bool {
			valid := maps.Equal(hops, wantHops)
			delete(hops, hop)
			return valid
		},
	}
	ch := model.Channel{model.KeyTvgID: "demo-a"}
	lookup := func(m *Manager, cached bool, wantHits int32) {
		t.Helper()
		result := m.Lookup(t.Context(), server.Client(), ch, []SourceSpec{spec}, time.Now())
		if len(result.Programs) != 1 || len(result.Attempts) != 1 ||
			!result.Attempts[0].Success || result.Attempts[0].FromCache != cached || hits.Load() != wantHits {
			t.Fatalf("lookup = %+v, hits=%d, want cache=%t and hits=%d", result, hits.Load(), cached, wantHits)
		}
	}
	key := guideCacheKey(spec)
	hopsFile := filepath.Join(dir, key+hopsSuffix)
	checkHops := func() {
		t.Helper()
		info, err := os.Stat(hopsFile)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("hop metadata permissions = %o", info.Mode().Perm())
		}
		data, err := os.ReadFile(hopsFile)
		if err != nil {
			t.Fatal(err)
		}
		var hops map[string]string
		if err := json.Unmarshal(data, &hops); err != nil || !maps.Equal(hops, wantHops) {
			t.Fatalf("sidecar = %s: %v", data, err)
		}
	}
	checkAbsent := func() {
		t.Helper()
		if _, err := os.Stat(hopsFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected hop metadata to be absent: %v", err)
		}
	}

	lookup(mgr, false, 1)
	checkHops()
	mgr = NewManager(dir, time.Hour)
	lookup(mgr, true, 1)
	lookup(mgr, true, 1)
	lookup(mgr, true, 1)
	checkHops()

	if err := os.WriteFile(hopsFile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr = NewManager(dir, time.Hour)
	lookup(mgr, false, 2)
	checkHops()

	if err := mgr.DeleteCacheEntry(key); err != nil {
		t.Fatal(err)
	}
	checkAbsent()
	lookup(mgr, false, 3)
	checkHops()
	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	checkAbsent()
	lookup(mgr, false, 4)
	if err := os.Remove(filepath.Join(dir, key)); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	checkAbsent()

	lookup(mgr, false, 5)
	spec.ForceRefresh = true
	spec.NativeHops = nil
	lookup(mgr, false, 6)
	checkAbsent()
}

func TestRound38XMLTVHopValidationPreservesConcurrentReplacement(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, round35Guide)
	}))
	defer server.Close()

	mgr := NewManager(t.TempDir(), time.Hour)
	ch := model.Channel{model.KeyTvgID: "demo-a"}
	const hop = "http://demo-a.test/demo-a.xml"
	const proxyA = "http://127.0.0.1:8080"
	const proxyB = "http://127.0.0.1:8081"
	spec := SourceSpec{
		URL: server.URL + "/demo-a.xml", TransportKey: "demo-a",
		NativeHops: func() map[string]string { return map[string]string{hop: proxyA} },
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lookup := func(s SourceSpec) LookupResult {
		return mgr.Lookup(ctx, server.Client(), ch, []SourceSpec{s}, time.Now())
	}
	assertLookup := func(r LookupResult, cached bool) {
		t.Helper()
		if len(r.Programs) != 1 || len(r.Attempts) != 1 ||
			!r.Attempts[0].Success || r.Attempts[0].FromCache != cached {
			t.Fatalf("lookup = %+v, want cache=%t", r, cached)
		}
	}
	assertLookup(lookup(spec), false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	waiting := spec
	waiting.ValidateHops = func(hops map[string]string) bool {
		if hops[hop] == proxyA {
			close(started)
			<-release
		}
		return hops[hop] == proxyB
	}
	stale := make(chan LookupResult, 1)
	go func() { stale <- lookup(waiting) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("cache hit did not call the validator")
	}

	replacement := spec
	replacement.ForceRefresh = true
	replacement.NativeHops = func() map[string]string { return map[string]string{hop: proxyB} }
	fresh := make(chan LookupResult, 1)
	go func() { fresh <- lookup(replacement) }()
	select {
	case result := <-fresh:
		assertLookup(result, false)
	case <-ctx.Done():
		t.Fatal("cache validation held the manager lock")
	}
	unblock()
	select {
	case result := <-stale:
		assertLookup(result, true)
	case <-ctx.Done():
		t.Fatal("lookup did not complete after validation")
	}
	if hits.Load() != 2 {
		t.Fatalf("stale validator triggered another download: %d requests", hits.Load())
	}
}
