package epg

import (
	"context"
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
	"unsafe"
)

func TestLenientXMLTVRetainedTextSurvivesInputReuse(t *testing.T) {
	raw := []byte(`<tv><broken><channel id="station"><display-name> Station </display-name></channel>
<programme channel="station" start="20261129100000 +0000" stop="20261129110000 +0000">
<title>Morning &amp; News</title><desc><![CDATA[The <briefing>]]></desc></programme></tv>`)
	guide, err := finishLenientXMLTV(raw, time.Now(), fmt.Errorf("malformed XMLTV"), nil)
	if err != nil {
		t.Fatal(err)
	}
	clear(raw)

	if len(guide.Channels) != 1 || guide.Channels[0].ID != "station" ||
		len(guide.Channels[0].Names) != 1 || guide.Channels[0].Names[0] != "Station" {
		t.Fatalf("channel metadata after input reuse = %+v", guide.Channels)
	}
	programs := guide.ProgramsByChannel["station"]
	if len(programs) != 1 {
		t.Fatalf("programmes after input reuse = %+v", guide.ProgramsByChannel)
	}
	p := programs[0]
	if p.ChannelID != "station" || p.ChannelName != "Station" || p.Title != "Morning & News" ||
		p.Desc != "The <briefing>" || p.StartRaw != "20261129100000 +0000" || p.StopRaw != "20261129110000 +0000" {
		t.Fatalf("programme text after input reuse = %+v", p)
	}
}

func TestColdXMLTVDownloadsLeaveParseSlotsFreeUntilIndexing(t *testing.T) {
	const loadCount = maxConcurrentWarmParses + 1
	requested := make(chan struct{}, loadCount)
	indexed := make(chan struct{}, loadCount)
	releaseHTTP := make(chan struct{})
	releaseIndex := make(chan struct{})
	releaseBodies := sync.OnceFunc(func() { close(releaseHTTP) })
	releaseIndexes := sync.OnceFunc(func() { close(releaseIndex) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requested <- struct{}{}
		<-releaseHTTP
		_, _ = io.WriteString(w, round58Guide("Cold feed"))
	}))
	defer server.Close()

	mgr := NewManager(t.TempDir(), time.Hour)
	diskSpec := SourceSpec{URL: server.URL + "/on-disk.xml"}
	if err := os.WriteFile(filepath.Join(mgr.cacheDir, guideCacheKey(diskSpec)), []byte(round58Guide("Disk feed")), 0o600); err != nil {
		t.Fatal(err)
	}
	var blockIndex atomic.Bool
	mgr.warmIndexHook = func() {
		if blockIndex.Load() {
			indexed <- struct{}{}
			<-releaseIndex
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	defer func() {
		releaseBodies()
		releaseIndexes()
		wg.Wait()
	}()
	for i := range loadCount {
		spec := SourceSpec{URL: fmt.Sprintf("%s/feed-%d.xml", server.URL, i)}
		wg.Go(func() {
			entry, cached, err := mgr.loadGuide(ctx, server.Client(), spec)
			if err != nil || entry == nil || cached {
				t.Errorf("cold load of %s: entry present = %t, cached = %t, error = %v", spec.URL, entry != nil, cached, err)
			}
		})
	}

	await := func(events <-chan struct{}, count int, stage string) {
		t.Helper()
		for i := range count {
			select {
			case <-events:
			case <-ctx.Done():
				t.Fatalf("only %d cold feeds reached %s", i, stage)
			}
		}
	}
	await(requested, loadCount, "HTTP")
	diskCtx, stopDisk := context.WithTimeout(ctx, time.Second)
	defer stopDisk()
	if entry, cached, err := mgr.loadGuide(diskCtx, server.Client(), diskSpec); err != nil || entry == nil || !cached {
		t.Fatalf("disk warmup during stalled HTTP: entry present = %t, cached = %t, error = %v", entry != nil, cached, err)
	}

	blockIndex.Store(true)
	releaseBodies()
	await(indexed, maxConcurrentWarmParses, "index construction")
	select {
	case <-indexed:
		t.Fatal("too many cold guides indexing concurrently")
	case <-time.After(100 * time.Millisecond):
	}
	releaseIndexes()
	await(indexed, 1, "index construction after releasing slots")
	wg.Wait()
}

func TestDIYPCacheByteBudgetEvictsOldestAndBypassesOversizedSchedules(t *testing.T) {
	mgr := NewManager("", time.Hour)
	spec := SourceSpec{URL: "https://epg.example/"}
	now := time.Now()
	programs := []Programme{{Title: "Show", Desc: strings.Repeat("x", 1024)}}
	entryBytes := estimateDIYPBytes("one", diypSpecKey(spec), programs, nil)
	mgr.maxDIYPBytes = 2 * entryBytes
	one := diypScheduleKey{"one", now.Location()}
	two := diypScheduleKey{"two", now.Location()}
	six := diypScheduleKey{"six", now.Location()}
	newKey := diypScheduleKey{"new", now.Location()}

	for _, key := range []diypScheduleKey{one, two, six} {
		mgr.storeDIYPSchedule(key, spec, now, programs, 0)
	}
	if entry := mgr.diyp[two]; entry == nil ||
		unsafe.StringData(entry.programs[0].Desc) == unsafe.StringData(programs[0].Desc) {
		t.Fatal("cached description shares its input's backing storage")
	}
	programs[0].Title = "Edited input"
	if got, ok := mgr.cachedDIYPSchedule(spec, one, now); ok || got != nil {
		t.Fatal("oldest entry survived the byte budget")
	}
	got, ok := mgr.cachedDIYPSchedule(spec, two, now)
	if !ok || got[0].Title != "Show" {
		t.Fatalf("cached schedule = %+v, hit = %v", got, ok)
	}
	got[0].Title = "Edited result"
	oversized := []Programme{{Desc: strings.Repeat("x", int(mgr.maxDIYPBytes)+1)}}
	mgr.storeDIYPSchedule(six, spec, now, oversized, 0)
	mgr.storeDIYPSchedule(newKey, spec, now, oversized, 0)
	if len(mgr.diyp) != 2 || mgr.diypBytes != 2*entryBytes || mgr.diyp[newKey] != nil {
		t.Fatalf("oversized writes left %d entries and %d bytes", len(mgr.diyp), mgr.diypBytes)
	}
	got, ok = mgr.cachedDIYPSchedule(spec, two, now)
	if !ok || got[0].Title != "Show" {
		t.Fatalf("cache after editing returned slice = %+v, hit = %v", got, ok)
	}

	shorter := []Programme{{Title: "Shorter"}}
	shorterBytes := estimateDIYPBytes("six", diypSpecKey(spec), shorter, nil)
	mgr.storeDIYPSchedule(six, spec, now, shorter, 0)
	if mgr.diypBytes != entryBytes+shorterBytes {
		t.Fatalf("replacement left %d bytes, want %d", mgr.diypBytes, entryBytes+shorterBytes)
	}
	if _, ok := mgr.cachedDIYPSchedule(spec, two, now.Add(2*diypPastTTL)); ok || mgr.diypBytes != shorterBytes {
		t.Fatalf("expired hit = %v, remaining bytes = %d", ok, mgr.diypBytes)
	}
	if err := mgr.ClearCache(); err != nil || mgr.diypBytes != 0 {
		t.Fatalf("clear left %d bytes, error = %v", mgr.diypBytes, err)
	}
}

func TestGuideCacheUsesEffectiveLanguageHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, round56Guide(r.Header.Get("Accept-Language")))
	}))
	defer server.Close()
	mgr := NewManager(t.TempDir(), time.Hour)
	for _, lang := range []struct{ first, last string }{{"en", "fr"}, {"fr", "en"}} {
		spec := SourceSpec{URL: server.URL, Headers: map[string]string{"Accept-Language": lang.first, "accept-language": lang.last}}
		entry, _, err := mgr.loadGuide(t.Context(), server.Client(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if p := entry.guide.ProgramsByChannel["c1"]; len(p) != 1 || p[0].Title != lang.last {
			t.Errorf("guide for %s = %v", lang.last, p)
		}
	}
	a := SourceSpec{URL: server.URL, Headers: map[string]string{"Accept-Language": "en", "accept-language": "fr"}}
	b := SourceSpec{URL: server.URL, Headers: map[string]string{"Accept-Language": "fr", "accept-language": "en"}}
	if diypSpecKey(a) == diypSpecKey(b) {
		t.Fatal("different effective DIYP languages share a cache key")
	}
}

func TestDiskGuideRecoversEmptyAndFutureDatedFiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, round56Guide("Fresh"))
	}))
	defer server.Close()
	spec := SourceSpec{URL: server.URL}
	for _, tc := range []struct {
		name, old string
		offset    time.Duration
	}{
		{"empty", "", 0},
		{"clock rollback", round56Guide("Old"), 48 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(t.TempDir(), time.Hour)
			path := filepath.Join(m.cacheDir, guideCacheKey(spec))
			if err := os.WriteFile(path, []byte(tc.old), 0o600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().Add(tc.offset)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			if m.HasFreshCache([]SourceSpec{spec}, time.Now(), time.Hour) {
				t.Error("invalid disk file suppressed refresh")
			}
			entry, cached, err := m.loadGuide(t.Context(), server.Client(), spec)
			if err != nil {
				t.Fatal(err)
			}
			if rows := entry.guide.ProgramsByChannel["c1"]; cached || len(rows) != 1 || rows[0].Title != "Fresh" {
				t.Fatalf("recovered guide = %v, cached = %v", rows, cached)
			}
			entry, cached, err = NewManager(m.cacheDir, time.Hour).loadGuide(t.Context(), server.Client(), spec)
			if err != nil || !cached || entry.guide.ProgramsByChannel["c1"][0].Title != "Fresh" {
				t.Fatalf("reopened guide: cached = %v, err = %v", cached, err)
			}
		})
	}
}
