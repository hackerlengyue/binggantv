package epg

// Round58 audit fixes: exact XMLTV ID matching, warm-cache-first lookups for
// extensionless endpoints, seekable/spilling XMLTV parsing, bounded in-memory
// guide caching, and hot-path parsing/query parity.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"kankan/internal/model"
)

const round58MalformedFeed = `<?xml version="1.0" encoding="wrong-encoding"?>
<tv>
<!-- <programme channel="bogus" start="20260101120000" /> -->
<channel id='one'><display-name>One & Two<display-name>第二台
<programme stop='20260101140000' channel=one start='20260101130000'>
  <title>Later
<programme channel='one' start='20260101120000' stop='20260101130000'>
  <title>Morning &amp; Sports</title><desc><![CDATA[A & < B]]></desc>`

func round58Guide(title string) string {
	return `<tv><channel id="c1"><display-name>C1</display-name></channel>
<programme start="20261128120000 +0000" stop="20261128130000 +0000" channel="c1"><title>` + title + `</title></programme></tv>`
}

func TestRound58ExactXMLTVIDBeatsCaseFolded(t *testing.T) {
	guide := &Guide{
		Channels: []Channel{{ID: "News", Names: []string{"News"}}, {ID: "news", Names: []string{"news"}}},
		ProgramsByChannel: map[string][]Programme{
			"News": {{Title: "Upper"}},
			"news": {{Title: "Lower"}},
		},
	}
	entry := indexGuide(guide)
	for _, tc := range []struct {
		tvgID, title string
	}{
		{"news", "Lower"},
		{"News", "Upper"},
	} {
		programs, field, value := entry.match(model.Channel{model.KeyTvgID: tc.tvgID})
		if len(programs) != 1 || programs[0].Title != tc.title || field != model.KeyTvgID || value != tc.tvgID {
			t.Fatalf("match(%q) = %+v, %q, %q; want %q", tc.tvgID, programs, field, value, tc.title)
		}
	}

	// No exact id and two channels share the folded key: matching must not
	// silently pick one of them by declaration order.
	if programs, field, value := entry.match(model.Channel{model.KeyTvgID: "NEWS"}); len(programs) != 0 || field != "" || value != "" {
		t.Fatalf("ambiguous folded id matched %+v, %q, %q", programs, field, value)
	}

	// A unique folded match still resolves when there is no exact id.
	unique := indexGuide(&Guide{
		Channels:          []Channel{{ID: "Sport"}},
		ProgramsByChannel: map[string][]Programme{"Sport": {{Title: "Sport"}}},
	})
	if programs, field, _ := unique.match(model.Channel{model.KeyTvgID: "SPORT"}); len(programs) != 1 ||
		programs[0].Title != "Sport" || field != model.KeyTvgID {
		t.Fatalf("unique folded id = %+v, %q", programs, field)
	}

	// Display-name matching still works after an ambiguous id miss.
	named := indexGuide(&Guide{
		Channels:          []Channel{{ID: "ch1", Names: []string{"CCTV-1"}}},
		ProgramsByChannel: map[string][]Programme{"ch1": {{Title: "Named"}}},
	})
	if programs, field, _ := named.match(model.Channel{model.KeyTvgID: "missing", model.KeyName: "CCTV-1"}); len(programs) != 1 ||
		programs[0].Title != "Named" || field != model.KeyName {
		t.Fatalf("name fallback after id miss = %+v, %q", programs, field)
	}
}

func TestRound58WarmExtensionlessCacheBeatsDIYPProbe(t *testing.T) {
	var mode atomic.Int32 // 0 = serve "Cached", 1 = hang, 2 = serve "Refreshed"
	var hits atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			select {
			case <-release:
			case <-r.Context().Done():
			}
			http.Error(w, "blocked", http.StatusServiceUnavailable)
			return
		}
		hits.Add(1)
		title := "Cached"
		if mode.Load() == 2 {
			title = "Refreshed"
		}
		_, _ = io.WriteString(w, round58Guide(title))
	}))
	defer server.Close()
	defer unblock()

	dir := t.TempDir()
	spec := SourceSpec{URL: server.URL + "/guide"} // extensionless, XMLTV endpoint
	ch := model.Channel{model.KeyTvgID: "c1", model.KeyTvgName: "C1", model.KeyName: "C1"}
	now := time.Date(2026, 11, 28, 12, 30, 0, 0, time.UTC)
	lookup := func(m *Manager, timeout time.Duration, force bool) LookupResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		s := spec
		s.ForceRefresh = force
		result := m.Lookup(ctx, server.Client(), ch, []SourceSpec{s}, now)
		if result.Current == nil {
			t.Fatalf("lookup produced no current programme: %+v", result)
		}
		return result
	}

	// Cold cache: one DIYP probe returns XMLTV, then the guide is downloaded.
	mgr := NewManager(dir, time.Hour)
	first := lookup(mgr, 5*time.Second, false)
	if first.Current.Title != "Cached" || first.Attempts[0].FromCache || hits.Load() != 2 {
		t.Fatalf("cold lookup = %+v, hits = %d", first, hits.Load())
	}

	// Warm memory cache must answer while the network hangs.
	mode.Store(1)
	second := lookup(mgr, 3*time.Second, false)
	if second.Current.Title != "Cached" || !second.Attempts[0].FromCache || second.Attempts[0].MatchField != model.KeyTvgID {
		t.Fatalf("memory warm lookup = %+v", second)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("memory warm lookup hit the network: %d requests", got)
	}

	// Warm disk cache (fresh manager) must answer without any network request.
	restarted := NewManager(dir, time.Hour)
	fromDisk := lookup(restarted, 3*time.Second, false)
	if fromDisk.Current.Title != "Cached" || !fromDisk.Attempts[0].FromCache || hits.Load() != 2 {
		t.Fatalf("disk warm lookup = %+v, hits = %d", fromDisk, hits.Load())
	}

	// forceRefresh bypasses both cache layers and replaces the guide.
	mode.Store(2)
	refreshed := lookup(restarted, 5*time.Second, true)
	if refreshed.Current.Title != "Refreshed" || refreshed.Attempts[0].FromCache {
		t.Fatalf("force refresh = %+v", refreshed)
	}
	if got := hits.Load(); got != 4 {
		t.Fatalf("force refresh requests = %d, want DIYP probe + download", got)
	}
	after := lookup(restarted, 3*time.Second, false)
	if after.Current.Title != "Refreshed" || !after.Attempts[0].FromCache || hits.Load() != 4 {
		t.Fatalf("lookup after refresh = %+v, hits = %d", after, hits.Load())
	}
}

func TestRound58WarmGuideHonorsHopValidation(t *testing.T) {
	dir := t.TempDir()
	server, _ := round56Server(t, func(int32) string { return "Hops" })
	const hop = "http://demo.test/guide.xml"
	spec := SourceSpec{
		URL: server.URL + "/guide.xml",
		NativeHops: func() map[string]string {
			return map[string]string{hop: "http://proxy-a.test:8080"}
		},
	}
	if result := round56CacheLookup(t, NewManager(dir, time.Hour), server.Client(), spec); !result.Attempts[0].Success {
		t.Fatalf("seed lookup failed: %+v", result)
	}

	reject := spec
	reject.NativeHops = nil
	reject.ValidateHops = func(hops map[string]string) bool { return false }
	if entry, ok := NewManager(dir, time.Hour).warmGuide(t.Context(), reject); ok || entry != nil {
		t.Fatalf("warm guide ignored rejected hops: %+v", entry)
	}
	accept := reject
	accept.ValidateHops = func(map[string]string) bool { return true }
	if entry, ok := NewManager(dir, time.Hour).warmGuide(t.Context(), accept); !ok || entry == nil {
		t.Fatal("warm guide rejected valid hop metadata")
	}
}

func TestRound58ParseXMLTVSeekableAndStreaming(t *testing.T) {
	payloads := []struct {
		name, body string
	}{
		{"plain", xmlGuide},
		{"gzip", xmlGuide},
		{"malformed", round58MalformedFeed},
		{"malformed gzip", round58MalformedFeed},
	}
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.body)
			if strings.HasSuffix(tc.name, "gzip") {
				data = gzipGuide(t, tc.body)
			}
			path := filepath.Join(t.TempDir(), "guide")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}

			check := func(t *testing.T, guide *Guide, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("ParseXMLTV: %v", err)
				}
				if strings.HasPrefix(tc.name, "malformed") {
					programs := guide.ProgramsByChannel["one"]
					if len(programs) != 2 || programs[0].Title != "Morning & Sports" || programs[0].Desc != "A & < B" {
						t.Fatalf("lenient recovery = %+v", guide.ProgramsByChannel)
					}
					if want := []Channel{{ID: "one", Names: []string{"One & Two", "第二台"}}}; len(guide.Channels) != 1 ||
						guide.Channels[0].ID != want[0].ID || len(guide.Channels[0].Names) != 2 {
						t.Fatalf("lenient channels = %+v", guide.Channels)
					}
					return
				}
				if programs := guide.ProgramsByChannel["station-5"]; len(programs) != 2 || programs[0].Title != "News & Sports" {
					t.Fatalf("strict programmes = %+v", guide.ProgramsByChannel)
				}
			}

			t.Run("seekable-file", func(t *testing.T) {
				file, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				guide, err := ParseXMLTV(file)
				check(t, guide, err)
			})
			t.Run("non-seekable", func(t *testing.T) {
				guide, err := ParseXMLTV(struct{ io.Reader }{bytes.NewReader(data)})
				check(t, guide, err)
			})
		})
	}

	// A corrupt gzip trailer still surfaces its read error on the seekable path.
	corrupt := gzipGuide(t, xmlGuide)
	corrupt[len(corrupt)-8] ^= 1
	file, err := os.CreateTemp(t.TempDir(), "corrupt-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(corrupt); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseXMLTV(file); !errors.Is(err, gzip.ErrChecksum) {
		_ = file.Close()
		t.Fatalf("corrupt gzip seekable error = %v", err)
	}
	_ = file.Close()
}

func TestRound58ReplayStoreSpillsAndRewinds(t *testing.T) {
	var replay xmltvReplay
	defer replay.Close()
	small := bytes.Repeat([]byte("abc"), 100)
	if _, err := replay.Write(small); err != nil {
		t.Fatal(err)
	}
	if replay.file != nil {
		t.Fatal("small capture spilled to disk")
	}
	large := bytes.Repeat([]byte("z"), xmltvReplayMemoryLimit)
	if _, err := replay.Write(large); err != nil {
		t.Fatal(err)
	}
	if replay.file == nil {
		t.Fatal("large capture did not spill to a temp file")
	}
	reader, err := replay.Reader()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte{}, small...), large...)
	if !bytes.Equal(got, want) {
		t.Fatalf("replayed %d bytes, want %d", len(got), len(want))
	}
	name := replay.file.Name()
	replay.Close()
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spill file survived Close: %v", err)
	}
}

func TestRound58LargeStreamingParseSpillsWithoutLosingData(t *testing.T) {
	const descSize = 9 << 20
	var sb strings.Builder
	sb.Grow(descSize + 256)
	sb.WriteString(`<tv><channel id="c1"><display-name>C1</display-name></channel>`)
	sb.WriteString(`<programme channel="c1" start="20260101120000" stop="20260101130000"><title>Big</title><desc>`)
	sb.WriteString(strings.Repeat("x", descSize))
	sb.WriteString(`</desc></programme></tv>`)

	guide, err := ParseXMLTV(struct{ io.Reader }{strings.NewReader(sb.String())})
	if err != nil {
		t.Fatal(err)
	}
	programs := guide.ProgramsByChannel["c1"]
	if len(programs) != 1 || programs[0].Title != "Big" || len(programs[0].Desc) != descSize {
		t.Fatalf("large streaming guide = %d programmes, desc %d bytes", len(programs), len(programs[0].Desc))
	}
}

func TestRound58MemoryGuideCapEvictsLRUAndKeepsDisk(t *testing.T) {
	dir := t.TempDir()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, round58Guide("Guide "+strings.TrimPrefix(r.URL.Path, "/")))
	}))
	defer server.Close()

	mgr := NewManager(dir, time.Hour)
	ch := model.Channel{model.KeyTvgID: "c1"}
	specs := make([]SourceSpec, 6)
	for i := range specs {
		specs[i] = SourceSpec{URL: fmt.Sprintf("%s/g%d.xml", server.URL, i)}
		result := mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{specs[i]}, time.Now())
		if !result.Attempts[0].Success || result.Attempts[0].FromCache {
			t.Fatalf("lookup %d = %+v", i, result)
		}
	}
	if got := hits.Load(); got != 6 {
		t.Fatalf("downloads = %d, want 6", got)
	}

	mgr.mu.Lock()
	inMemory := len(mgr.entries)
	newest := mgr.entries[guideCacheKey(specs[len(specs)-1])]
	oldestGone := mgr.entries[guideCacheKey(specs[0])] == nil
	mgr.mu.Unlock()
	if inMemory != maxMemoryGuides || newest == nil || !oldestGone {
		t.Fatalf("memory entries = %d, newest present = %t, oldest evicted = %t", inMemory, newest != nil, oldestGone)
	}
	if files, _ := mgr.CacheStats(); files != len(specs) {
		t.Fatalf("disk cache files after eviction = %d, want %d", files, len(specs))
	}

	// An evicted guide is served from disk without another download.
	result := mgr.Lookup(t.Context(), server.Client(), ch, []SourceSpec{specs[0]}, time.Now())
	if !result.Attempts[0].Success || !result.Attempts[0].FromCache || len(result.Programs) != 1 ||
		result.Programs[0].Title != "Guide g0.xml" {
		t.Fatalf("evicted guide lookup = %+v", result)
	}
	if got := hits.Load(); got != 6 {
		t.Fatalf("evicted guide was re-downloaded: %d requests", got)
	}
}

func TestRound58MemoryGuideProgrammeCap(t *testing.T) {
	mgr := NewManager("", time.Hour)
	base := time.Now()
	mgr.mu.Lock()
	mgr.entries["old"] = &guideEntry{guide: &Guide{LoadedAt: base}, programmes: 250_000, lastUsed: base}
	mgr.entries["new"] = &guideEntry{guide: &Guide{LoadedAt: base.Add(time.Minute)}, programmes: 250_000, lastUsed: base.Add(time.Minute)}
	mgr.enforceMemoryCapLocked("new")
	if _, ok := mgr.entries["old"]; ok {
		t.Fatal("oldest guide survived the programme-count cap")
	}
	if _, ok := mgr.entries["new"]; !ok {
		t.Fatal("newly inserted guide was evicted by the programme-count cap")
	}
	for i := 0; i < maxMemoryGuides; i++ {
		key := fmt.Sprintf("extra-%d", i)
		mgr.entries[key] = &guideEntry{guide: &Guide{LoadedAt: base}, lastUsed: base.Add(time.Duration(i) * time.Second)}
	}
	mgr.enforceMemoryCapLocked("extra-3")
	if len(mgr.entries) != maxMemoryGuides {
		t.Fatalf("guide-count cap left %d entries, want %d", len(mgr.entries), maxMemoryGuides)
	}
	mgr.mu.Unlock()
}

func round58EffectiveStopReference(programs []Programme, idx int) time.Time {
	if idx < 0 || idx >= len(programs) {
		return time.Time{}
	}
	p := &programs[idx]
	if !p.Stop.IsZero() {
		return p.Stop
	}
	var stop time.Time
	for i := range programs {
		q := &programs[i]
		if i != idx && !q.Start.IsZero() && q.Start.After(p.Start) &&
			(stop.IsZero() || q.Start.Before(stop)) {
			stop = q.Start
		}
	}
	return stop
}

func TestRound58EffectiveStopParity(t *testing.T) {
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	edge := [][]Programme{
		nil,
		{{Title: "Only", Start: base}},
		{{Title: "Only", Start: base, Stop: base.Add(time.Hour)}},
		{{Title: "First", Start: base}, {Title: "Last", Start: base.Add(time.Hour)}},
		{{Title: "A", Start: base}, {Title: "B", Start: base}, {Title: "C", Start: base.Add(time.Hour)}},
		{ // unsorted, mirrors the historical linear behaviour
			{Title: "Open", Start: base},
			{Title: "Later", Start: base.Add(2 * time.Hour), Stop: base.Add(3 * time.Hour)},
			{Title: "Sooner", Start: base.Add(time.Hour)},
			{Title: "Earlier", Start: base.Add(-time.Hour), Stop: base.Add(-30 * time.Minute)},
		},
		{{Title: "Zero", Start: time.Time{}}, {Title: "Real", Start: base}},
	}
	for caseIdx, programs := range edge {
		for idx := -1; idx <= len(programs); idx++ {
			got, want := EffectiveStop(programs, idx), round58EffectiveStopReference(programs, idx)
			if !got.Equal(want) || got.IsZero() != want.IsZero() {
				t.Fatalf("case %d idx %d: EffectiveStop = %v, want %v", caseIdx, idx, got, want)
			}
		}
	}

	rng := rand.New(rand.NewSource(58))
	starts := []time.Time{
		{}, base.Add(-2 * time.Hour), base.Add(-time.Hour), base,
		base.Add(time.Hour), base.Add(2 * time.Hour), base.Add(2 * time.Hour),
	}
	for trial := 0; trial < 300; trial++ {
		programs := make([]Programme, rng.Intn(10))
		for i := range programs {
			programs[i].Start = starts[rng.Intn(len(starts))]
			switch rng.Intn(3) {
			case 0:
				programs[i].Stop = programs[i].Start.Add(time.Duration(rng.Intn(4)+1) * 30 * time.Minute)
			case 1:
				// leave open-ended
			}
		}
		for idx := -1; idx <= len(programs); idx++ {
			got, want := EffectiveStop(programs, idx), round58EffectiveStopReference(programs, idx)
			if !got.Equal(want) || got.IsZero() != want.IsZero() {
				t.Fatalf("trial %d idx %d: EffectiveStop = %v, want %v (programs %+v)", trial, idx, got, want, programs)
			}
		}
	}

	// Sorted guides take the binary-search path and stay fast.
	const count = 50_000
	sorted := make([]Programme, count)
	for i := range sorted {
		sorted[i] = Programme{Start: base.Add(time.Duration(i) * time.Minute), Title: "Open"}
	}
	started := time.Now()
	if got := EffectiveStop(sorted, 0); !got.Equal(base.Add(time.Minute)) {
		t.Fatalf("sorted EffectiveStop = %v", got)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("EffectiveStop took %v for %d programmes", elapsed, count)
	}
}

var round58NamedZoneOffsets = map[string]string{
	"UTC": "+0000", "GMT": "+0000", "Z": "+0000",
	"BST": "+0100", "CET": "+0100", "CEST": "+0200",
	"EET": "+0200", "EEST": "+0300", "MSK": "+0300",
	"IST": "+0530", "HKT": "+0800", "SGT": "+0800",
	"JST": "+0900", "KST": "+0900",
	"EST": "-0500", "EDT": "-0400", "CDT": "-0500",
	"MST": "-0700", "MDT": "-0600", "PST": "-0800", "PDT": "-0700",
}

func round58OffsetLayoutReference(zone string) (layout, value string, ok bool) {
	if len(zone) < 2 {
		return "", "", false
	}
	sign := zone[0]
	if sign != '+' && sign != '-' {
		return "", "", false
	}
	digits := zone[1:]
	colon := false
	if len(digits) == 5 && digits[2] == ':' {
		colon = true
		digits = digits[:2] + digits[3:]
	}
	if len(digits) != 4 {
		return "", "", false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return "", "", false
		}
	}
	hour := int(digits[0]-'0')*10 + int(digits[1]-'0')
	minute := int(digits[2]-'0')*10 + int(digits[3]-'0')
	if hour > 23 || minute > 59 {
		return "", "", false
	}
	if colon {
		return "Z07:00", zone, true
	}
	return "Z0700", string(sign) + digits, true
}

func round58ParseXMLTVTimeReference(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	end := 0
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	var layout string
	switch end {
	case 12:
		layout = "200601021504"
	case 14:
		layout = "20060102150405"
	default:
		return time.Time{}, false
	}
	zone := strings.TrimSpace(value[end:])
	switch {
	case zone == "":
		value = value[:end]
	case zone[0] == '+' || zone[0] == '-':
		offsetLayout, normalized, ok := round58OffsetLayoutReference(zone)
		if !ok {
			return time.Time{}, false
		}
		layout += offsetLayout
		value = value[:end] + normalized
	default:
		offset, known := round58NamedZoneOffsets[strings.ToUpper(zone)]
		if !known {
			return time.Time{}, false
		}
		layout += "Z0700"
		value = value[:end] + offset
	}
	t, err := time.Parse(layout, value)
	return t, err == nil
}

func TestRound58ParseXMLTVTimeParity(t *testing.T) {
	cases := []string{
		"20261128120000", "202611281200", "20261128120000 UTC", "20261128120000 GMT",
		"20261128120000 EST", "20261128120000 JST", "20261128120000 PST",
		"20261128120000 +0800", "20261128120000 +08:00", "20261128120000 -1200",
		"20261128120000 +1400", "20261128120000 +0000", "20261128120000 Z",
		"20261128120000 utc", "  20261128120000 +0530  ",
		"20261128120000 +2400", "20261128120000 +24:00", "20261128120000 +0060",
		"20261128120000 +08:60", "20261128120000 +9999", "20261128120000 +080",
		"20261128120000 UNKNOWNZONE", "20261301120000", "20260230120000",
		"20240129235959 +0000", "20260101240000", "20260101120060", "202601011200",
		"2026010112000", "202601011200000", "", "abc", "2026-01-01 12:00",
		"00000101120000", "00000229120000", "19000229120000", "20000229120000",
	}
	for _, value := range cases {
		got, gotOK := parseXMLTVTime(value)
		want, wantOK := round58ParseXMLTVTimeReference(value)
		if gotOK != wantOK {
			t.Fatalf("parseXMLTVTime(%q) ok = %t, want %t", value, gotOK, wantOK)
		}
		if !gotOK {
			continue
		}
		if !got.Equal(want) {
			t.Fatalf("parseXMLTVTime(%q) = %v, want %v", value, got, want)
		}
		_, gotOffset := got.Zone()
		_, wantOffset := want.Zone()
		if gotOffset != wantOffset || got.Location().String() != want.Location().String() {
			t.Fatalf("parseXMLTVTime(%q) zone = (%d, %q), want (%d, %q)",
				value, gotOffset, got.Location(), wantOffset, want.Location())
		}
	}

	rng := rand.New(rand.NewSource(58))
	zones := []string{
		"", "UTC", "GMT", "est", "JST", "+0000", "+0530", "+1400", "-1200",
		"+2400", "+08:00", "+00:60", "+080", "Mars/Base", " +0900 ",
	}
	for trial := 0; trial < 500; trial++ {
		digits := 12
		if rng.Intn(2) == 0 {
			digits = 14
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "%04d%02d%02d%02d%02d", rng.Intn(10000), rng.Intn(14), rng.Intn(32), rng.Intn(26), rng.Intn(64))
		if digits == 14 {
			fmt.Fprintf(&sb, "%02d", rng.Intn(64))
		}
		if zone := zones[rng.Intn(len(zones))]; zone != "" {
			sb.WriteString(" ")
			sb.WriteString(zone)
		}
		value := sb.String()
		got, gotOK := parseXMLTVTime(value)
		want, wantOK := round58ParseXMLTVTimeReference(value)
		if gotOK != wantOK {
			t.Fatalf("random parseXMLTVTime(%q) ok = %t, want %t", value, gotOK, wantOK)
		}
		if gotOK && (!got.Equal(want) || func() bool {
			_, a := got.Zone()
			_, b := want.Zone()
			return a != b
		}()) {
			t.Fatalf("random parseXMLTVTime(%q) = %v, want %v", value, got, want)
		}
	}
}

func round58FoldKeyReference(value string) string {
	return strings.Map(func(r rune) rune {
		smallest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			smallest = min(smallest, next)
		}
		return smallest
	}, strings.TrimSpace(value))
}

func TestRound58FoldKeyFastPathParity(t *testing.T) {
	values := []string{
		"", " ", "  cctv-5  ", "CCTV5+", "news", "NEWS", "MixedCase-ID",
		"体育", "ＣＣＴＶ１", "ß", "ẞ", "İstanbul", "ıi", "K", "k", "ſ", "s",
		"　 spaced 　", "a\tb\nc", "tab\t", "\vform\f",
	}
	for _, value := range values {
		if got, want := foldKey(value), round58FoldKeyReference(value); got != want {
			t.Fatalf("foldKey(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestRound58WarmGuideConcurrentWithCacheListing(t *testing.T) {
	dir := t.TempDir()
	server, _ := round56Server(t, func(int32) string { return "Warm" })
	spec := SourceSpec{URL: server.URL + "/guide.xml"}
	if result := round56CacheLookup(t, NewManager(dir, time.Hour), server.Client(), spec); !result.Attempts[0].Success {
		t.Fatalf("seed lookup failed: %+v", result)
	}

	mgr := NewManager(dir, time.Hour)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				entry, ok := mgr.warmGuide(t.Context(), spec)
				if !ok || entry == nil || len(entry.guide.ProgramsByChannel["c1"]) != 1 {
					t.Errorf("concurrent warm guide = %+v, %t", entry, ok)
					return
				}
				if entries := mgr.ListCacheEntries(); len(entries) != 1 {
					t.Errorf("concurrent listing = %+v", entries)
					return
				}
				mgr.CacheStats()
			}
		})
	}
	wg.Wait()
}
