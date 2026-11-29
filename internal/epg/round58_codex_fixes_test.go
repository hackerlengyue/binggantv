package epg

// Round58 Codex sign-off fixes: concurrent disk warmups must coalesce and stay
// bounded, a cache clear must survive a racing warmup, and XMLTV parsing must
// treat non-seekable *os.File pipes and offset readers correctly.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// round58CodexSeedCacheFile writes one guide directly into the manager cache dir
// so a warm lookup finds it on disk without any network access.
func round58CodexSeedCacheFile(t *testing.T, dir string, spec SourceSpec, feed string) string {
	t.Helper()
	key := guideCacheKey(spec)
	if err := os.WriteFile(filepath.Join(dir, key), []byte(feed), 0o600); err != nil {
		t.Fatalf("write cached guide: %v", err)
	}
	return key
}

// TestRound58CodexWarmDiskCoalescesConcurrentLookups reproduces P0-5: N lookups
// for the same disk-cached guide must parse it once and share one entry.
func TestRound58CodexWarmDiskCoalescesConcurrentLookups(t *testing.T) {
	dir := t.TempDir()
	spec := SourceSpec{URL: "https://epg.example/coalesce.xml"}
	key := round58CodexSeedCacheFile(t, dir, spec, round58Guide("Coalesced"))

	mgr := NewManager(dir, time.Hour)
	var parses atomic.Int64
	parsed := make(chan struct{}, 1)
	release := make(chan struct{})
	mgr.warmDiskHook = func() {
		parses.Add(1)
		parsed <- struct{}{}
		<-release
	}

	const callers = 16
	entries := make([]*guideEntry, callers)
	oks := make([]bool, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Go(func() {
			<-start
			entries[i], oks[i] = mgr.warmGuide(t.Context(), spec)
		})
	}
	close(start)

	// Wait until every caller has joined the single in-flight warmup; only then
	// release the parse, so no caller can take the published fast path instead.
	deadline := time.Now().Add(10 * time.Second)
	for {
		mgr.mu.Lock()
		joined := 0
		if warm := mgr.warmups[key]; warm != nil {
			joined = warm.waiters
		}
		mgr.mu.Unlock()
		if joined == callers {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d/%d lookups joined the in-flight warmup", joined, callers)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-parsed:
	case <-time.After(10 * time.Second):
		t.Fatal("disk warmup never parsed the cached guide")
	}
	if got := parses.Load(); got != 1 {
		t.Fatalf("warmup parses while coalesced = %d, want 1", got)
	}
	close(release)
	wg.Wait()

	if got := parses.Load(); got != 1 {
		t.Fatalf("%d concurrent lookups parsed the cached guide %d times, want 1", callers, got)
	}
	for i := range entries {
		if !oks[i] || entries[i] == nil {
			t.Fatalf("lookup %d = %v, %t", i, entries[i], oks[i])
		}
		if entries[i] != entries[0] {
			t.Fatalf("lookup %d returned a separately parsed entry", i)
		}
		if programs := entries[i].guide.ProgramsByChannel["c1"]; len(programs) != 1 || programs[0].Title != "Coalesced" {
			t.Fatalf("lookup %d guide = %+v", i, entries[i].guide.ProgramsByChannel)
		}
	}
	mgr.mu.Lock()
	cached := mgr.entries[key]
	mgr.mu.Unlock()
	if cached != entries[0] {
		t.Fatal("coalesced guide was not published to the memory cache")
	}
}

// TestRound58CodexWarmDiskParsesAreBounded verifies the semaphore that keeps
// simultaneous misses on different guides from building all their indexes at
// once.
func TestRound58CodexWarmDiskParsesAreBounded(t *testing.T) {
	dir := t.TempDir()
	const keys = 8
	specs := make([]SourceSpec, keys)
	for i := range specs {
		specs[i] = SourceSpec{URL: fmt.Sprintf("https://epg.example/bounded-%d.xml", i)}
		round58CodexSeedCacheFile(t, dir, specs[i], round58Guide(fmt.Sprintf("Guide %d", i)))
	}

	mgr := NewManager(dir, time.Hour)
	var inflight, peak atomic.Int64
	entered := make(chan struct{}, keys)
	release := make(chan struct{})
	mgr.warmDiskHook = func() {
		cur := inflight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		inflight.Add(-1)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, spec := range specs {
		wg.Go(func() {
			<-start
			if entry, ok := mgr.warmGuide(t.Context(), spec); !ok || entry == nil {
				t.Errorf("warm guide for %s = %v, %t", spec.URL, entry, ok)
			}
		})
	}
	close(start)

	for i := 0; i < maxConcurrentWarmParses; i++ {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of the expected %d warm parses started", i, maxConcurrentWarmParses)
		}
	}
	// While the semaphore slots are held, no further lookups may start parsing.
	select {
	case <-entered:
		close(release)
		t.Fatalf("more than %d disk warmups parsed at once", maxConcurrentWarmParses)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	wg.Wait()

	if got := peak.Load(); got > maxConcurrentWarmParses {
		t.Fatalf("peak concurrent warm parses = %d, want <= %d", got, maxConcurrentWarmParses)
	}
}

// TestRound58CodexClearDuringWarmupDiscardsGuide reproduces P1-2: a clear that
// runs while a disk warmup parses must not be undone by that warmup inserting
// the cleared guide into the memory cache afterwards.
func TestRound58CodexClearDuringWarmupDiscardsGuide(t *testing.T) {
	dir := t.TempDir()
	spec := SourceSpec{URL: "https://epg.example/clear-race.xml"}
	key := round58CodexSeedCacheFile(t, dir, spec, round58Guide("Cleared"))

	mgr := NewManager(dir, time.Hour)
	parsed := make(chan struct{}, 1)
	release := make(chan struct{})
	mgr.warmDiskHook = func() {
		parsed <- struct{}{}
		<-release
	}

	type warmResult struct {
		entry *guideEntry
		ok    bool
	}
	done := make(chan warmResult, 1)
	go func() {
		entry, ok := mgr.warmGuide(context.Background(), spec)
		done <- warmResult{entry: entry, ok: ok}
	}()

	select {
	case <-parsed:
	case <-time.After(10 * time.Second):
		t.Fatal("warmup never parsed the cached guide")
	}
	// The guide is parsed but not yet published: clearing now must win.
	if err := mgr.ClearCache(); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("warmup did not finish")
	}

	mgr.mu.Lock()
	_, cached := mgr.entries[key]
	mgr.mu.Unlock()
	if cached {
		t.Fatal("guide cleared during warmup was reinserted into the memory cache")
	}
	if entry, ok := mgr.warmGuide(context.Background(), spec); ok || entry != nil {
		t.Fatalf("cleared guide is still reachable from the warm path: %v, %t", entry, ok)
	}
}

// TestRound58CodexParseXMLTVPipeRecovers reproduces P1-3: an os.Pipe is an
// *os.File (io.ReadSeeker) whose Seek fails with ESPIPE, so a malformed feed on
// it must still take the replay path and recover like a strings.Reader.
func TestRound58CodexParseXMLTVPipeRecovers(t *testing.T) {
	want, err := ParseXMLTV(strings.NewReader(round58MalformedFeed))
	if err != nil {
		t.Fatalf("ParseXMLTV(strings.Reader): %v", err)
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	if _, err := pr.Seek(0, io.SeekCurrent); err == nil {
		t.Skip("os.Pipe is seekable on this platform")
	}

	writeErr := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, round58MalformedFeed)
		_ = pw.Close()
		writeErr <- err
	}()

	got, err := ParseXMLTV(pr)
	if err != nil {
		t.Fatalf("ParseXMLTV(pipe): %v", err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write malformed feed into pipe: %v", err)
	}

	if len(got.Channels) != 1 || got.Channels[0].ID != "one" || len(got.Channels[0].Names) != 2 {
		t.Fatalf("pipe channels = %+v, want %+v", got.Channels, want.Channels)
	}
	gotPrograms, wantPrograms := got.ProgramsByChannel["one"], want.ProgramsByChannel["one"]
	if len(gotPrograms) != 2 || len(wantPrograms) != 2 {
		t.Fatalf("pipe programmes = %d, want %d", len(gotPrograms), len(wantPrograms))
	}
	for i := range wantPrograms {
		if gotPrograms[i].Title != wantPrograms[i].Title ||
			gotPrograms[i].Desc != wantPrograms[i].Desc ||
			!gotPrograms[i].Start.Equal(wantPrograms[i].Start) {
			t.Fatalf("pipe programme[%d] = %+v, want %+v", i, gotPrograms[i], wantPrograms[i])
		}
	}
}

// TestRound58CodexParseXMLTVSeeksToStartPosition verifies the lenient fallback
// rewinds a seekable reader to where the feed began, not to absolute offset 0.
func TestRound58CodexParseXMLTVSeeksToStartPosition(t *testing.T) {
	const prefix = `<tv><channel id="prefix"><display-name>Prefix</display-name></channel>` +
		`<programme start="20260101120000 +0000" stop="20260101130000 +0000" channel="prefix">` +
		`<title>Prefix Show</title></programme></tv>`
	path := filepath.Join(t.TempDir(), "offset-guide.xml")
	if err := os.WriteFile(path, []byte(prefix+round58MalformedFeed), 0o600); err != nil {
		t.Fatalf("write offset guide: %v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open offset guide: %v", err)
	}
	defer file.Close()
	if _, err := file.Seek(int64(len(prefix)), io.SeekStart); err != nil {
		t.Fatalf("seek to feed start: %v", err)
	}

	guide, err := ParseXMLTV(file)
	if err != nil {
		t.Fatalf("ParseXMLTV at offset: %v", err)
	}
	if programs := guide.ProgramsByChannel["prefix"]; len(programs) != 0 {
		t.Fatalf("lenient fallback rewound to 0 instead of the feed start: %+v", guide.ProgramsByChannel)
	}
	programs := guide.ProgramsByChannel["one"]
	if len(programs) != 2 || programs[0].Title != "Morning & Sports" {
		t.Fatalf("recovered programmes at offset = %+v", guide.ProgramsByChannel)
	}
}

// round58CodexNoNetworkTransport fails every request so a cache-hit test can
// prove the guide really came from disk.
type round58CodexNoNetworkTransport struct{ t *testing.T }

func (tr round58CodexNoNetworkTransport) RoundTrip(*http.Request) (*http.Response, error) {
	tr.t.Errorf("explicit XMLTV cache hit reached the network")
	return nil, fmt.Errorf("no network in cache-hit test")
}

// TestRound58CodexCoalescedWarmupHonorsWaiterHopPolicy reproduces P1: a caller
// that joins another lookup's in-flight disk warmup must run its own
// ValidateHops policy against the warmed guide's recorded hops instead of
// receiving the guide unconditionally.
func TestRound58CodexCoalescedWarmupHonorsWaiterHopPolicy(t *testing.T) {
	dir := t.TempDir()
	spec := SourceSpec{URL: "https://epg.example/coalesced-hops.xml"}
	key := round58CodexSeedCacheFile(t, dir, spec, round58Guide("Hopped"))
	wantHops := map[string]string{"http://demo.test/guide.xml": "http://proxy-a.test:8080"}
	data, err := json.Marshal(wantHops)
	if err != nil {
		t.Fatalf("marshal hops: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, key+hopsSuffix), data, 0o600); err != nil {
		t.Fatalf("write hop sidecar: %v", err)
	}

	mgr := NewManager(dir, time.Hour)
	parsed := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	mgr.warmDiskHook = func() {
		select {
		case parsed <- struct{}{}:
		default:
		}
		<-release
	}

	type warmResult struct {
		entry *guideEntry
		ok    bool
	}
	run := func(s SourceSpec) <-chan warmResult {
		out := make(chan warmResult, 1)
		go func() {
			entry, ok := mgr.warmGuide(context.Background(), s)
			out <- warmResult{entry: entry, ok: ok}
		}()
		return out
	}

	owner := run(spec)
	select {
	case <-parsed:
	case <-time.After(10 * time.Second):
		t.Fatal("warmup never parsed the cached guide")
	}
	rejecting := spec
	rejecting.ValidateHops = func(map[string]string) bool { return false }
	rejected := run(rejecting)
	accepting := spec
	accepting.ValidateHops = func(hops map[string]string) bool {
		return hops["http://demo.test/guide.xml"] == "http://proxy-a.test:8080"
	}
	accepted := run(accepting)

	// All three lookups must be on the same in-flight warmup before it finishes,
	// so none of them can take the published-entry fast path instead.
	deadline := time.Now().Add(10 * time.Second)
	for {
		mgr.mu.Lock()
		joined := 0
		if warm := mgr.warmups[key]; warm != nil {
			joined = warm.waiters
		}
		mgr.mu.Unlock()
		if joined == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d/3 lookups joined the in-flight warmup", joined)
		}
		time.Sleep(time.Millisecond)
	}
	unblock()

	ownerRes := <-owner
	rejectedRes := <-rejected
	acceptedRes := <-accepted
	if !ownerRes.ok || ownerRes.entry == nil {
		t.Fatalf("owner lost its warmed guide: %+v, %t", ownerRes.entry, ownerRes.ok)
	}
	if rejectedRes.ok || rejectedRes.entry != nil {
		t.Fatalf("waiter with rejecting ValidateHops received the warmed guide: %+v, %t", rejectedRes.entry, rejectedRes.ok)
	}
	if !acceptedRes.ok || acceptedRes.entry != ownerRes.entry {
		t.Fatalf("waiter with accepting ValidateHops = %+v, %t; want the shared warmed entry", acceptedRes.entry, acceptedRes.ok)
	}
	if !maps.Equal(ownerRes.entry.nativeHops, wantHops) {
		t.Fatalf("hop metadata was corrupted by a waiter's validator: %v, want %v", ownerRes.entry.nativeHops, wantHops)
	}
	if programs := ownerRes.entry.guide.ProgramsByChannel["c1"]; len(programs) != 1 || programs[0].Title != "Hopped" {
		t.Fatalf("warmed guide = %+v", ownerRes.entry.guide.ProgramsByChannel)
	}
	// A rejection by one waiter must not evict a guide another caller accepts.
	mgr.mu.Lock()
	cached := mgr.entries[key]
	mgr.mu.Unlock()
	if cached != ownerRes.entry {
		t.Fatal("rejecting waiter detached the warmed guide from the memory cache")
	}
}

// TestRound58CodexExplicitXMLCacheHitsShareWarmSemaphore reproduces P1: explicit
// .xml cache hits used to parse and index outside warmSem, so distinct guides
// could bypass maxConcurrentWarmParses entirely.
func TestRound58CodexExplicitXMLCacheHitsShareWarmSemaphore(t *testing.T) {
	dir := t.TempDir()
	const guides = 6
	specs := make([]SourceSpec, guides)
	for i := range specs {
		specs[i] = SourceSpec{URL: fmt.Sprintf("https://epg.example/explicit-%d.xml", i)}
		round58CodexSeedCacheFile(t, dir, specs[i], round58Guide(fmt.Sprintf("Guide %d", i)))
	}

	mgr := NewManager(dir, time.Hour)
	var inflight, peak atomic.Int64
	indexed := make(chan struct{}, guides)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	// One section spans a guide's parse (counted when readDisk returns) through
	// its index construction (counted until the index hook returns). Index
	// construction is made slow here: if it ran after the slot was released, the
	// remaining guides would parse while the earlier ones still index.
	mgr.warmDiskHook = func() {
		cur := inflight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
	}
	mgr.warmIndexHook = func() {
		indexed <- struct{}{}
		<-release
		inflight.Add(-1)
	}

	client := &http.Client{Transport: round58CodexNoNetworkTransport{t: t}}
	var wg sync.WaitGroup
	// Release every blocked warmup before waiting for its goroutine, including
	// when a candidate below fails the test early.
	defer func() {
		unblock()
		wg.Wait()
	}()
	for _, spec := range specs {
		wg.Go(func() {
			entry, cached, err := mgr.loadGuide(t.Context(), client, spec)
			if err != nil || entry == nil || !cached {
				t.Errorf("cache-hit load for %s = %v, cached=%t, err=%v", spec.URL, entry, cached, err)
			}
		})
	}

	for i := 0; i < maxConcurrentWarmParses; i++ {
		select {
		case <-indexed:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d explicit .xml cache hits used the bounded warmup path", i, maxConcurrentWarmParses)
		}
	}
	select {
	case <-indexed:
		t.Fatalf("more than %d explicit .xml cache hits parsed and indexed at once", maxConcurrentWarmParses)
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	wg.Wait()
	if got := peak.Load(); got > maxConcurrentWarmParses {
		t.Fatalf("peak concurrent parse+index sections = %d, want <= %d", got, maxConcurrentWarmParses)
	}
}

// TestRound58CodexLookupAfterInvalidationSkipsPreClearWarmup reproduces P2: a
// lookup that starts after ClearCache/DeleteCacheEntry must not join the
// pre-clear warmup and receive the deleted guide.
func TestRound58CodexLookupAfterInvalidationSkipsPreClearWarmup(t *testing.T) {
	cases := []struct {
		name string
		run  func(*Manager, string) error
	}{
		{"ClearCache", func(m *Manager, _ string) error { return m.ClearCache() }},
		{"DeleteCacheEntry", func(m *Manager, key string) error { return m.DeleteCacheEntry(key) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			spec := SourceSpec{URL: "https://epg.example/detached.xml"}
			key := round58CodexSeedCacheFile(t, dir, spec, round58Guide("PreClear"))

			mgr := NewManager(dir, time.Hour)
			parsed := make(chan struct{}, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			// Only the pre-clear warmup blocks; a post-invalidation warmup must be
			// able to run its own hook (sync.Once would block concurrent callers
			// until the first hook returns).
			var hookCalls atomic.Int64
			mgr.warmDiskHook = func() {
				if hookCalls.Add(1) == 1 {
					parsed <- struct{}{}
					<-release
				}
			}

			type warmResult struct {
				entry *guideEntry
				ok    bool
			}
			preClear := make(chan warmResult, 1)
			go func() {
				entry, ok := mgr.warmGuide(context.Background(), spec)
				preClear <- warmResult{entry: entry, ok: ok}
			}()
			select {
			case <-parsed:
			case <-time.After(10 * time.Second):
				t.Fatal("warmup never parsed the cached guide")
			}
			if err := tc.run(mgr, key); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			after := make(chan warmResult, 1)
			go func() {
				entry, ok := mgr.warmGuide(context.Background(), spec)
				after <- warmResult{entry: entry, ok: ok}
			}()
			select {
			case got := <-after:
				if got.ok || got.entry != nil {
					t.Fatalf("lookup after %s received the pre-clear guide: %+v, %t", tc.name, got.entry, got.ok)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("lookup after %s blocked on the pre-clear warmup instead of starting its own", tc.name)
			}

			unblock()
			select {
			case <-preClear:
			case <-time.After(10 * time.Second):
				t.Fatal("pre-clear warmup did not finish")
			}
			mgr.mu.Lock()
			_, cached := mgr.entries[key]
			mgr.mu.Unlock()
			if cached {
				t.Fatalf("%s left the deleted guide in the memory cache", tc.name)
			}
		})
	}
}

// TestRound58CodexDeleteSerializesDiskRemoval reproduces the delete/clear
// window between in-memory invalidation and disk removal. A lookup that starts
// in that window must block on the disk mutation lock; once the mutation
// finishes it must find no file and return no guide instead of reloading the
// old XMLTV file under the new generation.
func TestRound58CodexDeleteSerializesDiskRemoval(t *testing.T) {
	cases := []struct {
		name string
		run  func(*Manager, string) error
	}{
		{"DeleteCacheEntry", func(m *Manager, key string) error { return m.DeleteCacheEntry(key) }},
		{"ClearCache", func(m *Manager, _ string) error { return m.ClearCache() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			spec := SourceSpec{URL: "https://epg.example/" + tc.name + ".xml"}
			key := round58CodexSeedCacheFile(t, dir, spec, round58Guide("Doomed"))
			mgr := NewManager(dir, time.Hour)
			if _, ok := mgr.warmGuide(t.Context(), spec); !ok {
				t.Fatal("seeded guide was not warm")
			}

			lookupDone := make(chan bool, 1)
			hookRan := false
			mgr.mutationHook = func() {
				hookRan = true
				// Memory is invalidated and the generation advanced, but the
				// guide file still exists. Before the fix this lookup re-warmed
				// and republished it under the new generation.
				go func() {
					_, ok := mgr.warmGuide(t.Context(), spec)
					lookupDone <- ok
				}()
				select {
				case ok := <-lookupDone:
					t.Fatalf("lookup completed inside the delete window (ok=%t), want it blocked on the disk mutation lock", ok)
				case <-time.After(250 * time.Millisecond):
				}
			}

			if err := tc.run(mgr, key); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if !hookRan {
				t.Fatal("mutation hook did not run")
			}
			select {
			case ok := <-lookupDone:
				if ok {
					t.Fatal("lookup resurrected the deleted guide after delete/clear returned")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("lookup never finished after the mutation")
			}

			mgr.mu.Lock()
			_, cached := mgr.entries[key]
			mgr.mu.Unlock()
			if cached {
				t.Fatal("deleted guide is still in the memory cache")
			}
			if _, err := os.Stat(filepath.Join(dir, key)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("deleted guide file still exists (stat err=%v)", err)
			}
		})
	}
}
