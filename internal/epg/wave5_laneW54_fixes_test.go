package epg

// Wave-5 Lane W5-4 regression tests: calendar export directory creation and
// identity-bound cleanup, lenient XMLTV rescan classification, versioned
// secret-free .hops sidecars, DIYP backfill and cancellation handling, repeated
// DST fall-back clocks, staged-guide mtimes, and stale .epg-* reclamation.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"binggantv/internal/model"
)

// wave5SetTempDir points os.TempDir at dir on every supported platform.
func wave5SetTempDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
		return
	}
	t.Setenv("TMPDIR", dir)
}

// wave5BoundedCacheStats calls CacheStats without letting a regressed lock hold
// the test (or its cleanup) forever. ok is false when the call did not return
// within timeout; the call itself is left running and simply detached.
func wave5BoundedCacheStats(m *Manager, timeout time.Duration) (files int, size int64, ok bool) {
	type stats struct {
		files int
		size  int64
	}
	done := make(chan stats, 1)
	go func() {
		f, b := m.CacheStats()
		done <- stats{files: f, size: b}
	}()
	select {
	case got := <-done:
		return got.files, got.size, true
	case <-time.After(timeout):
		return 0, 0, false
	}
}

// TestWave5CalendarFreshDefaultDirBornPrivate proves a freshly created default
// export directory is owner-only from creation, so there is no post-create
// window in which a chmod or ACL change could hit a substituted path.
func TestWave5CalendarFreshDefaultDirBornPrivate(t *testing.T) {
	tempDir := t.TempDir()
	wave5SetTempDir(t, tempDir)
	shared := filepath.Join(tempDir, defaultCalendarDirName)

	root, err := defaultCalendarExportDir()
	if err != nil {
		t.Fatalf("defaultCalendarExportDir: %v", err)
	}
	defer root.Close()
	if root.Name() != shared {
		t.Fatalf("export root = %q, want the freshly created %q", root.Name(), shared)
	}
	info, err := os.Lstat(shared)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatalf("freshly created path is not a directory: %v", info.Mode())
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("freshly created directory mode = %v, want no group/other bits", info.Mode().Perm())
	}
	if !calendarDirIsPrivate(root, info) {
		t.Fatalf("freshly created directory failed the private check")
	}
}

// TestWave5CalendarReplacedDefaultDirIsNeverDeleted proves cleanup after a
// failed validation never removes a directory another process substituted for
// the freshly created one, and that the export falls back instead.
func TestWave5CalendarReplacedDefaultDirIsNeverDeleted(t *testing.T) {
	tempDir := t.TempDir()
	wave5SetTempDir(t, tempDir)
	shared := filepath.Join(tempDir, defaultCalendarDirName)
	moved := shared + "-moved"

	previous := calendarCreatedHook
	t.Cleanup(func() { calendarCreatedHook = previous })
	calendarCreatedHook = func(dir string) {
		if dir != shared {
			return
		}
		// Simulate another process winning the race after our Mkdir: the
		// created directory is moved away and an unrelated one takes its name.
		if err := os.Rename(shared, moved); err != nil {
			t.Fatalf("move created directory: %v", err)
		}
		if err := os.Mkdir(shared, 0o755); err != nil {
			t.Fatalf("create replacement directory: %v", err)
		}
	}

	root, err := defaultCalendarExportDir()
	if err != nil {
		t.Fatalf("fallback export dir: %v", err)
	}
	defer root.Close()
	if info, err := os.Lstat(shared); err != nil || !info.IsDir() {
		t.Fatalf("replacement directory was removed: %v", err)
	}
	if info, err := os.Lstat(moved); err != nil || !info.IsDir() {
		t.Fatalf("created directory was removed: %v", err)
	}
	if !strings.HasPrefix(root.Name(), shared+"-") {
		t.Fatalf("export root = %q, want a %s-* fallback", root.Name(), shared)
	}
}

// TestWave5LenientRescanClassifiesCallerLimitOverflow proves a feed that
// exceeds a small caller limit is reported as oversized even though the lenient
// rescan cap was never involved, and the strict pass had already failed.
func TestWave5LenientRescanClassifiesCallerLimitOverflow(t *testing.T) {
	const limit = 512 << 10
	feed := wave4LaneJ2MalformedFeed(limit + (1 << 20))
	if int64(len(feed)) <= limit {
		t.Fatalf("test premise: feed is %d bytes, want over the %d-byte limit", len(feed), limit)
	}
	_, err := parseXMLTVSeekable(context.Background(), bytes.NewReader(feed), 0, limit, time.Now())
	if !errors.Is(err, errXMLTVResponseTooLarge) {
		t.Fatalf("malformed feed past the caller limit = %v, want errXMLTVResponseTooLarge", err)
	}
}

// TestWave5HopSidecarPersistsRedactedRoute proves that when a caller opts in to
// canonical-only hop validation, a signed guide URL is reduced to its
// scheme+host+path disk key in the versioned .hops sidecar, the sidecar records
// that components were stripped, and only a caller with the same opt-in may
// serve that route from disk: a default reader's validator may inspect the
// query that is no longer persisted.
func TestWave5HopSidecarPersistsRedactedRoute(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	raw := "https://guide.example.com/epg.xml?username=alice&token=fixture-value&ch=News"
	const route = "https://guide.example.com/epg.xml"
	key := cachePrefix + strings.Repeat("a", 64) + cacheSuffix
	staged := filepath.Join(dir, "wave5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(key, staged, raw, map[string]string{raw: ""}, true)

	data, err := os.ReadFile(filepath.Join(dir, key+hopsSuffix))
	if err != nil {
		t.Fatalf("hop sidecar: %v", err)
	}
	if text := string(data); strings.Contains(text, "alice") || strings.Contains(text, "fixture-value") {
		t.Fatalf("hop sidecar retained signed values: %s", text)
	}
	var sidecar hopsSidecarFile
	if err := json.Unmarshal(data, &sidecar); err != nil {
		t.Fatalf("hop sidecar JSON: %v", err)
	}
	if sidecar.Version != hopsSidecarVersion {
		t.Fatalf("hop sidecar version = %d, want %d", sidecar.Version, hopsSidecarVersion)
	}
	if !sidecar.Stripped {
		t.Fatalf("hop sidecar did not record stripped route components: %+v", sidecar)
	}
	hops := sidecar.Hops
	if len(hops) != 1 {
		t.Fatalf("hop sidecar = %v, want one redacted route %q", hops, route)
	}
	if got, ok := hops[route]; !ok || got != "" {
		t.Fatalf("hop sidecar = %v, want route %q with an empty decision", hops, route)
	}

	// A default caller (no canonical-only opt-in) must refuse an entry whose
	// route lost its query, userinfo or fragment components.
	specDefault := SourceSpec{URL: raw, ValidateHops: func(got map[string]string) bool {
		return len(got) == 1 && got[route] == ""
	}}
	if guide, gotHops, stripped := m.readDisk(t.Context(), specDefault, key); guide != nil || gotHops != nil || stripped {
		t.Fatalf("default caller accepted a stripped hop entry: guide=%v, hops=%v, stripped=%v", guide, gotHops, stripped)
	}
	if m.hasFreshDiskGuide(specDefault, key, time.Now(), time.Hour, time.Hour) {
		t.Fatal("default caller reported a stripped hop entry fresh")
	}

	// The opted-in caller that declared its validator ignores stripped
	// components still warms from disk.
	specOptIn := SourceSpec{URL: raw, ValidateHopsCanonicalOnly: true, ValidateHops: func(got map[string]string) bool {
		return len(got) == 1 && got[route] == ""
	}}
	guide, gotHops, stripped := m.readDisk(t.Context(), specOptIn, key)
	if guide == nil || !stripped || len(gotHops) != 1 || gotHops[route] != "" {
		t.Fatalf("opted-in warmup rejected the redacted route: guide=%v, hops=%v, stripped=%v", guide, gotHops, stripped)
	}
	if !m.hasFreshDiskGuide(specOptIn, key, time.Now(), time.Hour, time.Hour) {
		t.Fatal("opted-in caller reported its own stripped entry stale")
	}
}

// TestWave5HopSidecarSkipsSecretProxyCredentials proves a route whose recorded
// proxy decision carries userinfo is kept in memory only: neither the guide nor
// any sidecar is written to disk.
func TestWave5HopSidecarSkipsSecretProxyCredentials(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	raw := "https://guide.example.com/epg.xml"
	key := cachePrefix + strings.Repeat("b", 64) + cacheSuffix
	staged := filepath.Join(dir, "wave5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	const wave5ProxyCredential = "fixture-pass"
	proxy := "http://proxy-user:" + wave5ProxyCredential + "@proxy.example:3128"
	m.publishCacheFilesLocked(key, staged, raw, map[string]string{raw: proxy}, false)

	for _, name := range []string{key, key + hopsSuffix, key + urlSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%q was persisted for a secret-bearing route: %v", name, err)
		}
	}
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged guide was not removed: %v", err)
	}
}

// TestWave5HopSidecarKeepsNormalRouteVerbatim proves the sanitization step does
// not disturb hop metadata for an ordinary, query-free guide URL.
func TestWave5HopSidecarKeepsNormalRouteVerbatim(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	raw := "https://guide.example.com/epg.xml"
	key := cachePrefix + strings.Repeat("c", 64) + cacheSuffix
	staged := filepath.Join(dir, "wave5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(key, staged, raw, map[string]string{raw: ""}, false)

	data, err := os.ReadFile(filepath.Join(dir, key+hopsSuffix))
	if err != nil {
		t.Fatalf("hop sidecar: %v", err)
	}
	var sidecar hopsSidecarFile
	if err := json.Unmarshal(data, &sidecar); err != nil {
		t.Fatalf("hop sidecar JSON: %v", err)
	}
	if sidecar.Version != hopsSidecarVersion {
		t.Fatalf("hop sidecar version = %d, want %d", sidecar.Version, hopsSidecarVersion)
	}
	if len(sidecar.Hops) != 1 {
		t.Fatalf("hop sidecar = %v, want the unmodified route %q", sidecar.Hops, raw)
	}
	if got, ok := sidecar.Hops[raw]; !ok || got != "" {
		t.Fatalf("hop sidecar = %v, want the unmodified route %q", sidecar.Hops, raw)
	}
}

// TestWave5DIYPLookupBackfillsOvernightWhenTodayMissing proves yesterday's
// still-airing overnight programme is returned when today's schedule is
// unavailable (HTTP 404 just after midnight).
func TestWave5DIYPLookupBackfillsOvernightWhenTodayMissing(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Query().Get("date") {
		case "2026-01-02":
			http.Error(w, "guide not published yet", http.StatusNotFound)
		case "2026-01-01":
			fmt.Fprint(w, `{"epg_data":[{"start":"23:30","end":"01:00","title":"Overnight"}]}`)
		default:
			http.Error(w, "unexpected guide date", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	now := time.Date(2026, 1, 2, 0, 30, 0, 0, time.UTC)
	got := mgr.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "News"},
		[]SourceSpec{{URL: server.URL, Kind: formatDIYP}}, now)
	if !got.UsedDIYP || got.Current == nil || got.Current.Title != "Overnight" || got.Next != nil {
		t.Fatalf("lookup = %+v, requests = %d", got, requests.Load())
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want today's failed request and yesterday's backfill", requests.Load())
	}
}

// TestWave5DIYPLookupKeepsFormatFallbackWhenTodayReturnsXMLTV proves a
// wrong-format response still short-circuits to the XMLTV fallback without a
// yesterday request.
func TestWave5DIYPLookupKeepsFormatFallbackWhenTodayReturnsXMLTV(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><tv></tv>`)
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	_, err := mgr.lookupDIYP(t.Context(), server.Client(), model.Channel{model.KeyName: "News"},
		SourceSpec{URL: server.URL, Kind: formatDIYP}, now, lookupDay{}, &AttemptResult{}, mgr.beginDIYPLookup())
	if !errors.Is(err, errXMLTVResponse) {
		t.Fatalf("wrong-format schedule error = %v, want errXMLTVResponse", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want only today's wrong-format request", requests.Load())
	}
}

// TestWave5DIYPLookupCancellationSkipsBackfill proves a cancelled lookup still
// returns its context error and never issues the yesterday request.
func TestWave5DIYPLookupCancellationSkipsBackfill(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "guide not published yet", http.StatusNotFound)
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := mgr.lookupDIYP(ctx, server.Client(), model.Channel{model.KeyName: "News"},
		SourceSpec{URL: server.URL, Kind: formatDIYP}, time.Date(2026, 1, 2, 0, 30, 0, 0, time.UTC),
		lookupDay{}, &AttemptResult{}, mgr.beginDIYPLookup())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup error = %v, want context.Canceled", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("requests = %d, want none for a cancelled lookup", requests.Load())
	}
}

// TestWave5DIYPRepeatedFallBackClockKeepsProgrammeLength proves a programme
// whose start and stop share a repeated fall-back wall clock keeps its real
// duration and that the resolved stop carries into the next row.
func TestWave5DIYPRepeatedFallBackClockKeepsProgrammeLength(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	body := `{"date":"2025-11-02","epg_data":[
		{"start":"01:30","end":"01:30","title":"Repeated"},
		{"start":"01:30","end":"02:00","title":"After"}]}`
	programs, err := parseDIYP([]byte(body), "", zone)
	if err != nil {
		t.Fatal(err)
	}
	if len(programs) != 2 {
		t.Fatalf("programmes = %+v", programs)
	}
	firstStart := time.Date(2025, 11, 2, 5, 30, 0, 0, time.UTC) // 01:30 EDT, first occurrence
	firstStop := time.Date(2025, 11, 2, 6, 30, 0, 0, time.UTC)  // 01:30 EST, second occurrence
	secondStop := time.Date(2025, 11, 2, 7, 0, 0, 0, time.UTC)  // 02:00 EST
	if !programs[0].Start.Equal(firstStart) || !programs[0].Stop.Equal(firstStop) {
		t.Fatalf("repeated programme = %s .. %s, want %s .. %s",
			programs[0].Start.UTC(), programs[0].Stop.UTC(), firstStart, firstStop)
	}
	if got := programs[0].Stop.Sub(programs[0].Start); got != time.Hour {
		t.Fatalf("repeated programme duration = %v, want 1h", got)
	}
	if !programs[1].Start.Equal(firstStop) || !programs[1].Stop.Equal(secondStop) {
		t.Fatalf("following programme = %s .. %s, want %s .. %s",
			programs[1].Start.UTC(), programs[1].Stop.UTC(), firstStop, secondStop)
	}
	if !programs[1].Start.Equal(programs[0].Stop) {
		t.Fatalf("following start %s does not carry the resolved stop %s",
			programs[1].Start.UTC(), programs[0].Stop.UTC())
	}
}

// TestWave5PruneReclaimsStaleCacheTempFiles proves pruneDiskCacheLocked removes
// stale .epg-* scratch files left by a killed publish while keeping fresh ones.
func TestWave5PruneReclaimsStaleCacheTempFiles(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	stale := filepath.Join(dir, cacheTempPrefix+"stale-guide")
	fresh := filepath.Join(dir, cacheTempPrefix+"fresh-guide")
	for _, path := range []string{stale, fresh} {
		if err := os.WriteFile(path, make([]byte, 32), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-staleCacheTempAge - time.Minute)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	m.pruneDiskCacheLocked("")
	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale scratch file survived pruning: %v", err)
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatalf("fresh scratch file was removed: %v", err)
	}
}

// TestWave5HopSidecarStripsDisplaySafeQueryValues proves a credential carried
// under a display allowlist key (such as "id") or userinfo never reaches EITHER
// the .hops sidecar OR the .url sidecar: both keep only scheme, host and path.
func TestWave5HopSidecarStripsDisplaySafeQueryValues(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	raw := "https://feed-user:feed-pass@guide.example.com/epg.xml?id=fixture-feed-credential&ch=News"
	const route = "https://guide.example.com/epg.xml"
	key := cachePrefix + strings.Repeat("d", 64) + cacheSuffix
	staged := filepath.Join(dir, "wave5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(key, staged, raw, map[string]string{raw: ""}, true)

	data, err := os.ReadFile(filepath.Join(dir, key+hopsSuffix))
	if err != nil {
		t.Fatalf("hop sidecar: %v", err)
	}
	if text := string(data); strings.Contains(text, "fixture-feed-credential") || strings.Contains(text, "id=") || strings.Contains(text, "feed-pass") {
		t.Fatalf("hop sidecar retained a query or userinfo credential: %s", text)
	}
	var sidecar hopsSidecarFile
	if err := json.Unmarshal(data, &sidecar); err != nil {
		t.Fatalf("hop sidecar JSON: %v", err)
	}
	if got, ok := sidecar.Hops[route]; !ok || got != "" {
		t.Fatalf("hop sidecar = %v, want the query-free route %q", sidecar.Hops, route)
	}
	urlData, err := os.ReadFile(filepath.Join(dir, key+urlSuffix))
	if err != nil {
		t.Fatalf("url sidecar: %v", err)
	}
	if got := string(urlData); got != route {
		t.Fatalf("url sidecar = %q, want query-free/userinfo-free %q", got, route)
	}
}

// TestWave5HopSidecarSkipsProxyDecisionWithQuery proves a proxy decision that
// carries a query string is refused outright: the guide stays memory-only
// instead of the decision being partially redacted onto disk.
func TestWave5HopSidecarSkipsProxyDecisionWithQuery(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	raw := "https://guide.example.com/epg.xml"
	key := cachePrefix + strings.Repeat("e", 64) + cacheSuffix
	staged := filepath.Join(dir, "wave5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	decision := "http://proxy.example:3128/?token=fixture-secret"
	m.publishCacheFilesLocked(key, staged, raw, map[string]string{raw: decision}, false)

	for _, name := range []string{key, key + hopsSuffix, key + urlSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%q was persisted for a query-bearing proxy decision: %v", name, err)
		}
	}
}

// TestWave5HopSidecarSkipsValidatorDisagreeingWithDiskContract proves a
// ValidateHops callback that answers differently for the sanitized disk map
// than for the live route keeps the guide memory-only even when opt-in is set,
// so a later warmup can never disagree with the decision made at publication.
func TestWave5HopSidecarSkipsValidatorDisagreeingWithDiskContract(t *testing.T) {
	raw := "https://guide.example.com/epg.xml?token=fixture-secret"
	validate := func(hops map[string]string) bool {
		_, ok := hops[raw]
		return ok && len(hops) == 1
	}
	spec := SourceSpec{
		URL:                       raw,
		ValidateHops:              validate,
		ValidateHopsCanonicalOnly: true,
	}
	if clean, _, ok := prepareHopsForDisk(spec, map[string]string{raw: ""}); ok || clean != nil {
		t.Fatalf("prepareHopsForDisk = (%v, %v), want memory-only when validator disagrees with disk contract", clean, ok)
	}
}

// TestWave5LegacyHopSidecarPurgedOnRead proves an unversioned .hops sidecar
// (which may still contain signed URLs) is removed together with its guide on
// read instead of being left on disk or trusted by a warmup.
func TestWave5LegacyHopSidecarPurgedOnRead(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
	key := guideCacheKey(spec)
	if err := os.WriteFile(filepath.Join(dir, key), []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := `{"https://guide.example.com/epg.xml?token=fixture-secret":""}`
	if err := os.WriteFile(filepath.Join(dir, key+hopsSuffix), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	guide, hops, _ := m.readDisk(t.Context(), spec, key)
	if guide != nil || hops != nil {
		t.Fatalf("legacy hop sidecar was trusted: guide=%v hops=%v", guide, hops)
	}
	for _, name := range []string{key, key + hopsSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy entry %q survived the purge: %v", name, err)
		}
	}
	if fresh := m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour); fresh {
		t.Fatalf("purged entry is still reported fresh")
	}
}

// TestWave5LegacyHopSidecarPurgedByFreshnessProbe proves the disk freshness
// probe used by background cache checks also removes unversioned hop metadata
// rather than merely refusing to report it fresh.
func TestWave5LegacyHopSidecarPurgedByFreshnessProbe(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
	key := guideCacheKey(spec)
	if err := os.WriteFile(filepath.Join(dir, key), []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := `{"https://guide.example.com/epg.xml?token=fixture-secret":""}`
	if err := os.WriteFile(filepath.Join(dir, key+hopsSuffix), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour) {
		t.Fatal("legacy hop sidecar was reported fresh")
	}
	for _, name := range []string{key, key + hopsSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy entry %q survived the freshness purge: %v", name, err)
		}
	}
}

// TestWave5LegacyHopBackupPurgedOnRead proves a legacy .hops.bak left by an
// interrupted upgrade is removed with the whole entry, and that even a
// versioned .hops cannot keep stale secrets sitting next to it.
func TestWave5LegacyHopBackupPurgedOnRead(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
	key := guideCacheKey(spec)
	if err := os.WriteFile(filepath.Join(dir, key), []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	current, err := marshalHopsSidecar(map[string]string{"https://guide.example.com/epg.xml": ""}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, key+hopsSuffix), current, 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := `{"https://guide.example.com/epg.xml?token=fixture-secret":""}`
	if err := os.WriteFile(filepath.Join(dir, key+hopsBackupSuffix), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if guide, _, _ := m.readDisk(t.Context(), spec, key); guide != nil {
		t.Fatalf("entry with a legacy backup was served")
	}
	for _, name := range []string{key, key + hopsSuffix, key + hopsBackupSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy entry %q survived the purge: %v", name, err)
		}
	}
}

// TestWave5StagingRefreshesSpoolMtime proves a slow download staged from an
// old private spool enters the cache namespace with a current mtime, so a
// concurrent prune cannot mistake it for an abandoned scratch file.
func TestWave5StagingRefreshesSpoolMtime(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spool := filepath.Join(t.TempDir(), "kankan-xmltv-spool")
	if err := os.WriteFile(spool, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-staleCacheTempAge - time.Hour)
	if err := os.Chtimes(spool, old, old); err != nil {
		t.Fatal(err)
	}
	staged := m.stageGuideCacheFile(spool)
	if staged == "" {
		t.Fatal("stageGuideCacheFile returned no staged path")
	}
	info, err := os.Stat(staged)
	if err != nil {
		t.Fatal(err)
	}
	if age := time.Since(info.ModTime()); age > time.Minute {
		t.Fatalf("staged guide mtime is %v old, want freshly staged", age)
	}
	m.pruneDiskCacheLocked("")
	if _, err := os.Lstat(staged); err != nil {
		t.Fatalf("freshly staged guide was pruned: %v", err)
	}
}

// TestWave5DIYPCanceledTransportSkipsBackfillAndAliases proves a transport
// error wrapping context.Canceled while the parent context is still active
// aborts the lookup instead of issuing a backfill request or trying the next
// channel alias.
func TestWave5DIYPCanceledTransportSkipsBackfillAndAliases(t *testing.T) {
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, fmt.Errorf("transport stopped: %w", context.Canceled)
	})}
	mgr := NewManager("", time.Hour)
	ch := model.Channel{model.KeyTvgName: "News", model.KeyName: "News HD"}
	_, err := mgr.lookupDIYP(t.Context(), client, ch,
		SourceSpec{URL: "https://guide.example.com/epg.json", Kind: formatDIYP},
		time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC), lookupDay{}, &AttemptResult{}, mgr.beginDIYPLookup())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup error = %v, want context.Canceled", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want only the canceled request", requests.Load())
	}
}

// TestWave5DIYPLookupExpiredBackfillStillFallsBackToXMLTV proves a live lookup
// whose today request fails and whose only backfill is yesterday's finished
// programme does not report a stale DIYP success: the XMLTV fallback for an
// unqualified URL still runs and supplies the current listing.
func TestWave5DIYPLookupExpiredBackfillStillFallsBackToXMLTV(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		q := r.URL.Query()
		if q.Get("date") == "" {
			fmt.Fprintf(w, `<tv><channel id="news"><display-name>News</display-name></channel>
<programme start="20260102113000 +0000" stop="20260102123000 +0000" channel="news"><title>Noon Show</title></programme></tv>`)
			return
		}
		switch q.Get("date") {
		case "2026-01-02":
			http.Error(w, "guide not published yet", http.StatusNotFound)
		case "2026-01-01":
			fmt.Fprint(w, `{"epg_data":[{"start":"23:30","end":"01:00","title":"Overnight"}]}`)
		default:
			http.Error(w, "unexpected guide date", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	mgr := NewManager("", time.Hour)
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	got := mgr.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "News"},
		[]SourceSpec{{URL: server.URL}}, now)
	if got.Current == nil || got.Current.Title != "Noon Show" {
		t.Fatalf("lookup = %+v, want the XMLTV fallback's current programme", got)
	}
	if got.UsedDIYP {
		t.Fatalf("lookup reported a DIYP win for an expired backfill")
	}
	if requests.Load() < 3 {
		t.Fatalf("requests = %d, want today, yesterday backfill, and the XMLTV fallback", requests.Load())
	}
}

// TestWave5DIYPBerlinFallBackClockKeepsProgrammeLength proves the same
// repeated-hour rule for a zone whose tzdata makes time.Date choose the second
// occurrence of the repeated wall clock (Europe/Berlin).
func TestWave5DIYPBerlinFallBackClockKeepsProgrammeLength(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	body := `{"date":"2025-10-26","epg_data":[
		{"start":"02:30","end":"02:30","title":"Repeated"},
		{"start":"02:30","end":"03:00","title":"After"}]}`
	programs, err := parseDIYP([]byte(body), "", zone)
	if err != nil {
		t.Fatal(err)
	}
	if len(programs) != 2 {
		t.Fatalf("programmes = %+v", programs)
	}
	firstStart := time.Date(2025, 10, 26, 0, 30, 0, 0, time.UTC) // 02:30 CEST, first occurrence
	firstStop := time.Date(2025, 10, 26, 1, 30, 0, 0, time.UTC)  // 02:30 CET, second occurrence
	secondStop := time.Date(2025, 10, 26, 2, 0, 0, 0, time.UTC)  // 03:00 CET
	if !programs[0].Start.Equal(firstStart) || !programs[0].Stop.Equal(firstStop) {
		t.Fatalf("repeated programme = %s .. %s, want %s .. %s",
			programs[0].Start.UTC(), programs[0].Stop.UTC(), firstStart, firstStop)
	}
	if got := programs[0].Stop.Sub(programs[0].Start); got != time.Hour {
		t.Fatalf("repeated programme duration = %v, want 1h", got)
	}
	if !programs[1].Start.Equal(firstStop) || !programs[1].Stop.Equal(secondStop) {
		t.Fatalf("following programme = %s .. %s, want %s .. %s",
			programs[1].Start.UTC(), programs[1].Stop.UTC(), firstStop, secondStop)
	}
}

// TestWave5CalendarUntrustedTempParentFallsBackToPrivateCacheDir proves a
// world-writable non-sticky temp parent (which would permit other users to
// rename or replace newly created directories) is rejected and export falls
// back to the user-private cache directory.
func TestWave5CalendarUntrustedTempParentFallsBackToPrivateCacheDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sticky/mode bits do not apply on Windows")
	}
	untrusted := t.TempDir()
	if err := os.Chmod(untrusted, 0o777); err != nil {
		t.Fatal(err)
	}
	fallbackBase := t.TempDir()
	prevCacheDir := calendarUserCacheDir
	t.Cleanup(func() { calendarUserCacheDir = prevCacheDir })
	calendarUserCacheDir = func() (string, error) { return fallbackBase, nil }
	wave5SetTempDir(t, untrusted)

	root, err := defaultCalendarExportDir()
	if err != nil {
		t.Fatalf("defaultCalendarExportDir: %v", err)
	}
	defer root.Close()
	want := filepath.Join(fallbackBase, "kankan", defaultCalendarDirName)
	if root.Name() != want {
		t.Fatalf("export root = %q, want user-private fallback %q", root.Name(), want)
	}
	if _, err := os.Lstat(filepath.Join(untrusted, defaultCalendarDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory was created inside untrusted temp parent: %v", err)
	}
}

// TestWave5CalendarRelativeSymlinkChildRejected proves openCalendarChildDir
// uses O_NOFOLLOW / FILE_FLAG_OPEN_REPARSE_POINT and rejects even a relative
// symlink inside the temp directory rather than following it via os.Root.
func TestWave5CalendarRelativeSymlinkChildRejected(t *testing.T) {
	base := t.TempDir()
	wave5SetTempDir(t, base)
	victim := filepath.Join(base, "victim")
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(base, defaultCalendarDirName)
	requireSymlink(t, "victim", shared)

	root, err := defaultCalendarExportDir()
	if err != nil {
		t.Fatalf("defaultCalendarExportDir: %v", err)
	}
	defer root.Close()
	if root.Name() == shared || root.Name() == victim {
		t.Fatalf("export followed relative symlink into %q", root.Name())
	}
}

// TestWave5LegacyPurgeDeletesGuideBeforeSidecars proves legacy migration
// removes the cached guide file BEFORE deleting .hops / .hops.bak policy
// markers, and keeps sidecars intact on disk if guide deletion fails.
func TestWave5LegacyPurgeDeletesGuideBeforeSidecars(t *testing.T) {
	t.Run("guide deleted before sidecars", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, time.Hour)
		spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
		key := guideCacheKey(spec)
		guidePath := filepath.Join(dir, key)
		hopsPath := guidePath + hopsSuffix
		bakPath := guidePath + hopsBackupSuffix
		if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
			t.Fatal(err)
		}
		legacy := `{"https://guide.example.com/epg.xml?token=secret":""}`
		if err := os.WriteFile(hopsPath, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bakPath, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}

		var order []string
		m.testRemoveCacheFile = func(path string) error {
			order = append(order, filepath.Base(path))
			return os.Remove(path)
		}
		m.purgeLegacyHopsEntry(key)

		if len(order) < 3 || order[0] != key {
			t.Fatalf("removal order = %v, want guide %q removed first", order, key)
		}
		for _, p := range []string{guidePath, hopsPath, bakPath} {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("file %q survived purge: %v", p, err)
			}
		}
	})

	t.Run("sidecars preserved when guide deletion fails", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, time.Hour)
		spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
		key := guideCacheKey(spec)
		guidePath := filepath.Join(dir, key)
		hopsPath := guidePath + hopsSuffix
		bakPath := guidePath + hopsBackupSuffix
		if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
			t.Fatal(err)
		}
		legacy := `{"https://guide.example.com/epg.xml?token=secret":""}`
		if err := os.WriteFile(hopsPath, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bakPath, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}

		m.testRemoveCacheFile = func(path string) error {
			if path == guidePath {
				return errors.New("simulated locked guide file")
			}
			return os.Remove(path)
		}
		m.purgeLegacyHopsEntry(key)

		for _, p := range []string{guidePath, hopsPath, bakPath} {
			if _, err := os.Lstat(p); err != nil {
				t.Fatalf("policy marker or guide %q was removed after guide delete failed: %v", p, err)
			}
		}
	})
}

// TestWave5LegacyPurgeCoversStaleMissingMaskedAndUnreadableSidecars proves
// legacy, masked, oversized, corrupt and unreadable sidecars are all inspected
// and purged fail-closed regardless of guide freshness.
func TestWave5LegacyPurgeCoversStaleMissingMaskedAndUnreadableSidecars(t *testing.T) {
	const rawURL = "https://guide.example.com/epg.xml"
	legacy := `{"https://guide.example.com/epg.xml?token=fixture-secret":""}`
	versioned, err := marshalHopsSidecar(map[string]string{rawURL: ""}, false)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("stale guide with legacy primary", func(t *testing.T) {
		for _, via := range []string{"hasFreshDiskGuide", "readDisk"} {
			t.Run(via, func(t *testing.T) {
				dir := t.TempDir()
				m := NewManager(dir, time.Hour)
				spec := SourceSpec{URL: rawURL}
				key := guideCacheKey(spec)
				guidePath := filepath.Join(dir, key)
				if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
					t.Fatal(err)
				}
				old := time.Now().Add(-24 * time.Hour)
				if err := os.Chtimes(guidePath, old, old); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o600); err != nil {
					t.Fatal(err)
				}
				if via == "hasFreshDiskGuide" {
					if m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour) {
						t.Fatal("stale guide with legacy sidecar reported fresh")
					}
				} else {
					if g, _, _ := m.readDisk(t.Context(), spec, key); g != nil {
						t.Fatal("stale guide with legacy sidecar was returned")
					}
				}
				for _, p := range []string{guidePath, guidePath + hopsSuffix} {
					if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%q survived stale-guide legacy purge: %v", p, err)
					}
				}
			})
		}
	})

	t.Run("missing guide with orphaned legacy sidecar", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, time.Hour)
		spec := SourceSpec{URL: rawURL}
		key := guideCacheKey(spec)
		hopsPath := filepath.Join(dir, key+hopsSuffix)
		if err := os.WriteFile(hopsPath, []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
		if m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour) {
			t.Fatal("missing guide reported fresh")
		}
		if _, err := os.Lstat(hopsPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphaned legacy sidecar survived purge: %v", err)
		}
	})

	t.Run("versioned backup does not mask legacy primary", func(t *testing.T) {
		for _, via := range []string{"hasFreshDiskGuide", "readDisk"} {
			t.Run(via, func(t *testing.T) {
				dir := t.TempDir()
				m := NewManager(dir, time.Hour)
				spec := SourceSpec{URL: rawURL}
				key := guideCacheKey(spec)
				guidePath := filepath.Join(dir, key)
				if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(guidePath+hopsBackupSuffix, versioned, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o600); err != nil {
					t.Fatal(err)
				}
				if via == "hasFreshDiskGuide" {
					if m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour) {
						t.Fatal("entry with versioned backup and legacy primary reported fresh")
					}
				} else {
					if g, _, _ := m.readDisk(t.Context(), spec, key); g != nil {
						t.Fatal("entry with versioned backup and legacy primary was served")
					}
				}
				for _, p := range []string{guidePath, guidePath + hopsSuffix, guidePath + hopsBackupSuffix} {
					if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%q survived masked-primary purge: %v", p, err)
					}
				}
			})
		}
	})

	t.Run("oversized and unreadable sidecars purged fail-closed", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, time.Hour)
		spec := SourceSpec{URL: rawURL}
		key := guideCacheKey(spec)
		guidePath := filepath.Join(dir, key)
		if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(guidePath+hopsSuffix, bytes.Repeat([]byte("{"), maxEPGSidecarBytes+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if g, _, _ := m.readDisk(t.Context(), spec, key); g != nil {
			t.Fatal("oversized sidecar was accepted")
		}
		for _, p := range []string{guidePath, guidePath + hopsSuffix} {
			if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("oversized entry %q survived purge: %v", p, err)
			}
		}

		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(guidePath+hopsSuffix, 0o600) })
			if g, _, _ := m.readDisk(t.Context(), spec, key); g != nil {
				t.Fatal("unreadable sidecar was accepted")
			}
			for _, p := range []string{guidePath, guidePath + hopsSuffix} {
				if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unreadable entry %q survived purge: %v", p, err)
				}
			}
		}
	})
}

// TestWave5QueryBearingHopsStayMemoryOnlyByDefault proves a guide whose live
// hop URL had query/userinfo/fragment stripped stays memory-only by default —
// even when ValidateHops agrees on live and sanitized maps at publication — and
// only persists when ValidateHopsCanonicalOnly opts in. Query-free hops still
// publish to disk cleanly by default.
func TestWave5QueryBearingHopsStayMemoryOnlyByDefault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, round58Guide("News"))
	}))
	defer server.Close()

	// Default (ValidateHopsCanonicalOnly == false): query-bearing hop stays memory-only.
	dirDefault := t.TempDir()
	mDefault := NewManager(dirDefault, time.Hour)
	queryURL := server.URL + "/epg.xml?token=fixture-secret"
	specDefault := SourceSpec{
		URL:          queryURL,
		Kind:         formatXMLTV,
		NativeHops:   func() map[string]string { return map[string]string{queryURL: ""} },
		ValidateHops: func(map[string]string) bool { return true },
	}
	res := mDefault.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{specDefault}, time.Now())
	if len(res.Programs) == 0 {
		t.Fatalf("default lookup failed: %+v", res)
	}
	files, _ := mDefault.CacheStats()
	if files != 0 {
		t.Fatalf("disk cache files = %d, want 0 (query-bearing hop must stay memory-only by default)", files)
	}

	// Opt-in (ValidateHopsCanonicalOnly == true): query-bearing hop persists sanitized.
	dirOptIn := t.TempDir()
	mOptIn := NewManager(dirOptIn, time.Hour)
	specOptIn := specDefault
	specOptIn.ValidateHopsCanonicalOnly = true
	resOptIn := mOptIn.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{specOptIn}, time.Now())
	if len(resOptIn.Programs) == 0 {
		t.Fatalf("opt-in lookup failed: %+v", resOptIn)
	}
	files, _ = mOptIn.CacheStats()
	if files != 1 {
		t.Fatalf("opt-in disk cache files = %d, want 1", files)
	}
	keyOptIn := guideCacheKey(specOptIn)
	for _, suffix := range []string{hopsSuffix, urlSuffix} {
		data, err := os.ReadFile(filepath.Join(dirOptIn, keyOptIn+suffix))
		if err != nil {
			t.Fatalf("read %s sidecar: %v", suffix, err)
		}
		if strings.Contains(string(data), "fixture-secret") || strings.Contains(string(data), "token=") {
			t.Fatalf("%s sidecar leaked query secret: %s", suffix, data)
		}
	}

	// Query-free hop with default ValidateHopsCanonicalOnly == false publishes cleanly.
	dirClean := t.TempDir()
	mClean := NewManager(dirClean, time.Hour)
	cleanURL := server.URL + "/epg.xml"
	specClean := SourceSpec{
		URL:          cleanURL,
		Kind:         formatXMLTV,
		NativeHops:   func() map[string]string { return map[string]string{cleanURL: ""} },
		ValidateHops: func(map[string]string) bool { return true },
	}
	resClean := mClean.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{specClean}, time.Now())
	if len(resClean.Programs) == 0 {
		t.Fatalf("clean lookup failed: %+v", resClean)
	}
	if files, _ := mClean.CacheStats(); files != 1 {
		t.Fatalf("query-free hop disk cache files = %d, want 1", files)
	}
}

// TestWave5ValidateHopsCallingCacheStatsDoesNotDeadlock proves ValidateHops is
// evaluated before registering pendingDisk or acquiring diskMu, so a validator
// invoking CacheStats cannot deadlock publication.
func TestWave5ValidateHopsCallingCacheStatsDoesNotDeadlock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, round58Guide("News"))
	}))
	defer server.Close()

	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	t.Cleanup(func() {
		// Never wait unbounded for a mutation lock in cleanup: if a regression
		// blocks CacheStats, it would otherwise hang the whole test binary.
		if _, _, ok := wave5BoundedCacheStats(m, 2*time.Second); !ok {
			t.Log("CacheStats is still blocked during cleanup; not waiting further")
		}
	})
	feedURL := server.URL + "/epg.xml"
	var validatorCalls atomic.Int32
	spec := SourceSpec{
		URL:        feedURL,
		Kind:       formatXMLTV,
		NativeHops: func() map[string]string { return map[string]string{feedURL: ""} },
		ValidateHops: func(hops map[string]string) bool {
			validatorCalls.Add(1)
			_, _ = m.CacheStats()
			return true
		},
	}

	done := make(chan LookupResult, 1)
	go func() {
		done <- m.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{spec}, time.Now())
	}()
	select {
	case res := <-done:
		if len(res.Programs) == 0 {
			t.Fatalf("lookup failed: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ValidateHops calling CacheStats deadlocked during publication")
	}
	if validatorCalls.Load() == 0 {
		t.Fatal("ValidateHops was never called")
	}
	files, _, ok := wave5BoundedCacheStats(m, 5*time.Second)
	if !ok {
		t.Fatal("CacheStats did not return after publication")
	}
	if files != 1 {
		t.Fatalf("disk cache files = %d, want 1", files)
	}
}

// TestWave5HopSidecarRejectsOpaqueDiagnosticDecision proves only direct routing
// ("" / "direct") and credential-free proxy URLs (http/https/socks5/socks5h)
// may persist in .hops; opaque diagnostics containing e.g. token=secret stay
// memory-only.
func TestWave5HopSidecarRejectsOpaqueDiagnosticDecision(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	raw := "https://guide.example.com/epg.xml"
	key := cachePrefix + strings.Repeat("7", 64) + cacheSuffix
	staged := filepath.Join(dir, "wave5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	diagnostic := "error: pac resolver failed token=secret"
	m.publishCacheFilesLocked(key, staged, raw, map[string]string{raw: diagnostic}, false)

	for _, name := range []string{key, key + hopsSuffix, key + urlSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%q was persisted for an opaque diagnostic decision: %v", name, err)
		}
	}

	for _, allowed := range []string{"", "direct", "http://proxy.example:3128", "https://proxy.example:8443", "socks5://127.0.0.1:1080", "socks5h://127.0.0.1:1080"} {
		if !diskHopDecisionAllowed(allowed) {
			t.Fatalf("diskHopDecisionAllowed(%q) = false, want true", allowed)
		}
	}
	for _, rejected := range []string{
		diagnostic,
		"socks4://127.0.0.1:1080",
		"http://user:pass@proxy.example:3128",
		"http://proxy.example:3128/?token=secret",
		"http://proxy.example:3128/#frag",
		"http://proxy.example:3128/secret-path",
	} {
		if diskHopDecisionAllowed(rejected) {
			t.Fatalf("diskHopDecisionAllowed(%q) = true, want false", rejected)
		}
	}
}

// TestWave5HopSidecarRejectsMissingOrNullHopsAndBadContract proves sidecars
// with missing/null "hops" or entries violating the disk contract never decode
// as unrestricted routes and are purged fail-closed.
func TestWave5HopSidecarRejectsMissingOrNullHopsAndBadContract(t *testing.T) {
	badPayloads := []struct {
		name    string
		payload string
	}{
		{"missing hops", `{"version":2,"stripped":false}`},
		{"missing stripped", `{"version":2,"hops":{"https://guide.example.com/epg.xml":""}}`},
		{"null hops", `{"version":2,"stripped":false,"hops":null}`},
		{"query in disk key", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml?id=secret":""}}`},
		{"non-canonical host case", `{"version":2,"stripped":false,"hops":{"https://GUIDE.EXAMPLE.COM/epg.xml":""}}`},
		{"diagnostic decision", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":"error: token=secret"}}`},
		{"null decision", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":null}}`},
		{"numeric decision", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":1}}`},
		{"boolean decision", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":true}}`},
		{"array decision", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":[]}}`},
		{"object decision", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":{}}}`},
		{"duplicate hop keys", `{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":"","https://guide.example.com/epg.xml":""}}`},
		{"duplicate envelope key", `{"version":2,"version":2,"stripped":false,"hops":{}}`},
		{"duplicate stripped key", `{"version":2,"stripped":false,"stripped":true,"hops":{}}`},
		{"unknown envelope field", `{"version":2,"stripped":false,"hops":{},"redirects":{}}`},
		{"non-boolean stripped", `{"version":2,"stripped":"yes","hops":{}}`},
		{"second document", `{"version":2,"stripped":false,"hops":{}}{"version":2,"stripped":false,"hops":{}}`},
	}
	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			if hops, _, err := decodeHopsSidecar([]byte(tc.payload)); err == nil {
				t.Fatalf("decodeHopsSidecar(%s) accepted invalid payload: %v", tc.payload, hops)
			}
			dir := t.TempDir()
			m := NewManager(dir, time.Hour)
			spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
			key := guideCacheKey(spec)
			guidePath := filepath.Join(dir, key)
			if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(guidePath+hopsSuffix, []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			if m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour) {
				t.Fatalf("hasFreshDiskGuide accepted %s", tc.name)
			}
			for _, p := range []string{guidePath, guidePath + hopsSuffix} {
				if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid sidecar entry %q survived purge: %v", p, err)
				}
			}
		})
	}
}

// TestWave5OrdinaryLoadDiscoveringLegacySidecarPublishesCleanly proves an
// ordinary XMLTV load that discovers and purges a legacy sidecar during warmup
// does not detach its own active flight, so the fresh download publishes
// cleanly in memory and on disk.
func TestWave5OrdinaryLoadDiscoveringLegacySidecarPublishesCleanly(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, round58Guide("News"))
	}))
	defer server.Close()

	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	t.Cleanup(func() {
		// Never wait unbounded for a mutation lock in cleanup: if a regression
		// blocks CacheStats, it would otherwise hang the whole test binary.
		if _, _, ok := wave5BoundedCacheStats(m, 2*time.Second); !ok {
			t.Log("CacheStats is still blocked during cleanup; not waiting further")
		}
	})
	feedURL := server.URL + "/epg.xml"
	spec := SourceSpec{
		URL:          feedURL,
		Kind:         formatXMLTV,
		NativeHops:   func() map[string]string { return map[string]string{feedURL: ""} },
		ValidateHops: func(map[string]string) bool { return true },
	}
	key := guideCacheKey(spec)
	guidePath := filepath.Join(dir, key)
	if err := os.WriteFile(guidePath, []byte(round58Guide("Stale")), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := `{"` + feedURL + `?token=legacy-secret":""}`
	if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	first := m.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{spec}, time.Now())
	if len(first.Programs) == 0 || hits.Load() != 1 {
		t.Fatalf("first lookup = %+v, hits = %d", first, hits.Load())
	}
	if files, _ := m.CacheStats(); files != 1 {
		t.Fatalf("disk cache files after legacy replacement = %d, want 1", files)
	}
	data, err := os.ReadFile(guidePath + hopsSuffix)
	if err != nil {
		t.Fatalf("read new hop sidecar: %v", err)
	}
	if strings.Contains(string(data), "legacy-secret") {
		t.Fatalf("legacy secret survived replacement: %s", data)
	}
	if decoded, _, err := decodeHopsSidecar(data); err != nil || len(decoded) != 1 {
		t.Fatalf("replaced hop sidecar invalid: %v, %v", decoded, err)
	}

	// Second lookup must hit the in-memory cache published by the first load.
	second := m.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{spec}, time.Now())
	if len(second.Programs) == 0 || hits.Load() != 1 {
		t.Fatalf("second lookup missed published cache: res=%+v hits=%d", second, hits.Load())
	}
}

// TestWave5DIYPYesterdayWrappedCancelSkipsNextAlias proves a wrapped
// context.Canceled from yesterday's backfill fetch is propagated immediately
// instead of being discarded and trying another channel alias.
func TestWave5DIYPYesterdayWrappedCancelSkipsNextAlias(t *testing.T) {
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		switch r.URL.Query().Get("date") {
		case "2026-01-02":
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       http.NoBody,
				Request:    r,
			}, nil
		case "2026-01-01":
			return nil, fmt.Errorf("backfill canceled: %w", context.Canceled)
		default:
			return nil, fmt.Errorf("unexpected guide date %q", r.URL.Query().Get("date"))
		}
	})}
	mgr := NewManager("", time.Hour)
	ch := model.Channel{model.KeyTvgName: "News", model.KeyName: "News HD"}
	_, err := mgr.lookupDIYP(t.Context(), client, ch,
		SourceSpec{URL: "https://guide.example.com/epg.json", Kind: formatDIYP},
		time.Date(2026, 1, 2, 0, 30, 0, 0, time.UTC), lookupDay{}, &AttemptResult{}, mgr.beginDIYPLookup())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup error = %v, want context.Canceled", err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2 (today 404 + yesterday cancel, no second alias)", requests.Load())
	}
}

// TestWave5DIYPTodayWrappedCancelSkipsXMLTVFallback proves a wrapped
// caller cancellation from today's DIYP fetch on an unqualified endpoint does
// NOT trigger an XMLTV fallback request. (A per-request http.Client.Timeout
// that wraps context.DeadlineExceeded while the lookup context is still live
// is handled separately: it may still fall back.) The mock transport returns an
// error for a fallback request instead of failing from inside the background
// load goroutine, so a regression is reported by the assertions on the test
// goroutine and can never detach the transport while the load is still running.
func TestWave5DIYPTodayWrappedCancelSkipsXMLTVFallback(t *testing.T) {
	var requests atomic.Int32
	var fallbackRequests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		if r.URL.Query().Get("date") == "" {
			fallbackRequests.Add(1)
			return nil, errors.New("XMLTV fallback was invoked after wrapped cancellation")
		}
		return nil, fmt.Errorf("transport canceled: %w", context.Canceled)
	})}
	mgr := NewManager("", time.Hour)
	res := mgr.Lookup(t.Context(), client, model.Channel{model.KeyName: "News"},
		[]SourceSpec{{URL: "https://guide.example.com/epg"}},
		time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC))
	if len(res.Programs) != 0 {
		t.Fatalf("unexpected programmes after cancellation: %+v", res)
	}
	if got := fallbackRequests.Load(); got != 0 {
		t.Fatalf("XMLTV fallback requests = %d, want 0 after wrapped cancellation", got)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want only the canceled DIYP request (no XMLTV fallback)", requests.Load())
	}
}

// TestWave5DIYPPositiveTVGShiftExpiredYesterdayAndFailedTodayFallsBackToXMLTV
// proves positive tvg-shift tracks failure for providerNow's date (not index 0),
// so an expired yesterday schedule plus a 404 on providerNow's date still falls
// back to XMLTV on an unqualified endpoint.
func TestWave5DIYPPositiveTVGShiftExpiredYesterdayAndFailedTodayFallsBackToXMLTV(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		q := r.URL.Query()
		if q.Get("date") == "" {
			// Unshifted XMLTV programme at 09:30..10:30 UTC becomes 11:30..12:30 UTC
			// under tvg-shift="+2", covering now=12:00 UTC.
			fmt.Fprint(w, `<tv><channel id="news"><display-name>News</display-name></channel>
<programme start="20260102093000 +0000" stop="20260102103000 +0000" channel="news"><title>Shifted XMLTV Show</title></programme></tv>`)
			return
		}
		switch q.Get("date") {
		case "2026-01-01":
			// Overnight programme already expired relative to providerNow (2026-01-02 10:00 UTC).
			fmt.Fprint(w, `{"epg_data":[{"start":"23:30","end":"01:00","title":"Expired Overnight"}]}`)
		case "2026-01-02":
			http.Error(w, "guide not published yet", http.StatusNotFound)
		default:
			http.Error(w, "unexpected guide date", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	mgr := NewManager("", time.Hour)
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{model.KeyName: "News", model.KeyTvgShift: "+2"}
	got := mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{{URL: server.URL}}, now)
	if got.Current == nil || got.Current.Title != "Shifted XMLTV Show" {
		t.Fatalf("lookup = %+v, want XMLTV fallback after expired yesterday + 404 today", got)
	}
	if got.UsedDIYP {
		t.Fatalf("lookup reported a DIYP win for expired yesterday + failed providerNow date")
	}
	if requests.Load() < 3 {
		t.Fatalf("requests = %d, want yesterday, today 404, and XMLTV fallback", requests.Load())
	}
}

// TestWave5DIYPRepeatedFallBackSecondOccurrenceEqualStopRetained proves a row
// starting at the second occurrence of a repeated fall-back wall clock with an
// equal stop wall time keeps stop == start instead of picking the earlier
// occurrence and being dropped.
func TestWave5DIYPRepeatedFallBackSecondOccurrenceEqualStopRetained(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	body := `{"date":"2025-11-02","epg_data":[
		{"start":"01:30","end":"01:30","title":"SpanRepeatedHour"},
		{"start":"01:30","end":"01:30","title":"ZeroAtSecondOccurrence"},
		{"start":"01:30","end":"02:00","title":"After"}]}`
	programs, err := parseDIYP([]byte(body), "", zone)
	if err != nil {
		t.Fatal(err)
	}
	if len(programs) != 3 {
		t.Fatalf("programmes = %+v, want 3 (second-occurrence equal-stop row must not be dropped)", programs)
	}
	firstOcc := time.Date(2025, 11, 2, 5, 30, 0, 0, time.UTC)  // 01:30 EDT
	secondOcc := time.Date(2025, 11, 2, 6, 30, 0, 0, time.UTC) // 01:30 EST
	endTime := time.Date(2025, 11, 2, 7, 0, 0, 0, time.UTC)    // 02:00 EST
	if !programs[0].Start.Equal(firstOcc) || !programs[0].Stop.Equal(secondOcc) {
		t.Fatalf("row 0 = %s .. %s, want %s .. %s", programs[0].Start.UTC(), programs[0].Stop.UTC(), firstOcc, secondOcc)
	}
	if programs[1].Title != "ZeroAtSecondOccurrence" || !programs[1].Start.Equal(secondOcc) || !programs[1].Stop.Equal(secondOcc) {
		t.Fatalf("row 1 = %+v, want ZeroAtSecondOccurrence at %s .. %s", programs[1], secondOcc, secondOcc)
	}
	if programs[2].Title != "After" || !programs[2].Start.Equal(secondOcc) || !programs[2].Stop.Equal(endTime) {
		t.Fatalf("row 2 = %+v, want After at %s .. %s", programs[2], secondOcc, endTime)
	}
}

// TestWave5XMLTVFallbackWrappedCancelWinsOverDIYPerror proves an extensionless
// endpoint whose DIYP probe fails with an ordinary error and whose XMLTV
// fallback then returns a wrapped cancellation reports the cancellation instead
// of the earlier DIYP failure.
func TestWave5XMLTVFallbackWrappedCancelWinsOverDIYPerror(t *testing.T) {
	var diypRequests, fallbackRequests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("date") == "" {
			fallbackRequests.Add(1)
			return nil, fmt.Errorf("xmltv fallback canceled: %w", context.Canceled)
		}
		diypRequests.Add(1)
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})}
	mgr := NewManager("", time.Hour)
	_, err := mgr.lookupSource(t.Context(), client, model.Channel{model.KeyName: "News"},
		SourceSpec{URL: "https://guide.example.com/epg"},
		time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC), lookupDay{}, &AttemptResult{}, mgr.beginDIYPLookup())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup error = %v, want the XMLTV fallback's context.Canceled", err)
	}
	if fallbackRequests.Load() != 1 {
		t.Fatalf("XMLTV fallback requests = %d, want 1", fallbackRequests.Load())
	}
	if diypRequests.Load() == 0 {
		t.Fatal("DIYP probe never ran")
	}
}

// TestWave5LegacyPurgeCannotStripNewerGuidePolicy proves a legacy purge that has
// already removed the stale guide cannot delete the .hops/.url sidecars of a
// replacement another Manager publishes for the same key in the same directory
// while the purge is between guide and sidecar removal.
func TestWave5LegacyPurgeCannotStripNewerGuidePolicy(t *testing.T) {
	dir := t.TempDir()
	purger := NewManager(dir, time.Hour)
	publisher := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
	key := guideCacheKey(spec)
	guidePath := filepath.Join(dir, key)
	if err := os.WriteFile(guidePath, []byte(round58Guide("Stale")), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := `{"` + spec.URL + `?token=legacy-secret":""}`
	if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	purging := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releasePurge := func() { releaseOnce.Do(func() { close(release) }) }
	defer releasePurge()
	purger.purgeHook = func() {
		close(purging)
		<-release
	}
	purgeDone := make(chan struct{})
	go func() {
		purger.purgeLegacyHopsEntry(key)
		close(purgeDone)
	}()
	select {
	case <-purging:
	case <-time.After(5 * time.Second):
		t.Fatal("purge never reached the post-guide-removal hook")
	}

	published := make(chan struct{})
	go func() {
		defer close(published)
		staged := filepath.Join(dir, "wave5-replacement-guide")
		if err := os.WriteFile(staged, []byte(round58Guide("Fresh")), 0o600); err != nil {
			return
		}
		publisher.publishCacheFilesLocked(key, staged, spec.URL, map[string]string{spec.URL: ""}, false)
	}()

	// A publication for the same directory must wait for the purge to finish.
	// If it slips in while the purge is paused between guide and sidecar
	// removal, the purge would strip the replacement's policy sidecars.
	select {
	case <-published:
	case <-time.After(200 * time.Millisecond):
	}
	releasePurge()
	select {
	case <-purgeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("purge did not finish after being released")
	}
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not finish after the purge released the directory")
	}

	inspection := inspectHopsSidecars(guidePath)
	if !inspection.ok || len(inspection.hops) != 1 {
		t.Fatalf("newer guide lost its hop policy to a concurrent legacy purge: %+v", inspection)
	}
	if got, err := os.ReadFile(guidePath); err != nil || string(got) != round58Guide("Fresh") {
		t.Fatalf("published guide = %q, %v", got, err)
	}
	data, err := os.ReadFile(guidePath + hopsSuffix)
	if err != nil {
		t.Fatalf("replacement hop sidecar: %v", err)
	}
	if strings.Contains(string(data), "legacy-secret") {
		t.Fatalf("legacy secret survived the replacement: %s", data)
	}
	if decoded, _, err := decodeHopsSidecar(data); err != nil || len(decoded) != 1 {
		t.Fatalf("replacement hop sidecar = %v, %v", decoded, err)
	}
}

// TestWave5LegacyURLSidecarSanitized proves an upgraded cache rewrites a
// pre-existing .url label that carries query credentials even when the entry has
// no .hops sidecar to trigger the hop purge, and that cache listing never
// surfaces the credential.
func TestWave5LegacyURLSidecarSanitized(t *testing.T) {
	const secret = "secret123"
	const feed = "https://guide.example.com/epg.xml"
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: feed}
	key := guideCacheKey(spec)
	guidePath := filepath.Join(dir, key)
	if err := os.WriteFile(guidePath, []byte(round58Guide("News")), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pre-upgrade entry: the raw signed URL was persisted as the display label
	// and no .hops sidecar exists.
	if err := os.WriteFile(guidePath+urlSuffix, []byte(feed+"?id="+secret), 0o600); err != nil {
		t.Fatal(err)
	}

	entries := m.ListCacheEntries()
	if len(entries) != 1 {
		t.Fatalf("cache entries = %+v, want 1", entries)
	}
	if got := entries[0].SourceURL; got != feed {
		t.Fatalf("listed source URL = %q, want sanitized %q", got, feed)
	}

	if guide, _, _ := m.readDisk(t.Context(), spec, key); guide == nil {
		t.Fatal("legacy .url entry was not served")
	}
	rewritten, err := os.ReadFile(guidePath + urlSuffix)
	if err != nil {
		t.Fatalf("read migrated .url sidecar: %v", err)
	}
	if got := string(rewritten); got != feed {
		t.Fatalf(".url sidecar = %q, want rewritten %q", got, feed)
	}
	if strings.Contains(string(rewritten), secret) || strings.Contains(string(rewritten), "id=") {
		t.Fatalf(".url sidecar retained the query credential: %s", rewritten)
	}
}

// TestWave5HopSidecarStrictDecodeAcceptsContract proves the strict decoder
// accepts exactly the documented v2 envelope (requiring "stripped") and rejects
// v2 payloads that omit "stripped".
func TestWave5HopSidecarStrictDecodeAcceptsContract(t *testing.T) {
	hops, stripped, err := decodeHopsSidecar([]byte(`{"version":2,"stripped":false,"hops":{"https://guide.example.com/epg.xml":""}}`))
	if err != nil || stripped || len(hops) != 1 || hops["https://guide.example.com/epg.xml"] != "" {
		t.Fatalf("plain envelope = (%v, %v, %v)", hops, stripped, err)
	}
	hops, stripped, err = decodeHopsSidecar([]byte(`{"version":2,"stripped":true,"hops":{"https://guide.example.com/epg.xml":"direct"}}`))
	if err != nil || !stripped || len(hops) != 1 || hops["https://guide.example.com/epg.xml"] != "direct" {
		t.Fatalf("stripped envelope = (%v, %v, %v)", hops, stripped, err)
	}
	if _, _, err := decodeHopsSidecar([]byte(`{"version":2,"hops":{"https://guide.example.com/epg.xml":""}}`)); !errors.Is(err, errInvalidHopsSidecar) {
		t.Fatalf("missing stripped error = %v, want errInvalidHopsSidecar", err)
	}
	if _, _, err := decodeHopsSidecar([]byte(`{"version":1,"hops":{}}`)); !errors.Is(err, errLegacyHopsSidecar) {
		t.Fatalf("version 1 error = %v, want errLegacyHopsSidecar", err)
	}
}

// TestWave5StrippedHopsRefusedAfterWarmupAcrossAllPaths proves that a guide
// warmed from a stripped v2 .hops sidecar keeps its canonical-only opt-in
// requirement across shared warmup waiters, shared load waiters, and later
// memory hits.
func TestWave5StrippedHopsRefusedAfterWarmupAcrossAllPaths(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, round58Guide("FreshFromNetwork"))
	}))
	defer server.Close()

	feedURL := server.URL + "/epg.xml?token=secret-hop"
	route, _, ok := diskHopKeyChecked(feedURL)
	if !ok {
		t.Fatalf("diskHopKeyChecked(%q) failed", feedURL)
	}
	ch := model.Channel{model.KeyName: "C1"}

	seedStrippedDisk := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		seeder := NewManager(dir, time.Hour)
		key := guideCacheKey(SourceSpec{URL: feedURL, Kind: formatXMLTV})
		staged := filepath.Join(dir, "seed-guide")
		if err := os.WriteFile(staged, []byte(round58Guide("CachedOnDisk")), 0o600); err != nil {
			t.Fatal(err)
		}
		seeder.publishCacheFilesLocked(key, staged, feedURL, map[string]string{feedURL: ""}, true)
		return dir, key
	}

	t.Run("shared warmup waiter and later memory hit", func(t *testing.T) {
		hits.Store(0)
		dir, key := seedStrippedDisk(t)
		m := NewManager(dir, time.Hour)

		entered := make(chan struct{})
		release := make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		releaseWarm := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseWarm()
		m.warmDiskHook = func() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}

		specOptIn := SourceSpec{
			URL:                       feedURL,
			Kind:                      formatXMLTV,
			ValidateHopsCanonicalOnly: true,
			ValidateHops: func(got map[string]string) bool {
				return len(got) == 1 && got[route] == ""
			},
		}
		var nonOptInValidatorCalls atomic.Int32
		specDefault := SourceSpec{
			URL:  feedURL,
			Kind: formatXMLTV,
			ValidateHops: func(got map[string]string) bool {
				nonOptInValidatorCalls.Add(1)
				return true
			},
		}

		type warmResult struct {
			entry *guideEntry
			ok    bool
		}
		optInRes := make(chan warmResult, 1)
		go func() {
			e, ok := m.warmGuide(t.Context(), specOptIn)
			optInRes <- warmResult{e, ok}
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("opted-in warmup never reached warmDiskHook")
		}

		defaultRes := make(chan warmResult, 1)
		go func() {
			e, ok := m.warmGuide(t.Context(), specDefault)
			defaultRes <- warmResult{e, ok}
		}()

		// Wait until the non-opted-in caller has joined the in-flight warmup.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			m.mu.Lock()
			joined := m.warmups[key] != nil && m.warmups[key].waiters >= 2
			m.mu.Unlock()
			if joined {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		releaseWarm()

		gotOptIn := <-optInRes
		if !gotOptIn.ok || gotOptIn.entry == nil || !gotOptIn.entry.hopsStripped {
			t.Fatalf("opted-in warmup = (%v, %v), want stripped entry", gotOptIn.entry, gotOptIn.ok)
		}
		gotDefault := <-defaultRes
		if gotDefault.ok || gotDefault.entry != nil {
			t.Fatalf("non-opted-in shared warmup waiter accepted stripped entry: (%v, %v)", gotDefault.entry, gotDefault.ok)
		}
		if nonOptInValidatorCalls.Load() != 0 {
			t.Fatalf("non-opted-in validator was invoked %d times during shared warmup", nonOptInValidatorCalls.Load())
		}

		// Later memory hit paths must also refuse the stripped entry.
		if m.HasFreshCache([]SourceSpec{specDefault}, time.Now(), time.Hour) {
			t.Fatal("HasFreshCache reported stripped memory entry fresh to non-opted-in caller")
		}
		if e, ok := m.warmGuide(t.Context(), specDefault); ok || e != nil {
			t.Fatalf("warmGuide memory hit served stripped entry to non-opted-in caller: (%v, %v)", e, ok)
		}
		specNoValidator := SourceSpec{URL: feedURL, Kind: formatXMLTV}
		if e, ok := m.warmGuide(t.Context(), specNoValidator); ok || e != nil {
			t.Fatalf("warmGuide memory hit served stripped entry to non-opted-in caller with nil ValidateHops: (%v, %v)", e, ok)
		}
		if nonOptInValidatorCalls.Load() != 0 {
			t.Fatalf("non-opted-in validator was invoked %d times on stripped memory entry", nonOptInValidatorCalls.Load())
		}

		// loadGuide/Lookup by a non-opted-in caller must bypass the stripped
		// memory entry and refetch fresh from the server.
		m.warmDiskHook = nil
		res := m.Lookup(t.Context(), server.Client(), ch, []SourceSpec{specDefault}, time.Now())
		if len(res.Programs) == 0 || res.Programs[0].Title != "FreshFromNetwork" {
			t.Fatalf("non-opted-in lookup after memory warmup = %+v, want FreshFromNetwork", res)
		}
		if hits.Load() != 1 {
			t.Fatalf("network hits = %d, want 1 (must not serve stripped memory entry)", hits.Load())
		}
		if nonOptInValidatorCalls.Load() != 0 {
			t.Fatalf("non-opted-in validator was invoked %d times on stripped hops", nonOptInValidatorCalls.Load())
		}
		m.waitDiskWrites()
	})

	t.Run("shared load waiter", func(t *testing.T) {
		hits.Store(0)
		dir, key := seedStrippedDisk(t)
		m := NewManager(dir, time.Hour)

		entered := make(chan struct{})
		release := make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		releaseWarm := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseWarm()
		m.warmDiskHook = func() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}

		specOptIn := SourceSpec{
			URL:                       feedURL,
			Kind:                      formatXMLTV,
			ValidateHopsCanonicalOnly: true,
			ValidateHops: func(got map[string]string) bool {
				return len(got) == 1 && got[route] == ""
			},
		}
		var nonOptInValidatorCalls atomic.Int32
		specDefault := SourceSpec{
			URL:  feedURL,
			Kind: formatXMLTV,
			ValidateHops: func(got map[string]string) bool {
				nonOptInValidatorCalls.Add(1)
				return true
			},
		}

		type loadResult struct {
			entry  *guideEntry
			cached bool
			err    error
		}
		optInRes := make(chan loadResult, 1)
		go func() {
			e, cached, err := m.loadGuide(t.Context(), server.Client(), specOptIn)
			optInRes <- loadResult{e, cached, err}
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("opted-in load never reached warmDiskHook")
		}

		defaultRes := make(chan loadResult, 1)
		go func() {
			e, cached, err := m.loadGuide(t.Context(), server.Client(), specDefault)
			defaultRes <- loadResult{e, cached, err}
		}()

		// Wait until the non-opted-in caller joins the active load flight.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			m.mu.Lock()
			joined := m.flights[key] != nil && m.flights[key].waiters >= 2
			m.mu.Unlock()
			if joined {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		releaseWarm()

		gotOptIn := <-optInRes
		if gotOptIn.err != nil || !gotOptIn.cached || gotOptIn.entry == nil || !gotOptIn.entry.hopsStripped {
			t.Fatalf("opted-in load = (%v, cached=%v, err=%v), want cached stripped entry", gotOptIn.entry, gotOptIn.cached, gotOptIn.err)
		}
		gotDefault := <-defaultRes
		if gotDefault.err != nil || gotDefault.cached || gotDefault.entry == nil || gotDefault.entry.hopsStripped {
			t.Fatalf("non-opted-in shared load waiter = (%v, cached=%v, err=%v), want fresh network fetch", gotDefault.entry, gotDefault.cached, gotDefault.err)
		}
		if hits.Load() != 1 {
			t.Fatalf("network hits = %d, want 1", hits.Load())
		}
		if nonOptInValidatorCalls.Load() != 0 {
			t.Fatalf("non-opted-in validator was invoked %d times on stripped hops", nonOptInValidatorCalls.Load())
		}
		m.waitDiskWrites()
	})
}

// TestWave5TwoManagerSharedReadLockPreventsTornGuideAndPolicy proves that
// hasFreshDiskGuide never waits on a busy writer (it reports a cache miss
// instead), that readDisk holds the shared cross-process directory lock across
// sidecar inspection and guide open (preventing torn reads across Managers),
// and that both release the lock before invoking ValidateHops.
func TestWave5TwoManagerSharedReadLockPreventsTornGuideAndPolicy(t *testing.T) {
	dir := t.TempDir()
	writer := NewManager(dir, time.Hour)
	reader := NewManager(dir, time.Hour)

	feedURL := "https://guide.example.com/epg.xml"
	spec := SourceSpec{URL: feedURL, Kind: formatXMLTV}
	key := guideCacheKey(spec)

	// Seed Publication 1: Old guide with no hop sidecar.
	stagedOld := filepath.Join(dir, "seed-old")
	if err := os.WriteFile(stagedOld, []byte(round58Guide("OldShow")), 0o600); err != nil {
		t.Fatal(err)
	}
	writer.publishCacheFilesLocked(key, stagedOld, feedURL, nil, false)

	// Pause Publication 2 right after replacing .hops with the new proxy policy
	// and before replacing the guide file itself.
	inPublish := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releasePublish := func() { releaseOnce.Do(func() { close(release) }) }
	defer releasePublish()
	writer.publishHook = func() {
		close(inPublish)
		<-release
	}

	const newProxy = "http://proxy.example:3128"
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		stagedNew := filepath.Join(dir, "seed-new")
		if err := os.WriteFile(stagedNew, []byte(round58Guide("NewShow")), 0o600); err != nil {
			return
		}
		writer.publishCacheFilesLocked(key, stagedNew, feedURL, map[string]string{feedURL: newProxy}, false)
	}()

	select {
	case <-inPublish:
	case <-time.After(5 * time.Second):
		t.Fatal("writer never reached publishHook")
	}

	var freshSawProxy atomic.Bool
	probeSpec := spec
	probeSpec.ValidateHops = func(hops map[string]string) bool {
		if hops[feedURL] == newProxy {
			freshSawProxy.Store(true)
		}
		return true
	}
	freshDone := make(chan bool, 1)
	go func() {
		freshDone <- reader.hasFreshDiskGuide(probeSpec, key, time.Now(), time.Hour, time.Hour)
	}()

	// The foreground freshness probe must not wait for the busy writer: it
	// reports a cache miss without inspecting the mid-transaction
	// (OldShow + new .hops) state.
	select {
	case got := <-freshDone:
		if got {
			t.Fatal("hasFreshDiskGuide completed mid-publication with true instead of reporting a cache miss")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hasFreshDiskGuide blocked on a held cache directory lock instead of reporting a cache miss")
	}
	if freshSawProxy.Load() {
		t.Fatal("hasFreshDiskGuide inspected mid-transaction hop metadata")
	}

	type readResult struct {
		guide *Guide
		hops  map[string]string
	}
	readDone := make(chan readResult, 1)
	go func() {
		g, hops, _ := reader.readDisk(t.Context(), spec, key)
		readDone <- readResult{g, hops}
	}()

	// A context-bearing disk read must still wait for the shared directory
	// lock instead of observing the mid-transaction guide/sidecar pair.
	select {
	case got := <-readDone:
		t.Fatalf("readDisk completed mid-publication with (%v, %v) instead of waiting for shared dir lock", got.guide, got.hops)
	case <-time.After(150 * time.Millisecond):
	}

	releasePublish()
	select {
	case <-writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not finish publication")
	}

	if !reader.hasFreshDiskGuide(probeSpec, key, time.Now(), time.Hour, time.Hour) || !freshSawProxy.Load() {
		t.Fatalf("post-publication hasFreshDiskGuide false or missed proxy policy, sawProxy = %v", freshSawProxy.Load())
	}
	gotRead := <-readDone
	if gotRead.guide == nil || len(gotRead.guide.ProgramsByChannel["c1"]) != 1 || gotRead.guide.ProgramsByChannel["c1"][0].Title != "NewShow" {
		t.Fatalf("readDisk guide = %+v, want NewShow", gotRead.guide)
	}
	if gotRead.hops[feedURL] != newProxy {
		t.Fatalf("readDisk hops = %v, want %q", gotRead.hops, newProxy)
	}

	// Verify neither hasFreshDiskGuide nor readDisk holds the directory lock
	// when invoking ValidateHops: a writer mutation on the second Manager inside
	// ValidateHops must not deadlock.
	writer.publishHook = nil
	for _, via := range []string{"hasFreshDiskGuide", "readDisk"} {
		t.Run("lock released before ValidateHops/"+via, func(t *testing.T) {
			var called atomic.Bool
			checkSpec := spec
			checkSpec.ValidateHops = func(hops map[string]string) bool {
				called.Store(true)
				unlock, err := writer.lockCacheDirectory()
				if err != nil {
					t.Errorf("writer could not acquire exclusive dir lock inside ValidateHops: %v", err)
					return false
				}
				unlock()
				return true
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if via == "hasFreshDiskGuide" {
					if !reader.hasFreshDiskGuide(checkSpec, key, time.Now(), time.Hour, time.Hour) {
						t.Errorf("hasFreshDiskGuide returned false")
					}
				} else {
					if g, _, _ := reader.readDisk(t.Context(), checkSpec, key); g == nil {
						t.Errorf("readDisk returned nil")
					}
				}
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s held directory lock across ValidateHops (deadlocked)", via)
			}
			if !called.Load() {
				t.Fatalf("%s never called ValidateHops", via)
			}
		})
	}
}

// TestWave5StagingProtectedByDirectoryLockFromConcurrentClearCache proves that
// runLoad holds the exclusive directory lock across staging through publication
// so another Manager's ClearCache cannot remove the live scratch file.
func TestWave5StagingProtectedByDirectoryLockFromConcurrentClearCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, round58Guide("StagedShow"))
	}))
	defer server.Close()

	dir := t.TempDir()
	publisher := NewManager(dir, time.Hour)
	clearer := NewManager(dir, time.Hour)

	stagedCh := make(chan string, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseStage := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseStage()
	publisher.stageHook = func(staged string) {
		stagedCh <- staged
		<-release
	}

	spec := SourceSpec{URL: server.URL + "/epg.xml", Kind: formatXMLTV}
	res := publisher.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{spec}, time.Now())
	if len(res.Programs) == 0 {
		t.Fatalf("lookup failed: %+v", res)
	}

	var stagedPath string
	select {
	case stagedPath = <-stagedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher never reached stageHook")
	}
	if stagedPath == "" {
		t.Fatal("stageGuideCacheFile returned empty path")
	}

	clearDone := make(chan error, 1)
	go func() {
		clearDone <- clearer.ClearCache()
	}()

	// ClearCache on the second Manager must wait for publisher's directory lock
	// and must not delete the live staged scratch file.
	select {
	case err := <-clearDone:
		t.Fatalf("ClearCache ran concurrently with staging (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := os.Lstat(stagedPath); err != nil {
		t.Fatalf("live staged scratch file disappeared while directory lock was held: %v", err)
	}

	releaseStage()
	publisher.waitDiskWrites()
	select {
	case err := <-clearDone:
		if err != nil {
			t.Fatalf("ClearCache failed after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ClearCache did not finish after publisher released directory lock")
	}
}

// TestWave5CacheOperationsFailClosedWhenDirectoryLockFails proves disk
// mutations and reads fail closed (never silently falling back to a local-only
// mutex) when the OS advisory lock file cannot be acquired.
func TestWave5CacheOperationsFailClosedWhenDirectoryLockFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, round58Guide("MemOnlyShow"))
	}))
	defer server.Close()

	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	existingSpec := SourceSpec{URL: "https://existing.example.com/epg.xml", Kind: formatXMLTV}
	existingKey := guideCacheKey(existingSpec)
	existingGuide := filepath.Join(dir, existingKey)
	if err := os.WriteFile(existingGuide, []byte(round58Guide("Existing")), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyHops := `{"https://existing.example.com/epg.xml?token=secret":""}`
	if err := os.WriteFile(existingGuide+hopsSuffix, []byte(legacyHops), 0o600); err != nil {
		t.Fatal(err)
	}

	// Block OS advisory lock acquisition by placing a directory at the lock path.
	if err := os.Mkdir(filepath.Join(dir, cacheDirLockName), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := m.ClearCache(); err == nil {
		t.Fatal("ClearCache succeeded despite OS directory lock failure")
	}
	if err := m.DeleteCacheEntry(existingKey); err == nil {
		t.Fatal("DeleteCacheEntry succeeded despite OS directory lock failure")
	}
	m.purgeLegacyHopsEntry(existingKey)

	// Existing disk files must remain completely untouched.
	for _, p := range []string{existingGuide, existingGuide + hopsSuffix} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("disk file %q was modified despite lock failure: %v", p, err)
		}
	}

	// Readers must fail closed when the shared lock cannot be acquired.
	if m.hasFreshDiskGuide(existingSpec, existingKey, time.Now(), time.Hour, time.Hour) {
		t.Fatal("hasFreshDiskGuide succeeded despite OS directory lock failure")
	}
	if g, _, _ := m.readDisk(t.Context(), existingSpec, existingKey); g != nil {
		t.Fatal("readDisk succeeded despite OS directory lock failure")
	}

	// A network load must still succeed in memory while staying memory-only.
	newSpec := SourceSpec{URL: server.URL + "/epg.xml", Kind: formatXMLTV}
	newKey := guideCacheKey(newSpec)
	res := m.Lookup(t.Context(), server.Client(), model.Channel{model.KeyName: "C1"}, []SourceSpec{newSpec}, time.Now())
	if len(res.Programs) == 0 || res.Programs[0].Title != "MemOnlyShow" {
		t.Fatalf("lookup with broken lock failed: %+v", res)
	}
	m.waitDiskWrites()
	if _, err := os.Lstat(filepath.Join(dir, newKey)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new guide was written to disk despite OS lock failure: %v", err)
	}

	// Nonexistent cache directory must still return nil without creating it.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	mMissing := NewManager(missingDir, time.Hour)
	if err := mMissing.ClearCache(); err != nil {
		t.Fatalf("ClearCache on nonexistent dir = %v, want nil", err)
	}
	if err := mMissing.DeleteCacheEntry(existingKey); err != nil {
		t.Fatalf("DeleteCacheEntry on nonexistent dir = %v, want nil", err)
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ClearCache/DeleteCacheEntry created missing cache dir: %v", err)
	}
}

// TestWave5PurgeAbortsSidecarRemovalOnNonNotExistGuideStatError proves that a
// non-ErrNotExist error while capturing the guide's file identity aborts the
// purge immediately and never removes policy sidecars, and that eager file
// identity capture detects replacements.
func TestWave5PurgeAbortsSidecarRemovalOnNonNotExistGuideStatError(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/epg.xml"}
	key := guideCacheKey(spec)
	guidePath := filepath.Join(dir, key)

	for name, content := range map[string]string{
		guidePath:                    round58Guide("Protected"),
		guidePath + hopsSuffix:       `{"https://guide.example.com/epg.xml?token=secret":""}`,
		guidePath + hopsBackupSuffix: `{"https://guide.example.com/epg.xml?token=old":""}`,
		guidePath + urlSuffix:        "https://guide.example.com/epg.xml",
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	m.testStatFileID = func(path string) (fileIdentity, bool, error) {
		if path == guidePath {
			return fileIdentity{}, false, os.ErrPermission
		}
		return captureFileIdentity(path)
	}

	m.purgeLegacyHopsEntry(key)
	for _, p := range []string{guidePath, guidePath + hopsSuffix, guidePath + hopsBackupSuffix, guidePath + urlSuffix} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("file %q was removed despite non-NotExist guide stat failure: %v", p, err)
		}
	}

	// Simulate guide replacement between initial snapshot and removal check:
	// purge must also abort and preserve all files.
	altPath := filepath.Join(dir, "alt-identity-file")
	if err := os.WriteFile(altPath, []byte("alt"), 0o600); err != nil {
		t.Fatal(err)
	}
	altID, altPresent, altErr := captureFileIdentity(altPath)
	if altErr != nil || !altPresent {
		t.Fatalf("captureFileIdentity(alt) = (%+v, %v, %v)", altID, altPresent, altErr)
	}
	var guideStatCalls atomic.Int32
	m.testStatFileID = func(path string) (fileIdentity, bool, error) {
		id, present, err := captureFileIdentity(path)
		if err != nil || !present || path != guidePath {
			return id, present, err
		}
		if guideStatCalls.Add(1) > 1 {
			return altID, true, nil
		}
		return id, true, nil
	}
	m.purgeLegacyHopsEntry(key)
	for _, p := range []string{guidePath, guidePath + hopsSuffix, guidePath + hopsBackupSuffix, guidePath + urlSuffix} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("file %q was removed after guide identity changed: %v", p, err)
		}
	}

	// Direct check of captureFileIdentity on real files.
	probe := filepath.Join(dir, "identity-probe")
	if _, present, err := captureFileIdentity(probe); err != nil || present {
		t.Fatalf("missing path captureFileIdentity = (present=%v, err=%v), want (false, nil)", present, err)
	}
	if err := os.WriteFile(probe, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	id1, present, err := captureFileIdentity(probe)
	if err != nil || !present {
		t.Fatalf("first captureFileIdentity = (%v, %v, %v)", id1, present, err)
	}
	tmp := filepath.Join(dir, "identity-probe-v2")
	if err := os.WriteFile(tmp, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, probe); err != nil {
		t.Fatal(err)
	}
	id2, present, err := captureFileIdentity(probe)
	if err != nil || !present {
		t.Fatalf("second captureFileIdentity = (%v, %v, %v)", id2, present, err)
	}
	if id1 == id2 {
		t.Fatalf("captureFileIdentity did not distinguish replaced files: %+v == %+v", id1, id2)
	}
}

// TestWave5ListCacheEntriesNeverExposesAllowlistedQueryCredentials proves that
// ListCacheEntries applies diskURLSidecar to both memory-only entries and disk
// entries whose .url sidecar is missing or unusable, never leaking query
// credentials under display-allowlisted parameters such as ?id=secret.
func TestWave5ListCacheEntriesNeverExposesAllowlistedQueryCredentials(t *testing.T) {
	const secret = "super-secret-id"
	const cleanFeed = "https://guide.example.com/epg.xml"
	rawFeed := cleanFeed + "?id=" + secret + "&token=other"

	t.Run("memory-only entry", func(t *testing.T) {
		m := NewManager("", time.Hour)
		key := guideCacheKey(SourceSpec{URL: rawFeed})
		m.entries[key] = &guideEntry{
			guide: &Guide{SourceURL: rawFeed, LoadedAt: time.Now()},
		}
		entries := m.ListCacheEntries()
		if len(entries) != 1 {
			t.Fatalf("entries = %+v, want 1", entries)
		}
		if entries[0].SourceURL != cleanFeed {
			t.Fatalf("memory-only SourceURL = %q, want %q", entries[0].SourceURL, cleanFeed)
		}
		if strings.Contains(entries[0].SourceURL, secret) || strings.Contains(entries[0].SourceURL, "id=") {
			t.Fatalf("memory-only SourceURL leaked query credential: %q", entries[0].SourceURL)
		}
	})

	t.Run("disk entry with missing .url falls back to sanitized memory URL", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, time.Hour)
		key := guideCacheKey(SourceSpec{URL: rawFeed})
		if err := os.WriteFile(filepath.Join(dir, key), []byte(round58Guide("Disk")), 0o600); err != nil {
			t.Fatal(err)
		}
		m.entries[key] = &guideEntry{
			guide: &Guide{SourceURL: rawFeed, LoadedAt: time.Now()},
		}
		entries := m.ListCacheEntries()
		if len(entries) != 1 {
			t.Fatalf("entries = %+v, want 1", entries)
		}
		if entries[0].SourceURL != cleanFeed {
			t.Fatalf("disk fallback SourceURL = %q, want %q", entries[0].SourceURL, cleanFeed)
		}
		if strings.Contains(entries[0].SourceURL, secret) || strings.Contains(entries[0].SourceURL, "id=") {
			t.Fatalf("disk fallback SourceURL leaked query credential: %q", entries[0].SourceURL)
		}
	})

	t.Run("disk entry with corrupt .url and unusable memory URL falls back to cache key", func(t *testing.T) {
		dir := t.TempDir()
		m := NewManager(dir, time.Hour)
		key := guideCacheKey(SourceSpec{URL: rawFeed})
		if err := os.WriteFile(filepath.Join(dir, key), []byte(round58Guide("Disk")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, key+urlSuffix), []byte("ftp://user:pass@guide.example.com/epg.xml?id="+secret), 0o600); err != nil {
			t.Fatal(err)
		}
		m.entries[key] = &guideEntry{
			guide: &Guide{SourceURL: "ftp://user:pass@guide.example.com/epg.xml?id=" + secret, LoadedAt: time.Now()},
		}
		entries := m.ListCacheEntries()
		if len(entries) != 1 {
			t.Fatalf("entries = %+v, want 1", entries)
		}
		if entries[0].SourceURL != key {
			t.Fatalf("unusable URL fallback SourceURL = %q, want opaque cache key %q", entries[0].SourceURL, key)
		}
	})
}
