package epg

// Round56 EPG disk-cache hardening tests: cache-key containment, corrupt-entry
// recovery, crash-safe commits, scratch-file reclamation, and cache listing
// consistency under concurrency.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func round56Guide(title string) string {
	return `<tv><channel id="c1"><display-name>C1</display-name></channel>
<programme start="20261128120000 +0000" stop="20261128130000 +0000" channel="c1"><title>` + title + `</title></programme></tv>`
}

func round56Server(t *testing.T, title func(n int32) string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, round56Guide(title(hits.Add(1))))
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func round56CacheLookup(t *testing.T, mgr *Manager, client *http.Client, spec SourceSpec) LookupResult {
	t.Helper()
	ch := model.Channel{model.KeyTvgID: "c1"}
	return mgr.Lookup(t.Context(), client, ch, []SourceSpec{spec}, time.Now())
}

func TestRound56CacheKeysCannotEscapeCacheDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(root, "sentinel.xmltv")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	valid := guideCacheKey(SourceSpec{URL: "https://epg.example.test/guide.xml"})
	if !isValidGuideCacheName(valid) {
		t.Fatalf("generated key %q is not a valid cache name", valid)
	}
	if want := len(cachePrefix) + 2*sha256.Size + len(cacheSuffix); len(valid) != want {
		t.Fatalf("key length = %d, want %d", len(valid), want)
	}
	hexKey := strings.TrimSuffix(strings.TrimPrefix(valid, cachePrefix), cacheSuffix)

	hostile := []string{
		"",
		".",
		"..",
		"../" + valid,
		filepath.Join("..", valid),
		filepath.Join(dir, valid),
		valid[:len(valid)-1],
		valid + "x",
		"epg-" + strings.Repeat("g", 64) + cacheSuffix,
		"epg-" + hexKey[:62] + cacheSuffix,
		"epg-" + hexKey + "0" + cacheSuffix,
		"epg-" + hexKey + "/../" + valid,
		"EPG-" + strings.ToUpper(hexKey) + strings.ToUpper(cacheSuffix),
	}
	mgr := NewManager(dir, time.Hour)
	for _, name := range hostile {
		if err := mgr.DeleteCacheEntry(name); err == nil {
			t.Fatalf("DeleteCacheEntry(%q) accepted a name that can escape the cache dir", name)
		}
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("sentinel outside the cache dir changed: %q, %v", data, err)
	}

	// A valid key only ever touches its own entry and sidecars.
	unrelated := filepath.Join(dir, "unrelated.xml")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, valid), filepath.Join(dir, valid+urlSuffix), filepath.Join(dir, valid+hopsSuffix)} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.DeleteCacheEntry(valid); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, valid), filepath.Join(dir, valid+urlSuffix), filepath.Join(dir, valid+hopsSuffix)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s survived deletion: %v", filepath.Base(path), err)
		}
	}
	if data, err := os.ReadFile(unrelated); err != nil || string(data) != "keep" {
		t.Fatalf("unrelated cache-dir file changed: %q, %v", data, err)
	}
	// Deleting a missing entry is idempotent.
	if err := mgr.DeleteCacheEntry(valid); err != nil {
		t.Fatalf("repeated delete: %v", err)
	}
}

func TestRound56DiskCacheRejectsSymlinksAndOversizedEntries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs extra privileges on Windows")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.xml")
	if err := os.WriteFile(outside, []byte(round56Guide("Outside")), 0o600); err != nil {
		t.Fatal(err)
	}
	server, hits := round56Server(t, func(int32) string { return "Network" })
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	key := guideCacheKey(spec)
	dst := filepath.Join(dir, key)
	if err := os.Symlink(outside, dst); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(dir, time.Hour)
	if entries := mgr.ListCacheEntries(); len(entries) != 0 {
		t.Fatalf("symlinked cache slot was listed: %+v", entries)
	}
	if files, _ := mgr.CacheStats(); files != 0 {
		t.Fatalf("symlinked cache slot was counted: %d files", files)
	}
	result := round56CacheLookup(t, mgr, server.Client(), spec)
	if len(result.Programs) != 1 || result.Programs[0].Title != "Network" ||
		!result.Attempts[0].Success || result.Attempts[0].FromCache || hits.Load() != 1 {
		t.Fatalf("lookup through symlinked cache = %+v, hits = %d", result, hits.Load())
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != round56Guide("Outside") {
		t.Fatalf("symlink target was modified: %q, %v", data, err)
	}
	info, err := os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("cache slot was not replaced by a regular file: %v, %v", info, err)
	}

	// An entry over the size limit is ignored instead of parsed.
	if err := os.Truncate(dst, maxGuideBytes+1); err != nil {
		t.Fatal(err)
	}
	oversized := NewManager(dir, time.Hour)
	result = round56CacheLookup(t, oversized, server.Client(), spec)
	if len(result.Programs) != 1 || result.Programs[0].Title != "Network" || result.Attempts[0].FromCache || hits.Load() != 2 {
		t.Fatalf("lookup through oversized cache = %+v, hits = %d", result, hits.Load())
	}
	if info, err := os.Stat(dst); err != nil || info.Size() > maxGuideBytes {
		t.Fatalf("oversized entry was not replaced: %v, %v", info, err)
	}
}

func TestRound56CorruptCacheEntriesAreReplaced(t *testing.T) {
	dir := t.TempDir()
	server, hits := round56Server(t, func(n int32) string { return fmt.Sprintf("Guide %d", n) })
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	key := guideCacheKey(spec)
	dst := filepath.Join(dir, key)
	hopsPath := dst + hopsSuffix

	// A truncated XMLTV file must be repaired, not served.
	if err := os.WriteFile(dst, []byte(`<tv><channel id="c1">`), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(dir, time.Hour)
	result := round56CacheLookup(t, mgr, server.Client(), spec)
	if !result.Attempts[0].Success || result.Attempts[0].FromCache ||
		len(result.Programs) != 1 || result.Programs[0].Title != "Guide 1" || hits.Load() != 1 {
		t.Fatalf("lookup over corrupt cache = %+v, hits = %d", result, hits.Load())
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != round56Guide("Guide 1") {
		t.Fatalf("corrupt cache file was not replaced: %q, %v", data, err)
	}
	if result = round56CacheLookup(t, mgr, server.Client(), spec); !result.Attempts[0].FromCache || hits.Load() != 1 {
		t.Fatalf("repaired entry was not served from cache: %+v, hits = %d", result, hits.Load())
	}

	// Unreadable hop metadata invalidates an otherwise valid guide.
	if err := os.WriteFile(hopsPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted := NewManager(dir, time.Hour)
	result = round56CacheLookup(t, restarted, server.Client(), spec)
	if !result.Attempts[0].Success || result.Attempts[0].FromCache ||
		len(result.Programs) != 1 || result.Programs[0].Title != "Guide 2" || hits.Load() != 2 {
		t.Fatalf("lookup over corrupt hop metadata = %+v, hits = %d", result, hits.Load())
	}
	if _, err := os.Stat(hopsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt hop metadata survived the repair commit: %v", err)
	}
	var hops map[string]string
	if data, err := os.ReadFile(hopsPath); err == nil && json.Unmarshal(data, &hops) == nil && len(hops) > 0 {
		t.Fatalf("repaired entry kept stale hop metadata: %v", hops)
	}
	if result = round56CacheLookup(t, restarted, server.Client(), spec); !result.Attempts[0].FromCache || hits.Load() != 2 {
		t.Fatalf("repaired guide was not served from cache: %+v, hits = %d", result, hits.Load())
	}
}

func TestRound56FailedCommitPreservesPreviousCacheEntry(t *testing.T) {
	dir := t.TempDir()
	server, hits := round56Server(t, func(n int32) string { return fmt.Sprintf("Guide %d", n) })
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	key := guideCacheKey(spec)
	dst := filepath.Join(dir, key)
	ch := model.Channel{model.KeyTvgID: "c1"}

	first := NewManager(dir, time.Hour)
	if result := first.Lookup(t.Context(), server.Client(), ch, []SourceSpec{spec}, time.Now()); !result.Attempts[0].Success {
		t.Fatalf("initial lookup failed: %+v", result)
	}
	cached, err := os.ReadFile(dst)
	if err != nil || string(cached) != round56Guide("Guide 1") {
		t.Fatalf("initial cache content = %q, %v", cached, err)
	}

	// Block the hop sidecar path with a non-empty directory so publishing the
	// replacement's hop metadata fails after the download succeeded.
	hopsPath := dst + hopsSuffix
	if err := os.MkdirAll(filepath.Join(hopsPath, "blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	next := spec
	next.NativeHops = func() map[string]string {
		return map[string]string{"http://hop.test/guide.xml": "http://proxy.test:8080"}
	}
	// A fresh manager has no memory entry, and the tiny TTL makes the cached
	// file stale, so the replacement is downloaded and committed.
	restarted := NewManager(dir, time.Nanosecond)
	result := restarted.Lookup(t.Context(), server.Client(), ch, []SourceSpec{next}, time.Now())
	if !result.Attempts[0].Success || result.Attempts[0].FromCache ||
		len(result.Programs) != 1 || result.Programs[0].Title != "Guide 2" || hits.Load() != 2 {
		t.Fatalf("replacement lookup = %+v, hits = %d", result, hits.Load())
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("failed commit discarded the previous cache entry: %v", err)
	}
	kept, err := os.ReadFile(dst)
	if err != nil || string(kept) != string(cached) {
		t.Fatalf("previous cache entry changed after a failed commit: %q, %v", kept, err)
	}
	if data, err := os.ReadFile(dst + urlSuffix); err != nil || string(data) != spec.URL {
		t.Fatalf("source URL sidecar lost after a failed commit: %q, %v", data, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), cacheTempPrefix) {
			t.Fatalf("failed commit leaked scratch file %q", entry.Name())
		}
	}
}

func TestRound56FailedGuideRenameRollsBackHopsAndPreservesEntry(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "http://epg.test/guide.xml"}
	key := guideCacheKey(spec)
	dst := filepath.Join(dir, key)
	hopsPath := dst + hopsSuffix

	// 1. Seed an existing guide paired with Proxy A hops.
	oldGuide := round56Guide("Proxy A Guide")
	if err := os.WriteFile(dst, []byte(oldGuide), 0o600); err != nil {
		t.Fatal(err)
	}
	oldHops := map[string]string{"http://epg.test/guide.xml": "http://proxy-a.test:8080"}
	oldHopsRaw, err := json.Marshal(oldHops)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hopsPath, oldHopsRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Attempt commit with Proxy B hops where the guide temp file is missing
	// so hopsPath gets replaced first and replaceFile(pending, dst) fails.
	missingPending := filepath.Join(dir, cacheTempPrefix+"missing")
	newHops := map[string]string{"http://epg.test/guide.xml": "http://proxy-b.test:8080"}
	mgr.mu.Lock()
	mgr.commitDiskLocked(key, missingPending, spec.URL, newHops)
	mgr.mu.Unlock()

	// Both the original guide AND its original Proxy A hops must remain intact.
	gotGuide, err := os.ReadFile(dst)
	if err != nil || string(gotGuide) != oldGuide {
		t.Fatalf("guide changed after failed guide rename: %q err=%v", gotGuide, err)
	}
	gotHopsRaw, err := os.ReadFile(hopsPath)
	if err != nil {
		t.Fatalf("previous hops sidecar lost after failed guide rename: %v", err)
	}
	var gotHops map[string]string
	if err := json.Unmarshal(gotHopsRaw, &gotHops); err != nil || gotHops["http://epg.test/guide.xml"] != "http://proxy-a.test:8080" {
		t.Fatalf("hops sidecar desynced after failed guide rename: %+v err=%v", gotHops, err)
	}

	// 3. When no previous hops existed, a failed guide rename must remove the
	// newly staged hops sidecar rather than leaving an orphan paired with the old guide.
	if err := os.Remove(hopsPath); err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	mgr.commitDiskLocked(key, missingPending, spec.URL, newHops)
	mgr.mu.Unlock()
	if _, err := os.Stat(hopsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned hops sidecar survived failed guide rename: %v", err)
	}
	if gotGuide, err := os.ReadFile(dst); err != nil || string(gotGuide) != oldGuide {
		t.Fatalf("guide damaged on second failed rename: %q err=%v", gotGuide, err)
	}
}

func TestRound56ClearCacheReclaimsInterruptedDownloads(t *testing.T) {
	dir := t.TempDir()
	unrelated := filepath.Join(dir, "other-cache.xml")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, _ := round56Server(t, func(int32) string { return "Guide" })
	mgr := NewManager(dir, time.Hour)
	if result := round56CacheLookup(t, mgr, server.Client(), SourceSpec{URL: server.URL + "/guide.xml"}); !result.Attempts[0].Success {
		t.Fatalf("lookup failed: %+v", result)
	}

	// Scratch files from an interrupted download, plus orphaned sidecars for a
	// key that has no guide file.
	orphanKey := guideCacheKey(SourceSpec{URL: "https://orphan.example.test/guide.xml"})
	scratch := []string{
		filepath.Join(dir, cacheTempPrefix+"123456"),
		filepath.Join(dir, cacheTempPrefix+"789abc"+hopsSuffix),
		filepath.Join(dir, orphanKey+urlSuffix),
		filepath.Join(dir, orphanKey+hopsSuffix),
	}
	for _, path := range scratch {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries := mgr.ListCacheEntries()
	if len(entries) != 1 || entries[0].SourceURL != server.URL+"/guide.xml" {
		t.Fatalf("scratch files leaked into the cache listing: %+v", entries)
	}
	if files, bytes := mgr.CacheStats(); files != 1 || bytes != int64(len(round56Guide("Guide"))) {
		t.Fatalf("scratch files leaked into cache stats: %d files, %d bytes", files, bytes)
	}

	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	for _, path := range scratch {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scratch file %q survived ClearCache: %v", filepath.Base(path), err)
		}
	}
	if data, err := os.ReadFile(unrelated); err != nil || string(data) != "keep" {
		t.Fatalf("unrelated cache-dir file changed: %q, %v", data, err)
	}
	if files, bytes := mgr.CacheStats(); files != 0 || bytes != 0 {
		t.Fatalf("cache stats after clear = %d files, %d bytes", files, bytes)
	}
	if entries := mgr.ListCacheEntries(); len(entries) != 0 {
		t.Fatalf("cache listing after clear = %+v", entries)
	}
}

func TestRound56DeleteCacheEntryDoesNotAbortInFlightLookup(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, round56Guide("In flight"))
	}))
	defer server.Close()

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	key := guideCacheKey(spec)
	ch := model.Channel{model.KeyTvgID: "c1"}
	result := make(chan LookupResult, 1)
	go func() { result <- mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{spec}, time.Now()) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not reach the server")
	}
	if err := mgr.DeleteCacheEntry(key); err != nil {
		t.Fatalf("DeleteCacheEntry: %v", err)
	}
	unblock()
	select {
	case got := <-result:
		if !got.Attempts[0].Success || len(got.Programs) != 1 || got.Programs[0].Title != "In flight" {
			t.Fatalf("deleting a cache entry aborted the in-flight lookup: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight lookup did not finish")
	}
	if entries := mgr.ListCacheEntries(); len(entries) != 0 {
		t.Fatalf("deleted entry was resurrected: %+v", entries)
	}
	if files, bytes := mgr.CacheStats(); files != 0 || bytes != 0 {
		t.Fatalf("deleted entry was recomitted: %d files, %d bytes", files, bytes)
	}
	if _, err := os.Stat(filepath.Join(dir, key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted cache file was rewritten: %v", err)
	}
	got := round56CacheLookup(t, mgr, server.Client(), spec)
	if !got.Attempts[0].Success || got.Attempts[0].FromCache || got.Programs[0].Title != "In flight" || hits.Load() != 2 {
		t.Fatalf("lookup after deletion = %+v, hits = %d", got, hits.Load())
	}
}

func TestRound56ForceRefreshDoesNotAbortConcurrentLookup(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, round56Guide("Original"))
			return
		}
		_, _ = io.WriteString(w, round56Guide("Refreshed"))
	}))
	defer server.Close()

	mgr := NewManager(t.TempDir(), time.Hour)
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	ch := model.Channel{model.KeyTvgID: "c1"}
	first := make(chan LookupResult, 1)
	go func() { first <- mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{spec}, time.Now()) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("initial lookup did not reach the server")
	}

	forced := spec
	forced.ForceRefresh = true
	refreshed := mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{forced}, time.Now())
	if !refreshed.Attempts[0].Success || refreshed.Attempts[0].FromCache ||
		len(refreshed.Programs) != 1 || refreshed.Programs[0].Title != "Refreshed" {
		t.Fatalf("forced lookup = %+v", refreshed)
	}
	unblock()
	select {
	case got := <-first:
		if !got.Attempts[0].Success || len(got.Programs) != 1 || got.Programs[0].Title != "Original" {
			t.Fatalf("force refresh aborted the concurrent lookup: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent lookup did not finish")
	}
	if hits.Load() != 2 {
		t.Fatalf("HTTP requests = %d, want 2", hits.Load())
	}
	// Only the replacement may be cached.
	got := round56CacheLookup(t, mgr, server.Client(), spec)
	if !got.Attempts[0].FromCache || len(got.Programs) != 1 || got.Programs[0].Title != "Refreshed" || hits.Load() != 2 {
		t.Fatalf("lookup after refresh = %+v, hits = %d", got, hits.Load())
	}
}

func TestRound56DiskCacheHonorsTTLUpdates(t *testing.T) {
	dir := t.TempDir()
	server, hits := round56Server(t, func(n int32) string { return fmt.Sprintf("Guide %d", n) })
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	key := guideCacheKey(spec)
	mgr := NewManager(dir, time.Hour)

	result := round56CacheLookup(t, mgr, server.Client(), spec)
	if result.Attempts[0].FromCache || result.Programs[0].Title != "Guide 1" || hits.Load() != 1 {
		t.Fatalf("first lookup = %+v, hits = %d", result, hits.Load())
	}
	if result = round56CacheLookup(t, mgr, server.Client(), spec); !result.Attempts[0].FromCache || hits.Load() != 1 {
		t.Fatalf("second lookup = %+v, hits = %d", result, hits.Load())
	}

	// Shrinking the TTL expires both the memory and disk entries.
	mgr.SetTTL(time.Nanosecond)
	result = round56CacheLookup(t, mgr, server.Client(), spec)
	if result.Attempts[0].FromCache || result.Programs[0].Title != "Guide 2" || hits.Load() != 2 {
		t.Fatalf("lookup after TTL shrink = %+v, hits = %d", result, hits.Load())
	}
	mgr.SetTTL(time.Hour)
	if result = round56CacheLookup(t, mgr, server.Client(), spec); !result.Attempts[0].FromCache ||
		result.Programs[0].Title != "Guide 2" || hits.Load() != 2 {
		t.Fatalf("lookup after TTL restore = %+v, hits = %d", result, hits.Load())
	}

	// The stale copy was replaced rather than kept.
	if data, err := os.ReadFile(filepath.Join(dir, key)); err != nil || !strings.Contains(string(data), "Guide 2") {
		t.Fatalf("stale cache content = %q, %v", data, err)
	}
	restarted := NewManager(dir, time.Hour)
	if result = round56CacheLookup(t, restarted, server.Client(), spec); !result.Attempts[0].FromCache ||
		result.Programs[0].Title != "Guide 2" || hits.Load() != 2 {
		t.Fatalf("lookup from restarted manager = %+v, hits = %d", result, hits.Load())
	}
}

func TestRound56CacheListingMatchesStats(t *testing.T) {
	dir := t.TempDir()
	server, _ := round56Server(t, func(int32) string { return "Guide" })
	mgr := NewManager(dir, time.Hour)
	urls := []string{server.URL + "/a.xml", server.URL + "/b.xml"}
	for _, url := range urls {
		if result := round56CacheLookup(t, mgr, server.Client(), SourceSpec{URL: url}); !result.Attempts[0].Success {
			t.Fatalf("lookup %q = %+v", url, result)
		}
	}

	entries := mgr.ListCacheEntries()
	files, bytes := mgr.CacheStats()
	if len(entries) != 2 || files != 2 {
		t.Fatalf("entries = %d, files = %d", len(entries), files)
	}
	var wantBytes int64
	seen := make(map[string]bool)
	for _, entry := range entries {
		if entry.Size <= 0 || entry.UpdatedAt.IsZero() || !isValidGuideCacheName(entry.Key) {
			t.Fatalf("incomplete cache entry: %+v", entry)
		}
		if !strings.HasPrefix(entry.SourceURL, server.URL+"/") {
			t.Fatalf("unexpected source URL: %q", entry.SourceURL)
		}
		seen[entry.SourceURL] = true
		wantBytes += entry.Size
	}
	if len(seen) != 2 || bytes != wantBytes {
		t.Fatalf("cache stats = %d bytes, entries = %d bytes (%v)", bytes, wantBytes, seen)
	}
	if entries[0].UpdatedAt.Before(entries[1].UpdatedAt) {
		t.Fatalf("entries are not sorted newest first: %v", entries)
	}

	if err := mgr.DeleteCacheEntry(entries[0].Key); err != nil {
		t.Fatal(err)
	}
	remaining := mgr.ListCacheEntries()
	if len(remaining) != 1 || remaining[0].Key != entries[1].Key || remaining[0].SourceURL != entries[1].SourceURL {
		t.Fatalf("remaining entries = %+v", remaining)
	}
	if files, bytes = mgr.CacheStats(); files != 1 || bytes != remaining[0].Size {
		t.Fatalf("cache stats after delete = %d files, %d bytes (entry %d)", files, bytes, remaining[0].Size)
	}
	if _, err := os.Stat(filepath.Join(dir, entries[0].Key+urlSuffix)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source URL sidecar survived deletion: %v", err)
	}
}

func TestRound56ConcurrentLookupsKeepCacheConsistent(t *testing.T) {
	dir := t.TempDir()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, round56Guide("Guide "+r.URL.Path))
	}))
	defer server.Close()

	mgr := NewManager(dir, time.Hour)
	ch := model.Channel{model.KeyTvgID: "c1"}
	specs := []SourceSpec{{URL: server.URL + "/a.xml"}, {URL: server.URL + "/b.xml"}}

	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				mgr.ListCacheEntries()
				mgr.CacheStats()
				mgr.SetTTL(time.Hour)
				runtime.Gosched()
			}
		})
	}
	var lookups sync.WaitGroup
	start := make(chan struct{})
	for i := range 24 {
		lookups.Go(func() {
			<-start
			spec := specs[i%len(specs)]
			got := mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{spec}, time.Now())
			want := "Guide " + strings.TrimPrefix(spec.URL, server.URL)
			if len(got.Programs) != 1 || !got.Attempts[0].Success || got.Programs[0].Title != want {
				t.Errorf("lookup %q failed: %+v", spec.URL, got)
			}
		})
	}
	close(start)
	lookups.Wait()
	close(done)
	readers.Wait()

	if got := requests.Load(); got != 2 {
		t.Fatalf("HTTP requests = %d, want one per source", got)
	}
	entries := mgr.ListCacheEntries()
	files, bytes := mgr.CacheStats()
	if len(entries) != 2 || files != 2 || bytes <= 0 {
		t.Fatalf("final state: entries = %+v, files = %d, bytes = %d", entries, files, bytes)
	}
	for _, entry := range entries {
		if entry.Size <= 0 || !strings.HasPrefix(entry.SourceURL, server.URL+"/") {
			t.Fatalf("inconsistent entry after concurrent lookups: %+v", entry)
		}
	}
}
