package epg

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func BenchmarkGuide10K(b *testing.B) {
	const size = 10_000
	guide := &Guide{ProgramsByChannel: make(map[string][]Programme, size)}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	schedule := make([]Programme, 24*7)
	for i := range schedule {
		start := now.Add(time.Duration(i-len(schedule)/2) * time.Hour)
		schedule[i] = Programme{Start: start, Stop: start.Add(time.Hour)}
	}
	probes := make([]model.Channel, size)
	for i := range probes {
		id := "station-" + strconv.Itoa(i)
		name := "Station " + strconv.Itoa(i)
		guide.Channels = append(guide.Channels, Channel{ID: id, Names: []string{name}})
		guide.ProgramsByChannel[id] = schedule
		probes[i] = model.Channel{model.KeyName: fmt.Sprintf("Station %d HD", i)}
	}
	entry := indexGuide(guide)
	b.Run("Index", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if indexed := indexGuide(guide); indexed.programmes != size*len(schedule) {
				b.Fatal("guide index lost programmes")
			}
		}
	})
	b.Run("NormalizedMatch", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			if programs, _, _ := entry.match(probes[i%size]); len(programs) != len(schedule) {
				b.Fatal("channel did not match")
			}
		}
	})
	spec := SourceSpec{URL: "https://example.com/guide.xml"}
	manager := NewManager("", time.Hour)
	guide.LoadedAt = time.Now()
	manager.entries[guideCacheKey(spec)] = entry
	sources := []SourceSpec{spec}
	for _, probe := range probes {
		probe[model.KeyTvgShift] = "+1"
	}
	b.Run("WarmShiftedLookup", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			result := manager.Lookup(context.Background(), nil, probes[i%size], sources, now)
			if result.Current == nil || result.Next == nil {
				b.Fatal("missing warm schedule")
			}
		}
	})

	b.Run("SortedNowNext", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if current, next := FindNowNextSorted(schedule, now); current == nil || next == nil {
				b.Fatal("missing current or next programme")
			}
		}
	})
}

func BenchmarkParseXMLTVTimestamp(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := parseXMLTVTime("20261129120000 +0800"); !ok {
			b.Fatal("invalid timestamp")
		}
	}
}

func BenchmarkProviderEPG(b *testing.B) {
	var diyp, xtream strings.Builder
	diyp.WriteString(`{"date":"2026-11-30","channel_name":"Station 1","epg_data":[`)
	xtream.WriteString(`{"epg_listings":[`)
	for i := range 1440 {
		if i > 0 {
			diyp.WriteByte(',')
			xtream.WriteByte(',')
		}
		start := fmt.Sprintf("%02d:%02d", i/60, i%60)
		fmt.Fprintf(&diyp, `{"start":"%s","end":"%s","title":"Programme %d","desc":"Schedule &amp; highlights."}`, start, start, i)
		fmt.Fprintf(&xtream, `{"start_timestamp":%d,"stop_timestamp":%d,"title":"UHJvZ3JhbW1l","description":"Schedule highlights"}`, 1795996800+i*60, 1795996860+i*60)
	}
	diyp.WriteString(`]}`)
	xtream.WriteString(`]}`)
	for _, fixture := range []struct {
		name  string
		body  string
		parse func([]byte) ([]Programme, error)
	}{
		{"DIYP", diyp.String(), func(body []byte) ([]Programme, error) { return parseDIYP(body, "", time.UTC) }},
		{"Xtream", xtream.String(), ParseXtreamEPG},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			body := []byte(fixture.body)
			b.ReportAllocs()
			for b.Loop() {
				if programmes, err := fixture.parse(body); err != nil || len(programmes) != 1440 {
					b.Fatalf("unexpected schedule: %v", err)
				}
			}
		})
	}
}

func BenchmarkProgrammeCalendar(b *testing.B) {
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	programme := Programme{Start: start, Stop: start.Add(time.Hour), Title: "世界新闻", Desc: strings.Repeat("The day's top stories from around the world. ", 10)}
	b.ReportAllocs()
	for b.Loop() {
		if calendar, err := BuildProgrammeICS("Station 1", programme, time.Time{}, start); err != nil || calendar == "" {
			b.Fatalf("unexpected calendar output: %v", err)
		}
	}
}

func BenchmarkEPGCacheKey(b *testing.B) {
	spec := SourceSpec{
		URL: "https://example.com/guide.xml", TransportKey: "direct", MergeMemberID: "source-1",
		Headers: map[string]string{"User-Agent": "Player", "Cookie": "region=us"},
	}
	b.ReportAllocs()
	for b.Loop() {
		if key := guideCacheKey(spec); key == "" {
			b.Fatal("empty cache key")
		}
	}
}

func BenchmarkDay10K(b *testing.B) {
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	progs := make([]Programme, 10000)
	for i := range progs {
		start := day.Add(time.Duration(i-5000) * time.Hour)
		progs[i] = Programme{Start: start, Stop: start.Add(time.Hour)}
	}
	spec := SourceSpec{URL: "https://example.com/guide.xml"}
	guide := &Guide{LoadedAt: time.Now(), ProgramsByChannel: map[string][]Programme{"one": progs}}
	m := NewManager("", time.Hour)
	m.entries[guideCacheKey(spec)] = indexGuide(guide)
	ch := model.Channel{model.KeyTvgID: "one"}
	for b.Loop() {
		if got := m.LookupForDate(b.Context(), nil, ch, []SourceSpec{spec}, day, day); len(got.Programs) != 24 {
			b.Fatal(len(got.Programs))
		}
	}
}
