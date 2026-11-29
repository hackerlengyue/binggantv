package epg

// Round61: Codex re-audit P2 fixes. LookupResult records when DIYP actually
// answered (including the XMLTV-to-DIYP fallback), a DIYP fetch in flight
// across ClearCache cannot repopulate the cache, foreground freshness is scoped
// to the channel in playback, and the disk byte budget covers scratch writes
// and sidecars retained from an earlier entry under the same key.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
)

func round61DIYPServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"show-%d"}]}`,
			r.URL.Query().Get("date"), n)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestRound61UsedDIYPReportsDirectAndFallbackWins(t *testing.T) {
	diypServer, _ := round61DIYPServer(t)
	ch := model.Channel{model.KeyName: "CCTV-1"}
	now := time.Now()

	t.Run("xmltv-looking URL falling back to DIYP", func(t *testing.T) {
		mgr := NewManager("", time.Hour)
		res := mgr.Lookup(t.Context(), diypServer.Client(), ch, []SourceSpec{{URL: diypServer.URL + "/epg.xml"}}, now)
		if len(res.Attempts) != 1 || !res.Attempts[0].Success {
			t.Fatalf("fallback lookup failed: %+v", res.Attempts)
		}
		if !res.UsedDIYP || !res.Attempts[0].IsDIYP {
			t.Fatal("XMLTV-looking URL that fell back to DIYP did not report UsedDIYP")
		}
		if len(res.Programs) != 1 {
			t.Fatalf("programs = %+v, want the DIYP schedule", res.Programs)
		}
	})

	t.Run("explicit DIYP source", func(t *testing.T) {
		mgr := NewManager("", time.Hour)
		res := mgr.Lookup(t.Context(), diypServer.Client(), ch, []SourceSpec{{URL: diypServer.URL + "/epg", Kind: "diyp"}}, now)
		if len(res.Attempts) != 1 || !res.Attempts[0].Success || !res.UsedDIYP || !res.Attempts[0].IsDIYP {
			t.Fatalf("explicit DIYP lookup = %+v", res)
		}
	})

	t.Run("real XMLTV source", func(t *testing.T) {
		xmlServer, _ := round56Server(t, func(int32) string { return "XML Show" })
		mgr := NewManager("", time.Hour)
		res := mgr.Lookup(t.Context(), xmlServer.Client(), model.Channel{model.KeyTvgID: "c1"}, []SourceSpec{{URL: xmlServer.URL + "/guide.xml"}}, now)
		if len(res.Attempts) != 1 || !res.Attempts[0].Success {
			t.Fatalf("XMLTV lookup failed: %+v", res.Attempts)
		}
		if res.UsedDIYP || res.Attempts[0].IsDIYP {
			t.Fatal("XMLTV result reported DIYP")
		}
	})

	t.Run("DIYP endpoint serving XMLTV", func(t *testing.T) {
		xmlServer, _ := round56Server(t, func(int32) string { return "XML Show" })
		mgr := NewManager("", time.Hour)
		res := mgr.Lookup(t.Context(), xmlServer.Client(), model.Channel{model.KeyTvgID: "c1"}, []SourceSpec{{URL: xmlServer.URL + "/epg", Kind: "diyp"}}, now)
		if len(res.Attempts) != 1 || !res.Attempts[0].Success {
			t.Fatalf("DIYP-to-XMLTV fallback failed: %+v", res.Attempts)
		}
		if res.UsedDIYP || res.Attempts[0].IsDIYP {
			t.Fatal("XMLTV fallback result reported DIYP")
		}
	})
}

func TestRound61ClearCacheDropsInFlightDIYP(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		enterOnce.Do(func() { close(entered) })
		<-release
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"late"}]}`,
			r.URL.Query().Get("date"))
	}))
	releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
	// LIFO cleanup: unblock the handler before Close waits for it.
	t.Cleanup(srv.Close)
	t.Cleanup(releaseNow)

	mgr := NewManager("", time.Hour)
	spec := SourceSpec{URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct"}
	ch := model.Channel{model.KeyName: "CCTV-1"}
	done := make(chan LookupResult, 1)
	go func() {
		done <- mgr.Lookup(context.Background(), srv.Client(), ch, []SourceSpec{spec}, time.Now())
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("DIYP request never reached the server")
	}

	if err := mgr.ClearCache(); err != nil {
		t.Fatal(err)
	}
	releaseNow()

	var res LookupResult
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight lookup did not finish")
	}
	if len(res.Attempts) != 1 || !res.Attempts[0].Success {
		t.Fatalf("in-flight lookup failed: %+v", res.Attempts)
	}
	mgr.mu.Lock()
	cached := len(mgr.diyp)
	mgr.mu.Unlock()
	if cached != 0 {
		t.Fatalf("in-flight DIYP fetch repopulated the cache after ClearCache: %d entries", cached)
	}

	// The dropped schedule must not be served either: the next lookup refetches.
	res = mgr.Lookup(context.Background(), srv.Client(), ch, []SourceSpec{spec}, time.Now())
	if len(res.Attempts) != 1 || !res.Attempts[0].Success {
		t.Fatalf("post-clear lookup failed: %+v", res.Attempts)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("post-clear lookup served the dropped schedule (%d requests, want 2)", got)
	}
}

func TestRound61HasFreshCacheForChannel(t *testing.T) {
	t.Run("channel and day scoping", func(t *testing.T) {
		srv, _ := round61DIYPServer(t)
		mgr := NewManager("", time.Hour)
		now := time.Now()
		hops := map[string]string{"http://diyp.example/epg": "route-a"}
		spec := SourceSpec{
			URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct",
			NativeHops: func() map[string]string { return hops },
		}
		chA := model.Channel{model.KeyName: "CCTV-1"}
		chB := model.Channel{model.KeyName: "CCTV-2"}

		if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chA, time.Time{}, now, time.Hour) {
			t.Fatal("cold manager reported a fresh channel cache")
		}
		if res := mgr.Lookup(t.Context(), srv.Client(), chA, []SourceSpec{spec}, now); !res.Attempts[0].Success || !res.UsedDIYP {
			t.Fatalf("DIYP lookup = %+v", res)
		}

		if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chA, time.Time{}, now, time.Hour) {
			t.Fatal("channel A's cached DIYP schedule was not reported fresh")
		}
		if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chA, now, now, time.Hour) {
			t.Fatal("channel A's cached DIYP schedule was not fresh for today")
		}
		if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chB, time.Time{}, now, time.Hour) {
			t.Fatal("channel A's DIYP schedule marked channel B fresh")
		}
		yesterday := now.AddDate(0, 0, -1)
		if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chA, yesterday, now, time.Hour) {
			t.Fatal("today's DIYP schedule marked yesterday fresh")
		}
		if !mgr.HasFreshCache([]SourceSpec{spec}, now, time.Hour) {
			t.Fatal("source-wide HasFreshCache lost its DIYP behavior")
		}
		if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chA, time.Time{}, now, 0) {
			t.Fatal("a nonpositive maxAge reported fresh")
		}

		accept := spec
		accept.ValidateHops = func(observed map[string]string) bool {
			return observed["http://diyp.example/epg"] == "route-a"
		}
		if !mgr.HasFreshCacheForChannel([]SourceSpec{accept}, chA, time.Time{}, now, time.Hour) {
			t.Fatal("channel cache with accepted hops was not reported fresh")
		}
		reject := spec
		reject.ValidateHops = func(map[string]string) bool { return false }
		if mgr.HasFreshCacheForChannel([]SourceSpec{reject}, chA, time.Time{}, now, time.Hour) {
			t.Fatal("channel cache with rejected hops was reported fresh")
		}
		invalid := spec
		invalid.CacheValid = func() bool { return false }
		if mgr.HasFreshCacheForChannel([]SourceSpec{invalid}, chA, time.Time{}, now, time.Hour) {
			t.Fatal("channel cache with an invalid transport was reported fresh")
		}
	})

	t.Run("tvg-name candidate", func(t *testing.T) {
		srv, _ := round61DIYPServer(t)
		mgr := NewManager("", time.Hour)
		now := time.Now()
		spec := SourceSpec{URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct"}
		// The lookup stores the schedule under the tvg-name candidate.
		ch := model.Channel{model.KeyTvgName: "CCTV-1", model.KeyName: "CCTV ONE"}
		if res := mgr.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now); !res.Attempts[0].Success {
			t.Fatalf("lookup failed: %+v", res.Attempts[0])
		}
		if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
			t.Fatal("freshness did not find the tvg-name candidate's schedule")
		}
	})
}

func round61BigGuide(size int) string {
	head := `<tv><channel id="c1"><display-name>C1</display-name></channel>` +
		`<programme start="20261128120000 +0000" stop="20261128130000 +0000" channel="c1"><title>Big</title><desc>`
	tail := `</desc></programme></tv>`
	if size <= len(head)+len(tail) {
		return head + tail
	}
	return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
}

// round61ObservingTransport inspects the cache directory from inside the
// response body's Read, i.e. after the TeeReader has written the previous chunk
// to the scratch file and before the parser consumes the current one. It
// records the largest scratch file ever seen on disk.
type round61ObservingTransport struct {
	base http.RoundTripper
	dir  string
	max  *int64
}

func (tr *round61ObservingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.base.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body = &round61ObservingBody{body: resp.Body, dir: tr.dir, max: tr.max}
	}
	return resp, err
}

type round61ObservingBody struct {
	body io.ReadCloser
	dir  string
	max  *int64
}

func (b *round61ObservingBody) Read(p []byte) (int, error) {
	// Small reads keep the parser from consuming the whole body (and hitting
	// EOF) in one call, so every scratch write is followed by an observation.
	if len(p) > 64 {
		p = p[:64]
	}
	n, err := b.body.Read(p)
	entries, listErr := os.ReadDir(b.dir)
	if listErr != nil {
		return n, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), cacheTempPrefix) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr == nil && info.Size() > *b.max {
			*b.max = info.Size()
		}
	}
	return n, err
}

func (b *round61ObservingBody) Close() error { return b.body.Close() }

func TestRound61OversizedGuideNeverReachesDisk(t *testing.T) {
	guide := round61BigGuide(4096)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, guide)
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	mgr.maxDiskBytes = 256
	ch := model.Channel{model.KeyTvgID: "c1"}
	now := time.Now()
	var scratchMax int64
	client := &http.Client{Transport: &round61ObservingTransport{
		base: srv.Client().Transport, dir: dir, max: &scratchMax,
	}}

	res := mgr.Lookup(t.Context(), client, ch, []SourceSpec{{URL: srv.URL + "/guide.xml"}}, now)
	if len(res.Attempts) != 1 || !res.Attempts[0].Success || len(res.Programs) != 1 {
		t.Fatalf("oversized lookup = %+v", res.Attempts)
	}
	if scratchMax > mgr.maxDiskBytes {
		t.Fatalf("scratch file grew to %d bytes, over the %d-byte disk budget", scratchMax, mgr.maxDiskBytes)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Fatalf("oversized guide left %q on disk", entry.Name())
	}
	if files, diskBytes := mgr.CacheStats(); files != 0 || diskBytes != 0 {
		t.Fatalf("CacheStats = %d files, %d bytes, want an empty disk cache", files, diskBytes)
	}

	// The parsed guide is kept in memory: the next lookup answers without the
	// network and the oversized payload is never written again.
	res = mgr.Lookup(t.Context(), client, ch, []SourceSpec{{URL: srv.URL + "/guide.xml"}}, now)
	if len(res.Attempts) != 1 || !res.Attempts[0].Success || !res.Attempts[0].FromCache {
		t.Fatalf("in-memory guide was not reused: %+v", res.Attempts)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("in-memory lookup reached the network %d times, want 1 total", got)
	}
}

func TestRound61ScratchWritesRespectDiskBudget(t *testing.T) {
	mgr := NewManager(t.TempDir(), time.Hour)
	mgr.maxDiskBytes = 100
	file := mgr.newCacheFile(20)
	if file == nil {
		t.Fatal("no scratch file was created")
	}
	for i := 0; i < 3; i++ {
		if _, err := file.Write(bytes.Repeat([]byte("x"), 40)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if !file.failed {
		t.Fatal("over-budget scratch write was not abandoned")
	}
	info, err := file.File.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 80 {
		t.Fatalf("scratch file holds %d bytes, over its 80-byte cap", info.Size())
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned scratch file %q was not reclaimed", name)
	}
}

func TestRound61RewriteDropsRetainedSidecarsWithinBudget(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	mgr.maxDiskAge = 0
	mgr.maxDiskBytes = 300
	key := round59CacheKey("rewrite-retained")

	// Seed an existing entry with a URL sidecar plus a retained sidecar kind the
	// cache does not write itself; the retained sidecar pushes the entry clearly
	// over the budget.
	mgr.commitDiskLocked(key, round59PendingGuide(t, dir, 100), "http://example.test/old-guide.xml", nil)
	meta := filepath.Join(dir, key+".meta")
	if err := os.WriteFile(meta, bytes.Repeat([]byte("m"), 250), 0o600); err != nil {
		t.Fatal(err)
	}
	if total := round59CacheDirBytes(t, dir); total <= mgr.maxDiskBytes {
		t.Fatalf("test setup holds %d bytes, want the retained sidecar to exceed the budget", total)
	}

	// Rewriting the same key must drop the retained sidecars instead of letting
	// them push the committed footprint over the budget.
	mgr.commitDiskLocked(key, round59PendingGuide(t, dir, 200), "", nil)
	if !round59Missing(t, meta) {
		t.Fatal("retained sidecar survived the rewrite")
	}
	if !round59Missing(t, filepath.Join(dir, key+urlSuffix)) {
		t.Fatal("stale URL sidecar survived a rewrite without a source URL")
	}
	if round59Missing(t, filepath.Join(dir, key)) {
		t.Fatal("rewritten guide was not published")
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes after the rewrite, over the %d-byte budget", total, mgr.maxDiskBytes)
	}

	// A rewrite that cannot fit even after dropping retained sidecars is
	// rejected without leaving a scratch file or exceeding the budget.
	oldGuide, err := os.ReadFile(filepath.Join(dir, key))
	if err != nil {
		t.Fatal(err)
	}
	pending := round59PendingGuide(t, dir, 400)
	mgr.commitDiskLocked(key, pending, "", nil)
	if !round59Missing(t, pending) {
		t.Fatal("rejected rewrite left its scratch file")
	}
	if got, err := os.ReadFile(filepath.Join(dir, key)); err != nil || !bytes.Equal(got, oldGuide) {
		t.Fatalf("rejected rewrite changed the previous entry: %v", err)
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes after rejecting a rewrite, over the %d-byte budget", total, mgr.maxDiskBytes)
	}
}

// TestRound61HasFreshCacheForChannelSeesDIYPFallback covers an XML-looking
// endpoint that answered with JSON: its schedule lives in the per-spec DIYP
// cache, so the foreground freshness probe must find it instead of declaring
// every pass stale.
func TestRound61HasFreshCacheForChannelSeesDIYPFallback(t *testing.T) {
	srv, _ := round61DIYPServer(t)
	mgr := NewManager("", time.Hour)
	now := time.Now()
	spec := SourceSpec{URL: srv.URL + "/epg.xml", TransportKey: "direct"}
	if got := inferredFormat(spec.URL); got != formatXMLTV {
		t.Fatalf("test premise: %q is inferred as %q, want XMLTV", spec.URL, got)
	}
	ch := model.Channel{model.KeyName: "CCTV-1"}
	res := mgr.Lookup(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now)
	if len(res.Attempts) != 1 || !res.Attempts[0].Success || !res.UsedDIYP {
		t.Fatalf("fallback lookup = %+v", res.Attempts)
	}
	if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, time.Time{}, now, time.Hour) {
		t.Fatal("DIYP fallback schedule of an XML-looking endpoint was not reported fresh")
	}
	if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, model.Channel{model.KeyName: "CCTV-2"}, time.Time{}, now, time.Hour) {
		t.Fatal("one channel's fallback schedule marked another channel fresh")
	}
}

// TestRound61HasFreshCacheForChannelRejectsUnrelatedXMLTVGuide proves a fresh
// guide that only covers another channel cannot suppress the playing channel's
// refresh: the in-memory guide is matched against ch before it counts.
func TestRound61HasFreshCacheForChannelRejectsUnrelatedXMLTVGuide(t *testing.T) {
	now := time.Now()
	loc := now.Location()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	guide := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><tv>`+
		`<channel id="c1"><display-name>C1</display-name></channel>`+
		`<programme start="%s +0000" stop="%s +0000" channel="c1"><title>Only C1</title></programme></tv>`,
		dayStart.UTC().Format("20060102150405"), dayStart.Add(24*time.Hour).UTC().Format("20060102150405"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, guide)
	}))
	t.Cleanup(srv.Close)

	mgr := NewManager("", time.Hour)
	spec := SourceSpec{URL: srv.URL + "/guide.xml", TransportKey: "direct"}
	chX := model.Channel{model.KeyTvgID: "c1"}
	chY := model.Channel{model.KeyTvgID: "c2"}
	if res := mgr.Lookup(t.Context(), srv.Client(), chX, []SourceSpec{spec}, now); len(res.Attempts) != 1 || !res.Attempts[0].Success {
		t.Fatalf("XMLTV lookup for channel X failed: %+v", res.Attempts)
	}
	if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chX, time.Time{}, now, time.Hour) {
		t.Fatal("fresh guide covering channel X was not reported fresh for X")
	}
	if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chY, time.Time{}, now, time.Hour) {
		t.Fatal("fresh guide that only covers channel X marked channel Y fresh")
	}
}

// TestRound61PastDayDIYPFreshnessMatchesCache pins the shared TTL rule: a past
// day's schedule never changes once aired, so the foreground probe must report
// it fresh for as long as cachedDIYPSchedule would serve it — otherwise every
// pass would force a needless refetch of an immutable day.
func TestRound61PastDayDIYPFreshnessMatchesCache(t *testing.T) {
	srv, _ := round61DIYPServer(t)
	mgr := NewManager("", time.Hour)
	now := time.Now()
	yesterday := now.AddDate(0, 0, -1)
	spec := SourceSpec{URL: srv.URL + "/epg", Kind: "diyp", TransportKey: "direct"}
	ch := model.Channel{model.KeyName: "CCTV-1"}
	if res := mgr.LookupForDate(t.Context(), srv.Client(), ch, []SourceSpec{spec}, now, yesterday); len(res.Attempts) != 1 || !res.Attempts[0].Success {
		t.Fatalf("backfill lookup = %+v", res.Attempts)
	}
	key := diypCacheKey(spec, "CCTV-1", yesterday.Format(time.DateOnly))

	// Older than the foreground interval, well inside the past-day TTL.
	mgr.mu.Lock()
	for _, entry := range mgr.diyp {
		entry.fetchedAt = now.Add(-2 * time.Hour)
	}
	mgr.mu.Unlock()
	if _, ok := mgr.cachedDIYPSchedule(spec, key, now); !ok {
		t.Fatal("test premise: the past-day schedule is not servable from cache")
	}
	if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, yesterday, now, time.Hour) {
		t.Fatal("past-day schedule the cache still serves was reported stale")
	}

	// Past the cache's own past-day TTL both the lookup cache and the probe
	// must go stale together.
	mgr.mu.Lock()
	for _, entry := range mgr.diyp {
		entry.fetchedAt = now.Add(-diypPastTTL - time.Minute)
	}
	mgr.mu.Unlock()
	if _, ok := mgr.cachedDIYPSchedule(spec, key, now); ok {
		t.Fatal("test premise: an expired past-day schedule was still served")
	}
	if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, ch, yesterday, now, time.Hour) {
		t.Fatal("expired past-day schedule was still reported fresh")
	}
}

// TestRound61ScratchReservesHopSidecarBytes verifies the download scratch cap
// accounts for the hop sidecar a commit will publish: a guide that only fits
// together with its sidecars never gets written to a scratch file in full.
func TestRound61ScratchReservesHopSidecarBytes(t *testing.T) {
	const guideSize = 1000
	// The slack lets the entry miss the budget by more than one 64-byte read
	// chunk, so the scratch cap with and without the hop reservation lands in
	// observably different places (the observing body lags one write behind).
	const slack = 128
	guide := round61BigGuide(guideSize)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, guide)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	hops := map[string]string{"http://guide.test/epg.xml": strings.Repeat("p", 320)}
	spec := SourceSpec{
		URL: srv.URL + "/guide.xml", TransportKey: "direct",
		NativeHops: func() map[string]string { return hops },
	}
	urlBytes := int64(len(RedactURL(spec.URL)))
	hopBytes := hopsSidecarBytes(spec)
	if hopBytes <= slack {
		t.Fatalf("test premise: projected hop sidecar is %d bytes, want more than the %d-byte slack", hopBytes, slack)
	}
	// The guide plus its URL sidecar would fit; adding the hop sidecar pushes
	// the entry over the budget, so the whole entry must stay in memory only.
	mgr.maxDiskBytes = int64(guideSize) + urlBytes + hopBytes - slack
	scratchCap := mgr.maxDiskBytes - urlBytes - hopBytes

	var scratchMax int64
	client := &http.Client{Transport: &round61ObservingTransport{
		base: srv.Client().Transport, dir: dir, max: &scratchMax,
	}}
	ch := model.Channel{model.KeyTvgID: "c1"}
	res := mgr.Lookup(t.Context(), client, ch, []SourceSpec{spec}, time.Now())
	if len(res.Attempts) != 1 || !res.Attempts[0].Success || len(res.Programs) != 1 {
		t.Fatalf("lookup = %+v", res.Attempts)
	}
	if scratchMax > scratchCap {
		t.Fatalf("scratch file grew to %d bytes, over its %d-byte cap: the hop sidecar reservation was not applied",
			scratchMax, scratchCap)
	}
	if files, _ := mgr.CacheStats(); files != 0 {
		t.Fatalf("over-budget entry published %d disk files", files)
	}
}

// TestRound61RetainedHopSidecarCountedBeforeRename proves an unremovable hop
// sidecar retained from an earlier entry is added to the committed footprint
// before the guide is renamed into place, so a rewrite that cannot fit is
// rejected instead of pushing the key over the byte budget all by itself.
func TestRound61RetainedHopSidecarCountedBeforeRename(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	mgr.maxDiskAge = 0
	mgr.maxDiskBytes = 300
	key := round59CacheKey("retained-hops")

	oldGuide := bytes.Repeat([]byte("g"), 100)
	if err := os.WriteFile(filepath.Join(dir, key), oldGuide, 0o600); err != nil {
		t.Fatal(err)
	}
	oldHops := bytes.Repeat([]byte("h"), 150)
	hopsPath := filepath.Join(dir, key+hopsSuffix)
	if err := os.WriteFile(hopsPath, oldHops, 0o600); err != nil {
		t.Fatal(err)
	}
	// A rewrite with no hop metadata: 160 pending + 150 retained = 310, over
	// the 300-byte budget once the sidecar it cannot replace is counted.
	pending := round59PendingGuide(t, dir, 160)

	// The stale sidecar cannot be removed (a locked file, a sharing violation,
	// a read-only disk — the exact cause does not matter to the accounting).
	mgr.testRemoveSidecar = func(path string) error {
		if path == hopsPath {
			return errors.New("injected sidecar removal failure")
		}
		return os.Remove(path)
	}

	mgr.commitDiskLocked(key, pending, "", nil)

	if got, err := os.ReadFile(filepath.Join(dir, key)); err != nil || !bytes.Equal(got, oldGuide) {
		t.Fatalf("over-budget rewrite renamed its guide into place (err=%v, %d bytes)", err, len(got))
	}
	if got, err := os.ReadFile(hopsPath); err != nil || !bytes.Equal(got, oldHops) {
		t.Fatalf("retained hop sidecar changed (err=%v, %d bytes)", err, len(got))
	}
	if !round59Missing(t, pending) {
		t.Fatal("rejected rewrite kept its scratch file")
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes after the rejected rewrite, over the %d-byte budget", total, mgr.maxDiskBytes)
	}

	// Once the sidecar can be removed again the same rewrite publishes and the
	// entry's footprint no longer carries the old hop metadata.
	mgr.testRemoveSidecar = nil
	rewrite := round59PendingGuide(t, dir, 160)
	mgr.commitDiskLocked(key, rewrite, "", nil)
	if got, err := os.ReadFile(filepath.Join(dir, key)); err != nil || len(got) != 160 {
		t.Fatalf("rewrite after restoring removal = %d bytes (err=%v), want 160", len(got), err)
	}
	if !round59Missing(t, hopsPath) {
		t.Fatal("removable hop sidecar survived the rewrite")
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes after the rewrite, over the %d-byte budget", total, mgr.maxDiskBytes)
	}
}

func TestRound61ForceRefreshPreservesCachedGuideOnFailureAndDiskDoesNotOverrideMemoryMismatch(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-30 * time.Minute).Format("20060102150405 -0700")
	stop := now.Add(30 * time.Minute).Format("20060102150405 -0700")
	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><tv><channel id="ch-a"><display-name>Channel A</display-name></channel><programme channel="ch-a" start="%s" stop="%s"><title>Show A</title></programme></tv>`, start, stop)

	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failNext.Load() {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmlBody))
	}))
	defer srv.Close()

	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: srv.URL + "/guide.xml", TransportKey: "direct"}
	chA := model.Channel{model.KeyTvgID: "ch-a", model.KeyName: "Channel A"}
	chB := model.Channel{model.KeyTvgID: "ch-b", model.KeyName: "Channel B"}

	// Initial lookup populates both memory and disk for ch-a.
	res := mgr.Lookup(t.Context(), srv.Client(), chA, []SourceSpec{spec}, now)
	if len(res.Programs) != 1 {
		t.Fatalf("initial lookup programs = %d, want 1", len(res.Programs))
	}

	// Disk mtime for guide.xml MUST NOT override the known in-memory mismatch for ch-b.
	if mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chB, now, now, time.Hour) {
		t.Fatal("fresh on-disk guide for ch-a falsely marked ch-b fresh despite in-memory mismatch")
	}
	if !mgr.HasFreshCacheForChannel([]SourceSpec{spec}, chA, now, now, time.Hour) {
		t.Fatal("expected ch-a to be fresh")
	}

	// ForceRefresh failure must preserve the usable cached guide instead of erasing it.
	failNext.Store(true)
	forced := spec
	forced.ForceRefresh = true
	failedRes := mgr.Lookup(t.Context(), srv.Client(), chA, []SourceSpec{forced}, now)
	if len(failedRes.Attempts) == 0 || failedRes.Attempts[0].Success {
		t.Fatalf("expected forced refresh failure, got %+v", failedRes.Attempts)
	}
	cachedRes := mgr.Lookup(t.Context(), srv.Client(), chA, []SourceSpec{spec}, now)
	if len(cachedRes.Programs) != 1 || !cachedRes.Attempts[0].FromCache {
		t.Fatalf("failed ForceRefresh erased usable cached guide: %+v", cachedRes)
	}
}
