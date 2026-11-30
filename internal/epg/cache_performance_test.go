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

	for _, key := range []string{"one", "two", "six"} {
		mgr.storeDIYPSchedule(key, spec, now, programs, 0)
	}
	if entry := mgr.diyp["two"]; entry == nil ||
		unsafe.StringData(entry.programs[0].Desc) == unsafe.StringData(programs[0].Desc) {
		t.Fatal("cached description shares its input's backing storage")
	}
	programs[0].Title = "Edited input"
	if got, ok := mgr.cachedDIYPSchedule(spec, "one", now); ok || got != nil {
		t.Fatal("oldest entry survived the byte budget")
	}
	got, ok := mgr.cachedDIYPSchedule(spec, "two", now)
	if !ok || got[0].Title != "Show" {
		t.Fatalf("cached schedule = %+v, hit = %v", got, ok)
	}
	got[0].Title = "Edited result"
	oversized := []Programme{{Desc: strings.Repeat("x", int(mgr.maxDIYPBytes)+1)}}
	mgr.storeDIYPSchedule("six", spec, now, oversized, 0)
	mgr.storeDIYPSchedule("new", spec, now, oversized, 0)
	if len(mgr.diyp) != 2 || mgr.diypBytes != 2*entryBytes || mgr.diyp["new"] != nil {
		t.Fatalf("oversized writes left %d entries and %d bytes", len(mgr.diyp), mgr.diypBytes)
	}
	got, ok = mgr.cachedDIYPSchedule(spec, "two", now)
	if !ok || got[0].Title != "Show" {
		t.Fatalf("cache after editing returned slice = %+v, hit = %v", got, ok)
	}

	shorter := []Programme{{Title: "Shorter"}}
	shorterBytes := estimateDIYPBytes("six", diypSpecKey(spec), shorter, nil)
	mgr.storeDIYPSchedule("six", spec, now, shorter, 0)
	if mgr.diypBytes != entryBytes+shorterBytes {
		t.Fatalf("replacement left %d bytes, want %d", mgr.diypBytes, entryBytes+shorterBytes)
	}
	if _, ok := mgr.cachedDIYPSchedule(spec, "two", now.Add(2*diypPastTTL)); ok || mgr.diypBytes != shorterBytes {
		t.Fatalf("expired hit = %v, remaining bytes = %d", ok, mgr.diypBytes)
	}
	if err := mgr.ClearCache(); err != nil || mgr.diypBytes != 0 {
		t.Fatalf("clear left %d bytes, error = %v", mgr.diypBytes, err)
	}
}
