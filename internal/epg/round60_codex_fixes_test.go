package epg

// Round60: DIYP cache entries are bound to their transport route and validated
// like XMLTV entries, the EPG disk cache counts sidecars toward its hard byte
// budget, and HasFreshCache answers from exact cache keys.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func round60DIYPServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"fetch-%d"}]}`,
			r.URL.Query().Get("date"), n)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func round60FetchDIYP(t *testing.T, mgr *Manager, client *http.Client, spec SourceSpec, date time.Time) string {
	t.Helper()
	programs, err := mgr.fetchDIYPForDate(t.Context(), client, spec, "CCTV-1", date)
	if err != nil || len(programs) != 1 {
		t.Fatalf("fetchDIYPForDate = %+v, %v", programs, err)
	}
	return programs[0].Title
}

func TestRound60DIYPKeyIncludesTransportRoute(t *testing.T) {
	base := SourceSpec{
		URL:          "http://example.test/epg",
		Headers:      map[string]string{"Authorization": "Bearer token"},
		TransportKey: "sysproxy:v3:abc",
	}
	same := base
	same.TransportKey = "  sysproxy:v3:abc  "
	key := diypCacheKey(base, "CCTV-1", "2026-01-02")
	if got := diypCacheKey(same, "CCTV-1", "2026-01-02"); got != key {
		t.Fatal("whitespace around TransportKey changed the DIYP cache key")
	}
	switched := base
	switched.TransportKey = "direct"
	if diypCacheKey(switched, "CCTV-1", "2026-01-02") == key {
		t.Fatal("switching proxy routes reused the DIYP cache key")
	}
	if diypSpecKey(switched) == diypSpecKey(base) {
		t.Fatal("switching proxy routes reused the DIYP spec key")
	}
	credentials := base
	credentials.Headers = map[string]string{"Authorization": "Bearer other"}
	if diypCacheKey(credentials, "CCTV-1", "2026-01-02") == key || diypSpecKey(credentials) == diypSpecKey(base) {
		t.Fatal("different credentials reused the DIYP cache key")
	}
}

func TestRound60DIYPCacheRequiresValidTransport(t *testing.T) {
	t.Run("transport key separates routes", func(t *testing.T) {
		srv, hits := round60DIYPServer(t)
		mgr := NewManager("", time.Hour)
		date := time.Now()
		spec := SourceSpec{URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct"}
		if title := round60FetchDIYP(t, mgr, srv.Client(), spec, date); title != "fetch-1" {
			t.Fatalf("first fetch = %q", title)
		}
		if title := round60FetchDIYP(t, mgr, srv.Client(), spec, date); title != "fetch-1" {
			t.Fatalf("cached fetch = %q", title)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("same route fetched %d times, want 1", got)
		}
		switched := spec
		switched.TransportKey = "proxy:http://127.0.0.1:8920"
		if title := round60FetchDIYP(t, mgr, srv.Client(), switched, date); title != "fetch-2" {
			t.Fatalf("switched route fetch = %q, want a network fetch", title)
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("switched route served another route's cache (%d fetches)", got)
		}
	})

	t.Run("cache valid gates reads and writes", func(t *testing.T) {
		srv, hits := round60DIYPServer(t)
		mgr := NewManager("", time.Hour)
		date := time.Now()
		spec := SourceSpec{
			URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct",
			CacheValid: func() bool { return false },
		}
		round60FetchDIYP(t, mgr, srv.Client(), spec, date)
		round60FetchDIYP(t, mgr, srv.Client(), spec, date)
		if got := hits.Load(); got != 2 {
			t.Fatalf("invalid route served a cached schedule (%d fetches)", got)
		}
		valid := spec
		valid.CacheValid = nil
		if title := round60FetchDIYP(t, mgr, srv.Client(), valid, date); title != "fetch-3" {
			t.Fatalf("valid route fetch = %q, want a refetch: invalid results must not be cached", title)
		}
	})

	t.Run("validate hops", func(t *testing.T) {
		srv, hits := round60DIYPServer(t)
		mgr := NewManager("", time.Hour)
		date := time.Now()
		hops := map[string]string{"http://diyp.example/epg": "route-a"}
		spec := SourceSpec{
			URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "hops",
			NativeHops: func() map[string]string { return hops },
		}
		accept := spec
		accept.ValidateHops = func(observed map[string]string) bool {
			return observed["http://diyp.example/epg"] == "route-a"
		}
		reject := spec
		reject.ValidateHops = func(map[string]string) bool { return false }

		if title := round60FetchDIYP(t, mgr, srv.Client(), spec, date); title != "fetch-1" {
			t.Fatalf("first fetch = %q", title)
		}
		if title := round60FetchDIYP(t, mgr, srv.Client(), accept, date); title != "fetch-1" {
			t.Fatalf("accepted hops fetch = %q, want the cached schedule", title)
		}
		if title := round60FetchDIYP(t, mgr, srv.Client(), reject, date); title != "fetch-2" {
			t.Fatalf("rejected hops fetch = %q, want a network fetch", title)
		}
		if title := round60FetchDIYP(t, mgr, srv.Client(), accept, date); title != "fetch-2" {
			t.Fatalf("accepted hops fetch = %q, want the refetched schedule", title)
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("hops validation fetches = %d, want 2", got)
		}
	})
}

func TestRound60HasFreshCacheXMLTV(t *testing.T) {
	const guide = `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="c1"><display-name>CCTV-1</display-name></channel>
  <programme start="20260102100000 +0000" stop="20260102110000 +0000" channel="c1"><title>Show</title></programme>
</tv>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, guide)
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	hops := map[string]string{"http://guide.test/epg.xml": "route-a"}
	spec := SourceSpec{
		URL: srv.URL + "/epg.xml", TransportKey: "direct",
		NativeHops: func() map[string]string { return hops },
	}
	now := time.Now()
	ch := model.Channel{model.KeyName: "CCTV-1"}

	if mgr.HasFreshCache([]SourceSpec{spec}, now, time.Hour) {
		t.Fatal("cold manager reported a fresh cache")
	}
	if res := mgr.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now); !res.Attempts[0].Success {
		t.Fatalf("lookup failed: %+v", res.Attempts[0])
	}

	accept := spec
	accept.ValidateHops = func(observed map[string]string) bool {
		return observed["http://guide.test/epg.xml"] == "route-a"
	}
	reject := spec
	reject.ValidateHops = func(map[string]string) bool { return false }
	invalid := spec
	invalid.CacheValid = func() bool { return false }

	if !mgr.HasFreshCache([]SourceSpec{accept}, now, time.Hour) {
		t.Fatal("fresh in-memory guide was not reported")
	}
	if mgr.HasFreshCache([]SourceSpec{reject}, now, time.Hour) {
		t.Fatal("guide with rejected hops was reported fresh in memory")
	}
	if mgr.HasFreshCache([]SourceSpec{invalid}, now, time.Hour) {
		t.Fatal("guide with an invalid transport was reported fresh")
	}
	if mgr.HasFreshCache([]SourceSpec{accept}, now, 0) {
		t.Fatal("a nonpositive maxAge reported a fresh cache")
	}
	if mgr.HasFreshCache([]SourceSpec{{URL: srv.URL + "/epg.xml", ClientErr: fmt.Errorf("no transport")}}, now, time.Hour) {
		t.Fatal("a failed transport spec reported a fresh cache")
	}

	// A second manager over the same directory only sees the disk entry.
	diskMgr := NewManager(dir, time.Hour)
	if !diskMgr.HasFreshCache([]SourceSpec{accept}, now, time.Hour) {
		t.Fatal("fresh on-disk guide was not reported")
	}
	if diskMgr.HasFreshCache([]SourceSpec{reject}, now, time.Hour) {
		t.Fatal("on-disk guide with rejected hops was reported fresh")
	}

	// The maxAge window applies to the on-disk modification time.
	path := filepath.Join(dir, guideCacheKey(spec))
	old := now.Add(-10 * time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if diskMgr.HasFreshCache([]SourceSpec{accept}, now, 5*time.Minute) {
		t.Fatal("guide older than maxAge was reported fresh")
	}
	if !diskMgr.HasFreshCache([]SourceSpec{accept}, now, 20*time.Minute) {
		t.Fatal("guide within maxAge was not reported fresh")
	}
}

func TestRound60HasFreshCacheDIYP(t *testing.T) {
	srv, _ := round60DIYPServer(t)
	mgr := NewManager("", time.Hour)
	now := time.Now()
	hops := map[string]string{"http://diyp.example/epg": "route-a"}
	spec := SourceSpec{
		URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct",
		NativeHops: func() map[string]string { return hops },
	}
	if mgr.HasFreshCache([]SourceSpec{spec}, now, time.Hour) {
		t.Fatal("cold DIYP cache reported fresh")
	}
	ch := model.Channel{model.KeyName: "CCTV-1"}
	if res := mgr.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now); !res.Attempts[0].Success {
		t.Fatalf("DIYP lookup failed: %+v", res.Attempts[0])
	}
	if !mgr.HasFreshCache([]SourceSpec{spec}, now, time.Hour) {
		t.Fatal("fresh DIYP schedule was not reported")
	}
	extensionless := spec
	extensionless.Kind = ""
	if !mgr.HasFreshCache([]SourceSpec{extensionless}, now, time.Hour) {
		t.Fatal("extensionless source did not consider its DIYP schedule")
	}

	// Age the entry past a short maxAge while keeping it inside today's TTL;
	// advancing past the TTL must drop it as well.
	mgr.mu.Lock()
	for _, entry := range mgr.diyp {
		entry.fetchedAt = now.Add(-10 * time.Minute)
	}
	mgr.mu.Unlock()
	if mgr.HasFreshCache([]SourceSpec{spec}, now, 5*time.Minute) {
		t.Fatal("DIYP schedule older than maxAge was reported fresh")
	}
	if !mgr.HasFreshCache([]SourceSpec{spec}, now, 15*time.Minute) {
		t.Fatal("DIYP schedule within maxAge was not reported fresh")
	}

	switched := spec
	switched.TransportKey = "proxy:http://127.0.0.1:8920"
	if mgr.HasFreshCache([]SourceSpec{switched}, now, 15*time.Minute) {
		t.Fatal("another proxy route's DIYP schedule was reported fresh")
	}
	invalid := spec
	invalid.CacheValid = func() bool { return false }
	if mgr.HasFreshCache([]SourceSpec{invalid}, now, 15*time.Minute) {
		t.Fatal("DIYP schedule with an invalid transport was reported fresh")
	}
	reject := spec
	reject.ValidateHops = func(map[string]string) bool { return false }
	if mgr.HasFreshCache([]SourceSpec{reject}, now, 15*time.Minute) {
		t.Fatal("DIYP schedule with rejected hops was reported fresh")
	}
}

func TestRound60DiskBudgetIncludesIncomingSidecars(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	mgr.maxDiskAge = 0
	mgr.maxDiskBytes = 300

	// The 250-byte guide fits alone, but its hop sidecar pushes the whole entry
	// over the budget, so it stays in memory only.
	oversized := round59CacheKey("incoming-sidecar")
	pending := round59PendingGuide(t, dir, 250)
	mgr.commitDiskLocked(oversized, pending, "", map[string]string{"hop": strings.Repeat("x", 64)})
	if !round59Missing(t, pending) {
		t.Fatal("over-budget entry kept its temp file")
	}
	for _, path := range []string{filepath.Join(dir, oversized), filepath.Join(dir, oversized+hopsSuffix)} {
		if !round59Missing(t, path) {
			t.Fatalf("over-budget entry published %q", path)
		}
	}
	if total := round59CacheDirBytes(t, dir); total != 0 {
		t.Fatalf("disk cache holds %d bytes after rejecting the only entry, want 0", total)
	}

	// Trimming counts existing entries' sidecars: each 100-byte guide plus its
	// 29-byte URL sidecar exceeds half of the 200-byte budget together, so the
	// second commit evicts the first. A sidecar with an unknown extension counts
	// too and is removed along with its guide.
	mgr.maxDiskBytes = 200
	first := round59CacheKey("first")
	mgr.commitDiskLocked(first, round59PendingGuide(t, dir, 100), "http://example.test/first.xml", nil)
	metaPath := filepath.Join(dir, first+".meta")
	if err := os.WriteFile(metaPath, []byte(strings.Repeat("m", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	second := round59CacheKey("second")
	mgr.commitDiskLocked(second, round59PendingGuide(t, dir, 100), "http://example.test/second.xml", nil)
	if !round59Missing(t, filepath.Join(dir, first)) {
		t.Fatal("older entry survived despite its sidecar bytes")
	}
	if !round59Missing(t, filepath.Join(dir, first+urlSuffix)) {
		t.Fatal("older entry's URL sidecar survived eviction")
	}
	if !round59Missing(t, metaPath) {
		t.Fatal("older entry's unknown-extension sidecar survived eviction")
	}
	if round59Missing(t, filepath.Join(dir, second)) {
		t.Fatal("new entry was evicted")
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes, over the %d-byte budget", total, mgr.maxDiskBytes)
	}

	// An over-budget arrival never pushes the cache over budget and leaves
	// unrelated entries that still fit untouched.
	huge := round59CacheKey("huge")
	hugePending := round59PendingGuide(t, dir, 4096)
	mgr.commitDiskLocked(huge, hugePending, "", nil)
	if !round59Missing(t, filepath.Join(dir, huge)) || !round59Missing(t, hugePending) {
		t.Fatal("over-budget arrival was published")
	}
	if round59Missing(t, filepath.Join(dir, second)) {
		t.Fatal("rejecting an over-budget arrival evicted a fitting entry")
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes, over the %d-byte budget", total, mgr.maxDiskBytes)
	}

	// Clearing the cache reclaims sidecars whose guide is already gone, even
	// when the sidecar uses an extension the cache does not write itself.
	orphan := filepath.Join(dir, round59CacheKey("orphan")+".meta")
	if err := os.WriteFile(orphan, []byte("m"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	if !round59Missing(t, orphan) {
		t.Fatal("ClearCache left an orphan sidecar behind")
	}
}
