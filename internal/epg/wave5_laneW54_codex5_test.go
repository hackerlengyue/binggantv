package epg

// Codex Review #5 regression tests for internal/epg:
//   - a foreground freshness probe must not block on a busy cache writer,
//     and a canceled disk warmup must stop waiting for the directory lock;
//   - a hop route rewritten by the disk contract (mixed-case host) must
//     require the ValidateHopsCanonicalOnly opt-in;
//   - a per-request http.Client.Timeout must still fall through to the next
//     channel alias and to the XMLTV fallback while the lookup ctx is live;
//   - a v2 hop sidecar whose encoded envelope exceeds the reader's cap must
//     never be published, even when its bare JSON fits.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

func codex5WriteGuide(t *testing.T, dir, key string) string {
	t.Helper()
	path := filepath.Join(dir, key)
	if err := os.WriteFile(path, []byte(round58Guide("Codex5")), 0o600); err != nil {
		t.Fatalf("write guide: %v", err)
	}
	return path
}

// TestCodex5FreshnessProbeDoesNotBlockOnBusyWriter proves HasFreshCache
// reports a cache miss immediately instead of waiting on a cache directory
// exclusively locked by another writer (cross-process) or by a process-local
// cache mutation.
func TestCodex5FreshnessProbeDoesNotBlockOnBusyWriter(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/guide.xml"}
	key := guideCacheKey(spec)
	codex5WriteGuide(t, dir, key)

	unlockOS, err := lockCacheDir(dir)
	if err != nil {
		t.Fatalf("hold exclusive cache directory lock: %v", err)
	}
	defer unlockOS()

	osResult := make(chan bool, 1)
	go func() {
		osResult <- m.HasFreshCache([]SourceSpec{spec}, time.Now(), time.Hour)
	}()
	select {
	case fresh := <-osResult:
		if fresh {
			t.Fatal("HasFreshCache reported a fresh guide while a writer held the directory lock")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HasFreshCache blocked on a held cross-process cache directory lock")
	}

	rw := cacheDirMutex(dir)
	rw.Lock()
	memResult := make(chan bool, 1)
	go func() {
		memResult <- m.HasFreshCache([]SourceSpec{spec}, time.Now(), time.Hour)
	}()
	select {
	case fresh := <-memResult:
		if fresh {
			t.Fatal("HasFreshCache reported a fresh guide while a process-local writer held the cache mutex")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HasFreshCache blocked on the process-local cache directory mutex")
	}
	rw.Unlock()

	m.diskMu.Lock()
	diskResult := make(chan bool, 1)
	go func() {
		diskResult <- m.HasFreshCache([]SourceSpec{spec}, time.Now(), time.Hour)
	}()
	select {
	case fresh := <-diskResult:
		if fresh {
			t.Fatal("HasFreshCache reported a fresh guide while a disk mutation held the mutation lock")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HasFreshCache blocked on an in-progress disk mutation")
	}
	m.diskMu.Unlock()
}

// TestCodex5CanceledWarmupStopsWaitingForCacheDirLock proves a disk warmup
// whose waiters have all gone away gives up on the directory lock and releases
// its shared parse slot instead of parking behind a writer forever.
func TestCodex5CanceledWarmupStopsWaitingForCacheDirLock(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	m.warmSem = make(chan struct{}, 1)
	spec := SourceSpec{URL: "https://guide.example.com/warmup.xml"}
	key := guideCacheKey(spec)
	codex5WriteGuide(t, dir, key)

	unlockOS, err := lockCacheDir(dir)
	if err != nil {
		t.Fatalf("hold exclusive cache directory lock: %v", err)
	}
	defer unlockOS()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	callerDone := make(chan struct{})
	go func() {
		defer close(callerDone)
		_, _ = m.warmFromDisk(ctx, spec, key)
	}()

	// Wait until the warmup goroutine holds the only parse slot, so canceling
	// below is guaranteed to interrupt its wait for the directory lock.
	deadline := time.Now().Add(3 * time.Second)
	for busy := false; !busy; {
		select {
		case m.warmSem <- struct{}{}:
			<-m.warmSem
			if time.Now().After(deadline) {
				t.Fatal("disk warmup never took a parse slot")
			}
			time.Sleep(time.Millisecond)
		default:
			busy = true
		}
	}

	cancel()
	select {
	case <-callerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("warmFromDisk caller did not return after cancellation")
	}
	select {
	case m.warmSem <- struct{}{}:
		<-m.warmSem
	case <-time.After(3 * time.Second):
		t.Fatal("canceled disk warmup kept its parse slot while blocked on the cache directory lock")
	}
}

// TestCodex5RewrittenHopRequiresCanonicalOptIn proves that lowercasing a
// query-free hop's host is recorded as a rewrite. A validator that recognizes
// the persisted spelling must therefore still require
// ValidateHopsCanonicalOnly before the entry can be served.
func TestCodex5RewrittenHopRequiresCanonicalOptIn(t *testing.T) {
	const raw = "http://EPG.Example.TEST/guide.xml"
	const canonical = "http://epg.example.test/guide.xml"

	key, stripped, ok := diskHopKeyChecked(raw)
	if !ok || key != canonical {
		t.Fatalf("diskHopKeyChecked(%q) = (%q, %v, %v), want (%q, _, true)", raw, key, stripped, ok, canonical)
	}
	if !stripped {
		t.Fatalf("diskHopKeyChecked(%q) did not record the host rewrite", raw)
	}

	// Without the opt-in the rewritten route must never be persisted.
	if clean, _, ok := hopsForDisk(map[string]string{raw: ""}, false); ok || clean != nil {
		t.Fatalf("non-opted-in publication accepted a rewritten hop: %v", clean)
	}
	// A route whose persisted spelling is byte-identical is still verbatim.
	if clean, stripped, ok := hopsForDisk(map[string]string{canonical: ""}, false); !ok || stripped || clean[canonical] != "" {
		t.Fatalf("verbatim hop = (%v, stripped=%v, ok=%v), want it persisted unchanged", clean, stripped, ok)
	}

	// End-to-end: an opted-in writer persists the lowercased route marked
	// stripped, and a default reader whose validator matches that spelling
	// still refuses to serve it without the same opt-in.
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	cacheKey := cachePrefix + strings.Repeat("e", 64) + cacheSuffix
	staged := filepath.Join(dir, "codex5-staged-guide")
	if err := os.WriteFile(staged, []byte(round58Guide("Rewritten")), 0o600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(cacheKey, staged, raw, map[string]string{raw: ""}, true)

	data, err := os.ReadFile(filepath.Join(dir, cacheKey+hopsSuffix))
	if err != nil {
		t.Fatalf("hop sidecar: %v", err)
	}
	var sidecar hopsSidecarFile
	if err := json.Unmarshal(data, &sidecar); err != nil {
		t.Fatalf("hop sidecar JSON: %v", err)
	}
	if !sidecar.Stripped {
		t.Fatalf("sidecar did not record the host rewrite: %s", data)
	}
	if decision, present := sidecar.Hops[canonical]; !present || decision != "" {
		t.Fatalf("sidecar hops = %v, want canonical route %q", sidecar.Hops, canonical)
	}

	validate := func(hops map[string]string) bool {
		decision, present := hops[canonical]
		return present && decision == ""
	}
	specDefault := SourceSpec{URL: raw, ValidateHops: validate}
	if guide, _, _ := m.readDisk(t.Context(), specDefault, cacheKey); guide != nil {
		t.Fatal("default caller served a hop entry whose route spelling was rewritten")
	}
	if m.hasFreshDiskGuide(specDefault, cacheKey, time.Now(), time.Hour, time.Hour) {
		t.Fatal("default caller reported a hop entry with a rewritten route fresh")
	}

	specOptIn := SourceSpec{URL: raw, ValidateHopsCanonicalOnly: true, ValidateHops: validate}
	guide, hops, stripped := m.readDisk(t.Context(), specOptIn, cacheKey)
	if guide == nil || !stripped || hops[canonical] != "" {
		t.Fatalf("opted-in caller rejected the declared canonical route: guide=%v hops=%v stripped=%v", guide, hops, stripped)
	}
}

// TestCodex5PerRequestTimeoutFallsThrough proves a request that times out via
// http.Client.Timeout while the lookup ctx stays live does not terminate the
// lookup: the next channel alias and the XMLTV fallback are still queried.
func TestCodex5PerRequestTimeoutFallsThrough(t *testing.T) {
	t.Run("next alias", func(t *testing.T) {
		var alpha, beta atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("ch") {
			case "Alpha":
				alpha.Add(1)
				<-r.Context().Done()
			case "Beta":
				beta.Add(1)
				fmt.Fprintf(w, `{"date":%q,"epg_data":[{"start":"00:00","end":"23:59","title":"Alias Two"}]}`,
					r.URL.Query().Get("date"))
			default:
				beta.Add(1)
				http.Error(w, "unexpected channel alias", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		client := server.Client()
		client.Timeout = 80 * time.Millisecond
		m := NewManager("", time.Hour)
		now := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
		ch := model.Channel{model.KeyTvgName: "Alpha", model.KeyName: "Beta"}
		got := m.Lookup(t.Context(), client, ch, []SourceSpec{{URL: server.URL, Kind: formatDIYP}}, now)
		if !got.UsedDIYP || got.Current == nil || got.Current.Title != "Alias Two" {
			t.Fatalf("lookup did not fall through to alias #2: programs=%d current=%v attempts=%+v",
				len(got.Programs), got.Current, got.Attempts)
		}
		if alpha.Load() == 0 || beta.Load() == 0 {
			t.Fatalf("requests: alpha=%d beta=%d, want both aliases queried", alpha.Load(), beta.Load())
		}
	})

	t.Run("xmltv fallback", func(t *testing.T) {
		var diypRequests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ch") != "" {
				diypRequests.Add(1)
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, round58Guide("Fallback"))
		}))
		defer server.Close()

		client := server.Client()
		client.Timeout = 80 * time.Millisecond
		m := NewManager("", time.Hour)
		now := time.Date(2026, 11, 28, 12, 30, 0, 0, time.UTC)
		// An extensionless endpoint is probed as DIYP first and must still be
		// able to fall back to XMLTV after a per-request timeout.
		got := m.Lookup(t.Context(), client, model.Channel{model.KeyName: "C1"},
			[]SourceSpec{{URL: server.URL}}, now)
		if diypRequests.Load() == 0 {
			t.Fatal("lookup never probed the DIYP endpoint")
		}
		if got.Current == nil || got.Current.Title != "Fallback" {
			t.Fatalf("lookup did not fall back to XMLTV: programs=%d current=%v attempts=%+v",
				len(got.Programs), got.Current, got.Attempts)
		}
	})
}

// codex5OversizedEnvelopeHops builds a hop map whose bare JSON fits the
// sidecar read cap but whose versioned envelope exceeds it. Two long canonical
// keys keep the test O(1) while still exercising the exact encoded size.
func codex5OversizedEnvelopeHops(t *testing.T) map[string]string {
	t.Helper()
	envelopeOf := func(hops map[string]string) int {
		data, err := marshalHopsSidecar(hops, false)
		if err != nil {
			t.Fatalf("marshal hop sidecar: %v", err)
		}
		return len(data)
	}
	// overhead is the bytes the v2 envelope adds around the bare map.
	overhead := envelopeOf(map[string]string{}) - len("{}")
	bareTarget := maxEPGSidecarBytes + 16 - overhead
	// A two-entry bare map encodes as 2 braces + (key+5)*2 + one comma.
	keyBytes := bareTarget - 13
	const prefix = "http://hop.example/"
	if keyBytes < 2*(len(prefix)+1) {
		t.Fatalf("unexpected sidecar overhead %d", overhead)
	}
	first := prefix + strings.Repeat("a", keyBytes/2-len(prefix))
	second := prefix + strings.Repeat("b", keyBytes-keyBytes/2-len(prefix))
	hops := map[string]string{first: "", second: ""}

	envelope := envelopeOf(hops)
	bare, err := json.Marshal(hops)
	if err != nil {
		t.Fatalf("marshal bare hops: %v", err)
	}
	if envelope <= maxEPGSidecarBytes {
		t.Fatalf("test premise: envelope is %d bytes, want over the %d-byte cap", envelope, maxEPGSidecarBytes)
	}
	if len(bare) > maxEPGSidecarBytes {
		t.Fatalf("test premise: bare map is %d bytes, want within the %d-byte cap", len(bare), maxEPGSidecarBytes)
	}
	return hops
}

// TestCodex5OversizedSidecarIsNeverPublished proves publication refuses a hop
// map whose v2 envelope exceeds the reader's limit before touching any
// committed file, keeping the guide memory-only and the previous cache intact.
func TestCodex5OversizedSidecarIsNeverPublished(t *testing.T) {
	hops := codex5OversizedEnvelopeHops(t)
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	key := cachePrefix + strings.Repeat("f", 64) + cacheSuffix
	guidePath := filepath.Join(dir, key)

	const existingGuide = "existing-valid-guide"
	if err := os.WriteFile(guidePath, []byte(existingGuide), 0o600); err != nil {
		t.Fatal(err)
	}
	existingHops, err := marshalHopsSidecar(map[string]string{"http://old.example/guide.xml": ""}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guidePath+hopsSuffix, existingHops, 0o600); err != nil {
		t.Fatal(err)
	}

	staged := filepath.Join(dir, "codex5-oversized-staged")
	if err := os.WriteFile(staged, []byte(round58Guide("Oversized")), 0o600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(key, staged, "https://guide.example.com/oversized.xml", hops, false)

	if _, err := os.Lstat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged guide was not removed: %v", err)
	}
	if data, err := os.ReadFile(guidePath); err != nil || string(data) != existingGuide {
		t.Fatalf("existing guide was clobbered: %q, %v", data, err)
	}
	if data, err := os.ReadFile(guidePath + hopsSuffix); err != nil || !bytes.Equal(data, existingHops) {
		t.Fatalf("existing hop sidecar was clobbered (%d bytes, %v)", len(data), err)
	}
}
